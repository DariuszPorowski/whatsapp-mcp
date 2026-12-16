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
	a.registerPrompts(s)
	addList(s, "search_contacts", "Find contacts by name or phone number. Default limit 50.", 50, a.index.Contacts)
	addList(s, "list_chats", "List chats with unread counts and known mute and archive state. Default limit 20.", 20, func(ctx context.Context, in store.ChatList) ([]row, error) {
		return a.index.Chats(ctx, store.ChatFilter{ChatList: in})
	})
	add(s, "get_chat", "Look up a chat by exact JID.", localRead, func(ctx context.Context, in chatInput) (row, error) {
		jid, err := a.index.Canonical(ctx, in.Chat)
		if err != nil {
			return nil, err
		}
		return store.First(a.index.Chats(ctx, store.ChatFilter{IncludeLast: in.IncludeLast, Exact: jid}))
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
	addList(s, "get_contact_chats", "List this contact's direct chat and chats they posted in, once per chat.", 20, func(ctx context.Context, in contactChats) ([]row, error) {
		jid, err := a.index.Canonical(ctx, in.JID)
		if err != nil {
			return nil, err
		}
		return a.index.Chats(ctx, store.ChatFilter{Page: in.Page, Contact: jid})
	})
	addList(s, "get_history_coverage", "Get message counts and oldest and newest timestamps per chat.", 20, func(ctx context.Context, in coverageInput) ([]row, error) {
		return a.index.Chats(ctx, store.ChatFilter{Page: in.Page, Query: in.Query, Coverage: true})
	})
	addList(s, "list_messages", "List the newest 20 messages by default. Filtered results include context unless include_context is false. Use all_terms to rank matches.", 20, a.index.Messages)
	sdk.AddTool(s, &sdk.Tool{Name: "get_message_context", Description: "Get one message, current reactions, observed poll results and chronological neighbors. Use content_offset to continue long text.", Annotations: localRead}, a.messageContext)
	add(s, "get_last_interaction", "Newest direct message in either direction or group message from the contact.", localRead, func(ctx context.Context, in contactInput) (row, error) {
		return a.index.LastInteraction(ctx, in.JID)
	})
}
