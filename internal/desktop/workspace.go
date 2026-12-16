package desktop

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/DariuszPorowski/whatsapp-mcp/internal/bridge"
	"github.com/DariuszPorowski/whatsapp-mcp/internal/media"
	"github.com/DariuszPorowski/whatsapp-mcp/internal/store"
)

type workspaceRequest struct {
	store.Source
	ID       string   `json:"id"`
	Mode     string   `json:"mode"`
	Client   string   `json:"client"`
	Chats    []string `json:"chats"`
	Note     string   `json:"note"`
	Due      int64    `json:"due"`
	Query    string   `json:"query"`
	Page     int      `json:"page"`
	Sequence *int64   `json:"sequence"`
}

func (c *controller) handleWorkspace(w http.ResponseWriter, r *http.Request, action string) {
	var q workspaceRequest
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&q); err != nil || dec.Decode(new(any)) != io.EOF {
		http.Error(w, "invalid workspace request", 400)
		return
	}
	out, err := c.workspaceAction(r.Context(), action, q)
	if err != nil {
		http.Error(w, err.Error(), http.StatusConflict)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	if out == nil {
		out = struct{}{}
	}
	json.NewEncoder(w).Encode(out)
}

func (c *controller) workspaceAction(ctx context.Context, action string, q workspaceRequest) (any, error) {
	ws := c.api.Workspace
	switch action {
	case "chats":
		return c.index.Chats(ctx, store.ChatFilter{ChatList: store.ChatList{Page: store.Page{Limit: new(50), Number: q.Page}, Query: q.Query, IncludeLast: new(false)}, DirectOrGroup: true})
	case "profiles":
		return ws.Profiles(ctx)
	case "access":
		if q.Mode == "approve" && c.cfg.ReadOnly {
			return nil, errors.New("the bridge is read-only")
		}
		return ws.SaveProfile(ctx, c.index, q.Client, q.Mode, q.Chats)
	case "revoke":
		return nil, ws.Revoke(ctx, q.ID)
	case "snippet", "install":
		c.installMu.Lock()
		defer c.installMu.Unlock()
		p, err := ws.Profile(ctx, q.ID)
		if err != nil {
			return nil, err
		}
		setup, err := c.clientSetup()
		if err != nil {
			return nil, err
		}
		if action == "install" {
			return nil, setup.install(p.Client, p.ID)
		}
		text, err := setup.snippet(p.Client, p.ID)
		if err != nil {
			return nil, err
		}
		return map[string]string{"text": string(text), "file": setup.Files[p.Client], "command": setup.Command}, nil
	case "selection":
		return ws.ReviewChats(ctx)
	case "select":
		return nil, ws.SelectReview(ctx, c.index, q.Chats)
	case "review":
		chats, err := ws.ReviewChats(ctx)
		if err != nil {
			return nil, err
		}
		review, err := ws.CatchUp(ctx, c.index, chats, 0)
		if err != nil {
			return nil, err
		}
		c.reviewMu.Lock()
		defer c.reviewMu.Unlock()
		c.reviewID, c.review = rand.Text(), review
		return map[string]any{"id": c.reviewID, "review": review}, nil
	case "caught-up":
		c.reviewMu.Lock()
		defer c.reviewMu.Unlock()
		if q.ID == "" || q.ID != c.reviewID {
			return nil, errors.New("review changed; refresh before marking caught up")
		}
		if err := ws.MarkReviewed(ctx, c.review); err != nil {
			return nil, err
		}
		c.reviewID, c.review = "", store.Review{}
		return nil, nil
	case "source":
		return c.index.Source(ctx, q.Source)
	case "messages":
		if q.Chat == "" {
			return nil, errors.New("choose a chat")
		}
		return c.index.Messages(ctx, store.MessageList{Chat: q.Chat, Query: q.Query, IncludeContext: new(false), Page: store.Page{Number: q.Page, Limit: new(20)}})
	case "remind":
		return nil, ws.Remind(ctx, c.index, q.Source, q.Note, q.Due)
	case "snooze", "done":
		return nil, ws.UpdateReminder(ctx, q.ID, q.Due, action == "done")
	case "follow-ups":
		return ws.FollowUps(ctx, c.index)
	case "drafts":
		return ws.Drafts(ctx, c.index, "")
	case "draft-updates":
		if q.ID == "" || q.Sequence == nil || *q.Sequence < 1 {
			return nil, errors.New("missing draft or cursor")
		}
		rows, err := ws.Drafts(ctx, c.index, q.ID)
		if err != nil {
			return nil, err
		}
		if len(rows) != 1 || rows[0].State != "pending" {
			return nil, errors.New("draft no longer pending")
		}
		return c.index.Changes(ctx, rows[0].Chat, rows[0].Since, "", *q.Sequence)
	case "dismiss":
		return nil, ws.Finish(ctx, q.ID, "dismissed", "")
	case "approve":
		return c.approve(ctx, c, q)
	default:
		return nil, errors.New("unknown workspace action")
	}
}

func (c *controller) approve(ctx context.Context, device bridge.Service, q workspaceRequest) (bridge.Result, error) {
	if c.cfg.ReadOnly || !device.Ready() {
		return nil, errors.New("the bridge must be connected and allow sending")
	}
	if q.ID == "" || q.Sequence == nil {
		return nil, errors.New("review the draft first")
	}
	ws := c.api.Workspace
	drafts, err := ws.Drafts(ctx, c.index, q.ID)
	if err != nil {
		return nil, err
	}
	if len(drafts) != 1 || drafts[0].State != "pending" {
		return nil, errors.New("draft is not pending approval")
	}
	d := drafts[0]
	if d.Current != *q.Sequence {
		return nil, errors.New("the conversation changed; review the new messages before approving")
	}
	if d.Path != "" {
		data, err := media.ReadUpload(c.cfg.Outbox, d.Path)
		if err != nil {
			return nil, err
		}
		if fmt.Sprintf("%x", sha256.Sum256(data)) != d.Digest {
			return nil, errors.New("file changed; dismiss this draft and request a new one")
		}
	}
	if err = ws.Claim(ctx, d.ID); err != nil {
		return nil, err
	}
	send, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	result, sendErr := c.api.SendApproved(send, device, bridge.Request{Recipient: d.Chat, Text: d.Body, MediaPath: d.Path, ApprovedSequence: &d.Current, ApprovedHash: d.Digest})
	state := "accepted"
	detail, _ := result["message_id"].(string)
	if sendErr != nil || detail == "" {
		state, detail = "unknown", "Outcome unknown. Check WhatsApp before sending again."
		if sendErr == nil {
			sendErr = errors.New(detail)
		}
	}
	save, stop := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer stop()
	if err = ws.Finish(save, d.ID, state, detail); err != nil {
		return nil, fmt.Errorf("could not record the outcome; check WhatsApp and do not resend: %w", err)
	}
	return result, sendErr
}
