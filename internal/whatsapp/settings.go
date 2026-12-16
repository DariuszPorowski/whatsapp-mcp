package whatsapp

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"go.mau.fi/whatsmeow/appstate"
	"go.mau.fi/whatsmeow/types"

	"github.com/DariuszPorowski/whatsapp-mcp/internal/bridge"
	"github.com/DariuszPorowski/whatsapp-mcp/internal/store"
)

func (b *Device) chatSetting(ctx context.Context, jid types.JID, at time.Time, archived *bool, until *int64) error {
	id, err := b.storedChat(ctx, jid)
	if err != nil {
		return err
	}
	if at.IsZero() {
		at = time.Now()
	}
	return store.Transaction(ctx, b.db, func(tx *sql.Tx) error {
		return store.SetChatState(tx, id.String(), at.UnixMilli(), archived, until)
	})
}

func (b *Device) changeSetting(ctx context.Context, chat types.JID, op string, q bridge.Request) (bridge.Result, error) {
	var patch appstate.PatchInfo
	var archived *bool
	var until *int64
	now := time.Now()
	switch op {
	case "mute":
		if q.Action != "mute" && q.Action != "unmute" {
			return nil, errors.New("choose mute or unmute")
		}
		mute := q.Action == "mute"
		until = new(int64(0))
		if mute {
			*until = -1
		}
		if q.Until != "" {
			t, err := time.Parse(time.RFC3339, q.Until)
			if err != nil || !t.After(now) || !mute {
				return nil, errors.New("until requires mute and a future RFC3339 time with timezone")
			}
			*until = t.UnixMilli()
		}
		if *until > 0 {
			patch = appstate.BuildMuteAbs(chat, true, until)
		} else {
			patch = appstate.BuildMute(chat, mute, 0)
		}
	case "archive":
		if q.Action != "archive" && q.Action != "unarchive" {
			return nil, errors.New("choose archive or unarchive")
		}
		last, err := store.Newest(ctx, b.db, chat)
		if err != nil {
			return nil, fmt.Errorf("archive requires a saved message: %w", err)
		}
		archived = new(q.Action == "archive")
		original := last.Original()
		key := b.client.BuildMessageKey(original.Chat, original.Sender, original.ID)
		patch = appstate.BuildArchive(chat, *archived, original.Timestamp, key)
	}
	if err := b.network.SendAppState(ctx, patch); err != nil {
		return nil, err
	}
	result := bridge.Result{"message": "Accepted by WhatsApp", "action": q.Action, "chat_jid": chat.String(), "indexed": true}
	if err := b.chatSetting(ctx, chat, now, archived, until); err != nil {
		result["indexed"] = false
		result["warning"] = "Accepted but local chat settings could not be updated: " + err.Error()
	}
	return result, nil
}

func (b *Device) sharedGroups(ctx context.Context, contact types.JID) (bridge.Result, error) {
	if contact.Server == types.GroupServer {
		return nil, errors.New("use a direct contact for shared groups")
	}
	groups, err := b.network.GetJoinedGroups(ctx)
	if err != nil {
		return nil, err
	}
	aliases := map[types.JID]bool{contact: true}
	if contact.Server == types.DefaultUserServer {
		lid, err := b.client.Store.LIDs.GetLIDForPN(ctx, contact)
		if err != nil {
			return nil, err
		}
		if !lid.IsEmpty() {
			aliases[lid.ToNonAD()] = true
		}
		rows, err := b.db.QueryContext(ctx, "SELECT lid FROM aliases WHERE pn=?", contact.String())
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		for rows.Next() {
			var j types.JID
			if err = rows.Scan(&j); err != nil {
				return nil, err
			}
			aliases[j] = true
		}
		if err = rows.Err(); err != nil {
			return nil, err
		}
	}
	out := []bridge.Result{}
	for _, g := range groups {
		if b.allowed != nil && !b.allowed[g.JID.String()] {
			continue
		}
		for _, p := range g.Participants {
			if aliases[p.JID.ToNonAD()] || aliases[p.PhoneNumber.ToNonAD()] || aliases[p.LID.ToNonAD()] {
				out = append(out, bridge.Result{"jid": g.JID.String(), "name": g.Name, "participant_count": max(g.ParticipantCount, len(g.Participants))})
				break
			}
		}
	}
	slices.SortFunc(out, func(a, b bridge.Result) int { return strings.Compare(a["jid"].(string), b["jid"].(string)) })
	return bridge.Result{"groups": out}, nil
}
