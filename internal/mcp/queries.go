package mcp

import (
	"context"
	"errors"
	"strings"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/DariuszPorowski/whatsapp-mcp/internal/store"
)

type chatInput struct {
	Chat        string `json:"chat_jid"`
	IncludeLast *bool  `json:"include_last_message,omitempty"`
}
type phoneInput struct {
	Phone string `json:"sender_phone_number"`
}
type contactInput struct {
	JID string `json:"jid"`
}
type contactChats struct {
	store.Page
	JID string `json:"jid"`
}
type coverageInput struct {
	store.Page
	Query string `json:"query,omitempty"`
}

func (a *app) registerQueries(s *sdk.Server) {
	add(s, "search_contacts", "Find contacts by name or phone number. Default limit 50.", localRead, a.index.Contacts)
	add(s, "list_chats", "List chats with unread counts. Default limit 20.", localRead, func(ctx context.Context, in store.ChatList) ([]row, error) {
		return a.index.Chats(ctx, store.ChatFilter{ChatList: in})
	})
	add(s, "get_chat", "Look up a chat by exact JID.", localRead, func(ctx context.Context, in chatInput) (row, error) {
		jid, err := a.index.Canonical(ctx, in.Chat)
		if err != nil {
			return nil, err
		}
		return store.First(a.index.Chats(ctx, store.ChatFilter{ChatList: store.ChatList{IncludeLast: in.IncludeLast}, Exact: jid}))
	})
	add(s, "get_direct_chat_by_contact", "Look up a direct chat by international phone number or contact JID.", localRead, func(ctx context.Context, in phoneInput) (row, error) {
		jid, err := a.index.Canonical(ctx, in.Phone)
		if err != nil {
			return nil, err
		}
		if !strings.HasSuffix(jid, "@s.whatsapp.net") && !strings.HasSuffix(jid, "@lid") {
			return nil, errors.New("expected a direct JID or phone number")
		}
		return store.First(a.index.Chats(ctx, store.ChatFilter{Exact: jid}))
	})
	add(s, "get_contact_chats", "List this contact's direct chat and chats they posted in, once per chat.", localRead, func(ctx context.Context, in contactChats) ([]row, error) {
		jid, err := a.index.Canonical(ctx, in.JID)
		if err != nil {
			return nil, err
		}
		return a.index.Chats(ctx, store.ChatFilter{ChatList: store.ChatList{Page: in.Page}, Contact: jid})
	})
	add(s, "get_history_coverage", "Get message counts and oldest and newest timestamps per chat.", localRead, func(ctx context.Context, in coverageInput) ([]row, error) {
		return a.index.Chats(ctx, store.ChatFilter{ChatList: store.ChatList{Page: in.Page, Query: in.Query}, Coverage: true})
	})
	add(s, "list_messages", "Newest matches first with optional nested context. Default limit 20.", localRead, a.index.Messages)
	add(s, "get_message_context", "Get a message and chronological neighbors. Supply chat_jid if the ID is ambiguous.", localRead, a.index.MessageContext)
	add(s, "get_last_interaction", "Newest direct message in either direction or group message from the contact.", localRead, func(ctx context.Context, in contactInput) (row, error) {
		return a.index.LastInteraction(ctx, in.JID)
	})
}
