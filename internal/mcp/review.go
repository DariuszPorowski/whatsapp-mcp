package mcp

import (
	"context"
	"errors"
	"maps"
	"slices"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/DariuszPorowski/whatsapp-mcp/internal/store"
)

type catchUpInput struct {
	Chats []string `json:"chat_jids,omitempty" jsonschema:"Optional subset of permitted chats. Defaults to this profile's chats or the desktop review selection."`
	After int64    `json:"after_sequence,omitempty" jsonschema:"Resume from next when more is true"`
}

type proposal struct {
	RequestID string `json:"request_id" jsonschema:"Unique ID for this draft. Reuse exactly the same ID on retries."`
	Chat
	Message string `json:"message,omitempty"`
	Path    string `json:"media_path,omitempty" jsonschema:"Optional absolute path to one outbox attachment"`
}

func (a *app) registerReview(s *sdk.Server) {
	add(s, "catch_up", "Group updates since Caught up (initially 24 hours). Identify requests, changed plans and open questions; cite chat_jid and message_id for each. Suggestions are tentative. Never marks messages read.", localRead,
		func(ctx context.Context, in catchUpInput) (store.Review, error) {
			ws := a.workspace
			if ws == nil {
				var err error
				ws, err = store.OpenWorkspace(a.cfg.StoreDir)
				if err != nil {
					return store.Review{}, err
				}
				defer ws.Close()
			}
			chats := in.Chats
			if len(chats) == 0 {
				if a.profile.ID != "" {
					chats = slices.Sorted(maps.Keys(a.cfg.Allowed))
				} else {
					var err error
					chats, err = ws.ReviewChats(ctx)
					if err != nil {
						return store.Review{}, err
					}
					if len(chats) == 0 {
						return store.Review{}, errors.New("choose chats in the desktop panel or supply chat_jids")
					}
				}
			}
			review, err := ws.CatchUp(ctx, a.index, chats, in.After)
			if err != nil {
				return store.Review{}, err
			}
			for {
				_, size, err := measured(review, nil)
				if err != nil {
					return store.Review{}, err
				}
				if size <= maxResult {
					return review, nil
				}
				if !review.Shorten() {
					return store.Review{}, errors.New("review item too large; use list_messages for this chat")
				}
			}
		})
	if a.profile.Mode != "draft" && a.profile.Mode != "approve" {
		return
	}
	add(s, "draft_message", "Save a private draft for this chat. This never sends; only the user can approve a pending draft in the desktop panel.", &sdk.ToolAnnotations{IdempotentHint: true, DestructiveHint: new(false), OpenWorldHint: new(false)}, func(ctx context.Context, in proposal) (row, error) {
		d, err := a.workspace.Propose(ctx, a.index, a.profile, a.cfg.Outbox, in.RequestID, in.JID, in.Message, in.Path)
		if err != nil {
			return nil, err
		}
		return row{"draft_id": d.ID, "state": d.State, "result": d.Result}, nil
	})
	add(s, "draft_status", "Check this client's draft. Do not automatically retry unknown outcomes.", localRead, func(ctx context.Context, in struct {
		ID string `json:"draft_id"`
	}) (row, error) {
		state, result, err := a.workspace.DraftStatus(ctx, a.profile, in.ID)
		if err != nil {
			return nil, err
		}
		return row{"state": state, "result": result}, nil
	})
}
