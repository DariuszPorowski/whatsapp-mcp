package store

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/DariuszPorowski/whatsapp-mcp/internal/media"
)

type Draft struct {
	ID      string       `json:"id"`
	Client  string       `json:"client"`
	Chat    string       `json:"chat_jid"`
	Name    string       `json:"name"`
	Body    string       `json:"message"`
	Path    string       `json:"media_path,omitempty"`
	Digest  string       `json:"sha256,omitempty"`
	Size    int          `json:"bytes,omitempty"`
	Created int64        `json:"created"`
	Since   int64        `json:"since"`
	State   string       `json:"state"`
	Result  string       `json:"result,omitempty"`
	Updates []ReviewItem `json:"updates,omitempty"`
	Current int64        `json:"current"`
}

func (w *Workspace) Propose(ctx context.Context, a *Reader, p Profile, outbox, requestID, chat, body, path string) (Draft, error) {
	var d Draft
	if p.Mode != "approve" && p.Mode != "draft" {
		return d, errors.New("client cannot create drafts")
	}
	if strings.TrimSpace(requestID) == "" || len(requestID) > 128 || len(body) > 32000 || strings.TrimSpace(body) == "" && path == "" {
		return d, errors.New("supply a stable request_id (1..128 bytes) and text or an outbox file")
	}
	id, err := a.Canonical(ctx, chat)
	if err != nil {
		return d, err
	}
	if !slices.Contains(p.Chats, id) || !strings.HasSuffix(id, "@g.us") && !strings.HasSuffix(id, "@s.whatsapp.net") {
		return d, ErrChatNotAllowed
	}
	since, err := a.LatestSequence(ctx, id)
	if err != nil {
		return d, err
	}
	d = Draft{ID: rand.Text(), Client: p.Client, Chat: id, Body: body, State: "draft", Since: since, Created: time.Now().Unix()}
	if p.Mode == "approve" {
		d.State = "pending"
	}
	if path != "" {
		d.Path, err = media.LocalFile(outbox, path, false)
		if err != nil {
			return d, err
		}
		data, err := media.ReadUpload(outbox, d.Path)
		if err != nil {
			return d, err
		}
		d.Digest = fmt.Sprintf("%x", sha256.Sum256(data))
		d.Size = len(data)
	}
	err = w.db.QueryRowContext(ctx, `INSERT INTO drafts(id,profile,version,request_id,chat,body,path,digest,size,created,since,state)
		SELECT ?,id,version,?,?,?,?,?,?,?,?,? FROM profiles WHERE id=? AND version=? AND mode=?
		ON CONFLICT(profile,request_id) DO UPDATE SET request_id=excluded.request_id
		WHERE drafts.chat=excluded.chat AND drafts.body=excluded.body AND drafts.path=excluded.path AND drafts.digest=excluded.digest
		RETURNING id,state,result,created,since`, d.ID, requestID, d.Chat, d.Body, d.Path, d.Digest, d.Size, d.Created, d.Since, d.State,
		p.ID, p.Version, p.Mode).Scan(&d.ID, &d.State, &d.Result, &d.Created, &d.Since)
	if errors.Is(err, sql.ErrNoRows) {
		return Draft{}, errors.New("request_id already used for a different draft or access changed; do not retry automatically")
	}
	return d, err
}

func (w *Workspace) DraftStatus(ctx context.Context, p Profile, id string) (string, string, error) {
	var state, result string
	err := w.db.QueryRowContext(ctx, "SELECT state,result FROM drafts WHERE profile=? AND version=? AND id=?", p.ID, p.Version, id).Scan(&state, &result)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", errors.New("draft not found")
	}
	return state, result, err
}

func (w *Workspace) Drafts(ctx context.Context, a *Reader, id string) ([]Draft, error) {
	rows, err := w.db.QueryContext(ctx, `SELECT d.id,p.client,d.chat,d.body,d.path,d.digest,d.size,d.created,d.since,d.state,d.result
		FROM drafts d JOIN profiles p ON p.id=d.profile AND p.version=d.version
		WHERE (d.id=?1 OR ?1='') AND d.state IN ('pending','draft','sending','unknown')
		ORDER BY d.created,d.id`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Draft{}
	for rows.Next() {
		var d Draft
		if err = rows.Scan(&d.ID, &d.Client, &d.Chat, &d.Body, &d.Path, &d.Digest, &d.Size, &d.Created, &d.Since, &d.State, &d.Result); err != nil {
			return nil, err
		}
		if err = a.CheckAllowed(ctx, d.Chat); errors.Is(err, ErrChatNotAllowed) {
			continue
		} else if err != nil {
			return nil, err
		}
		if err = a.db.QueryRowContext(ctx, `SELECT `+chatName+` FROM chats c LEFT JOIN contacts person ON person.jid=c.jid WHERE c.jid=?`, d.Chat).Scan(&d.Name); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				d.Name = "Chat unavailable"
				d.State = "unavailable"
				out = append(out, d)
				continue
			}
			return nil, err
		}
		d.Current, err = a.LatestSequence(ctx, d.Chat)
		if err != nil {
			return nil, err
		}
		if d.Current != d.Since {
			d.Updates, err = a.Changes(ctx, d.Chat, d.Since, "", 0)
			if err != nil {
				return nil, err
			}
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// Claim commits before any network work. Even a crash or ambiguous timeout
// must never put an already attempted send back in the approval queue.
func (w *Workspace) Claim(ctx context.Context, id string) error {
	res, err := w.db.ExecContext(ctx, `UPDATE drafts SET state='sending' WHERE id=? AND state='pending'
		AND EXISTS(SELECT 1 FROM profiles p,json_each(p.chats) j WHERE p.id=drafts.profile AND p.version=drafts.version
			AND p.mode='approve' AND j.value=drafts.chat)`, id)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err == nil && n != 1 {
		return errors.New("draft already handled or access changed; check the chat before sending again")
	}
	return err
}

func (w *Workspace) Finish(ctx context.Context, id, state, result string) error {
	var res sql.Result
	var err error
	switch state {
	case "dismissed":
		res, err = w.db.ExecContext(ctx, `UPDATE drafts SET state='dismissed',result='',body='',path='' WHERE id=? AND state IN ('draft','pending','unknown')`, id)
	case "accepted", "unknown":
		res, err = w.db.ExecContext(ctx, `UPDATE drafts SET state=?,result=? WHERE id=? AND state='sending'`, state, result, id)
	default:
		return errors.New("invalid decision")
	}
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err == nil && n != 1 {
		return errors.New("draft no longer available")
	}
	return err
}

func (w *Workspace) RecoverSending(ctx context.Context) error {
	_, err := w.db.ExecContext(ctx, `UPDATE drafts SET state='unknown',result='Interrupted send. Check WhatsApp before sending again.' WHERE state='sending'`)
	return err
}
