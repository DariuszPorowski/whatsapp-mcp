package whatsapp

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/appstate"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"

	"github.com/DariuszPorowski/whatsapp-mcp/internal/bridge"
	"github.com/DariuszPorowski/whatsapp-mcp/internal/store"
)

func (b *Device) accountAction(ctx context.Context, op string, chat types.JID, q bridge.Request) (bridge.Result, error) {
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
		return bridge.Result{"message": "Group participant updated"}, nil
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
			return bridge.Result{"business": false}, nil
		}
		return bridge.Result{"business": true, "address": profile.Address, "email": profile.Email, "categories": profile.Categories}, nil
	case "block":
		action := events.BlocklistChangeAction(q.Action)
		if action != events.BlocklistChangeActionBlock && action != events.BlocklistChangeActionUnblock {
			return nil, errors.New("expected block or unblock")
		}
		_, err := b.client.UpdateBlocklist(ctx, chat, action, "")
		return bridge.Result{"message": "Blocklist updated"}, err
	case "delete-chat":
		return b.deleteChat(ctx, chat, q.ID)
	}
	return nil, errors.New("invalid account action")
}

func (b *Device) deleteChat(ctx context.Context, chat types.JID, expected string) (bridge.Result, error) {
	last, err := store.Newest(ctx, b.db, chat)
	if err != nil {
		return nil, err
	}
	if last.Info.ID != expected {
		return nil, errors.New("last message changed; review the chat again before deletion")
	}
	key := b.client.BuildMessageKey(chat, last.Info.Sender, last.Info.ID)
	if err = b.client.SendAppState(ctx, appstate.BuildDeleteChat(chat, last.Info.Timestamp, key, true)); err != nil {
		return nil, err
	}
	if err = b.clearChat(ctx, chat, last.Info.Timestamp.UTC().Format(store.TimeLayout)); err != nil {
		return nil, fmt.Errorf("WhatsApp accepted deletion but local cleanup failed: %w", err)
	}
	return bridge.Result{"message": "Chat deletion sent to WhatsApp and local messages removed"}, nil
}

func (b *Device) clearChat(ctx context.Context, chat types.JID, until string) error {
	files, err := store.ClearChat(ctx, b.db, chat, until)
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
