package bridge

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/appstate"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
)

func (b *bridge) accountAction(ctx context.Context, op string, chat types.JID, q request) (result, error) {
	if op == "participant" {
		if chat.Server != types.GroupServer {
			return nil, errors.New("expected a group JID")
		}
		member, err := b.target(ctx, q.Recipient)
		if err != nil || member.Server == types.GroupServer {
			return nil, errors.New("expected a participant JID")
		}
		action := whatsmeow.ParticipantChange(q.Action)
		switch action {
		case whatsmeow.ParticipantChangeAdd, whatsmeow.ParticipantChangeRemove, whatsmeow.ParticipantChangePromote, whatsmeow.ParticipantChangeDemote:
		default:
			return nil, errors.New("invalid participant action")
		}
		changed, err := b.client.UpdateGroupParticipants(ctx, chat, []types.JID{member}, action)
		if err != nil {
			return nil, err
		}
		if len(changed) != 1 || changed[0].Error != 0 {
			return nil, errors.New("WhatsApp did not confirm this participant change")
		}
		return result{"message": "Group participant updated"}, nil
	}
	if chat.Server != types.DefaultUserServer {
		return nil, errors.New("use a resolved direct contact")
	}
	switch op {
	case "business":
		profile, err := b.client.GetBusinessProfile(ctx, chat)
		if err != nil {
			return nil, fmt.Errorf("business profile unavailable: %w", err)
		}
		if profile == nil {
			return result{"business": false}, nil
		}
		return result{"business": true, "address": profile.Address, "email": profile.Email, "categories": profile.Categories}, nil
	case "block":
		action := events.BlocklistChangeAction(q.Action)
		if action != events.BlocklistChangeActionBlock && action != events.BlocklistChangeActionUnblock {
			return nil, errors.New("expected block or unblock")
		}
		_, err := b.client.UpdateBlocklist(ctx, chat, action, "")
		return result{"message": "Blocklist updated"}, err
	case "delete-chat":
		return b.deleteChat(ctx, chat, q.ID)
	}
	return nil, errors.New("invalid account action")
}

func (b *bridge) deleteChat(ctx context.Context, chat types.JID, expected string) (result, error) {
	var id string
	err := b.db.QueryRowContext(ctx, "SELECT id FROM messages WHERE chat_jid=? ORDER BY timestamp DESC,id DESC LIMIT 1", chat.String()).Scan(&id)
	if err != nil {
		return nil, err
	}
	if id != expected {
		return nil, errors.New("last message changed; review the chat again before deletion")
	}
	last, err := loadRecord(ctx, b.db, chat, id)
	if err != nil {
		return nil, err
	}
	key := b.client.BuildMessageKey(chat, last.info.Sender, id)
	if err = b.client.SendAppState(ctx, appstate.BuildDeleteChat(chat, last.info.Timestamp, key, true)); err != nil {
		return nil, err
	}
	if err = b.clearChat(ctx, chat, last.info.Timestamp.UTC().Format(timeLayout)); err != nil {
		return nil, fmt.Errorf("WhatsApp accepted deletion but local cleanup failed: %w", err)
	}
	return result{"message": "Chat deletion sent to WhatsApp and local messages removed"}, nil
}

func (b *bridge) clearChat(ctx context.Context, chat types.JID, until string) error {
	var files []string
	err := transaction(ctx, b.db, func(tx *sql.Tx) error {
		rows, err := tx.Query(`SELECT id,coalesce(filename,''),file_sha256 FROM messages
			WHERE chat_jid=? AND timestamp<=? AND media_type!=''`, chat.String(), until)
		if err != nil {
			return err
		}
		for rows.Next() {
			var r record
			r.info.Chat = chat
			if err = rows.Scan(&r.info.ID, &r.filename, &r.hash); err != nil {
				rows.Close()
				return err
			}
			files = append(files, r.cacheName())
		}
		if err = rows.Close(); err != nil {
			return err
		}
		if err = rows.Err(); err != nil {
			return err
		}
		if _, err = tx.Exec("DELETE FROM messages WHERE chat_jid=? AND timestamp<=?", chat.String(), until); err != nil {
			return err
		}
		_, err = tx.Exec("DELETE FROM chats WHERE jid=? AND NOT EXISTS(SELECT 1 FROM messages WHERE chat_jid=chats.jid)", chat.String())
		return err
	})
	if err != nil {
		return err
	}
	for _, name := range files {
		if err = os.Remove(filepath.Join(b.dir, "downloads", name)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}
