package mcp

import (
	"context"
	"errors"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/DariuszPorowski/whatsapp-mcp/internal/bridge"
)

type request = bridge.Request

func value(n *int, fallback int) int {
	if n == nil {
		return fallback
	}
	return *n
}

var (
	localRead   = &sdk.ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: new(false), DestructiveHint: new(false)}
	remoteRead  = &sdk.ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: new(true), DestructiveHint: new(false)}
	write       = &sdk.ToolAnnotations{OpenWorldHint: new(true), DestructiveHint: new(false)}
	destructive = &sdk.ToolAnnotations{OpenWorldHint: new(true), DestructiveHint: new(true)}
)

func add[In, Out any](s *sdk.Server, name, description string, hints *sdk.ToolAnnotations, fn func(context.Context, In) (Out, error)) {
	sdk.AddTool(s, &sdk.Tool{Name: name, Description: description, Annotations: hints},
		func(ctx context.Context, _ *sdk.CallToolRequest, in In) (*sdk.CallToolResult, Out, error) {
			out, err := fn(ctx, in)
			return nil, out, err
		})
}

func (a *app) call(ctx context.Context, endpoint string, q request) (row, error) {
	if len(a.cfg.Allowed) > 0 {
		if endpoint == "create-group" {
			return nil, errors.New("group creation disabled with a chat allowlist")
		}
		for _, raw := range []string{q.Chat, q.Recipient} {
			if raw == "" {
				continue
			}
			if err := a.index.CheckAllowed(ctx, raw); err != nil {
				return nil, err
			}
		}
	}
	return a.client.Call(ctx, endpoint, q)
}

type Chat struct {
	JID string `json:"chat_jid"`
}
type Message struct {
	Chat
	ID string `json:"message_id"`
}

func (m Message) request() request { return request{Chat: m.JID, ID: m.ID} }

type Send struct {
	Recipient string `json:"recipient" jsonschema:"International phone number or exact WhatsApp JID"`
	Reply     string `json:"reply_to_message_id,omitempty" jsonschema:"ID of a message in the same chat to quote"`
}
type sendText struct {
	Send
	Text               string   `json:"message"`
	Mentions           []string `json:"mentions,omitempty" jsonschema:"Group member JIDs; include @digits in text for each"`
	PreviewURL         string   `json:"preview_url,omitempty" jsonschema:"HTTP(S) URL in message; requires preview_title"`
	PreviewTitle       string   `json:"preview_title,omitempty"`
	PreviewDescription string   `json:"preview_description,omitempty"`
}
type historyInput struct {
	Chat
	Count *int `json:"count,omitempty" jsonschema:"1..100 older messages (default 50)"`
}
type editInput struct {
	Message
	Text     string   `json:"message"`
	Mentions []string `json:"mentions,omitempty"`
}
type reactInput struct {
	Message
	Emoji string `json:"emoji"`
}
type forwardInput struct {
	Message
	Recipient string `json:"recipient"`
}
type receiptsInput struct {
	Chat
	IDs []string `json:"message_ids"`
}
type typingInput struct {
	Chat
	Typing bool `json:"typing"`
}
type pollInput struct {
	Chat
	Name    string   `json:"name"`
	Options []string `json:"options"`
	Max     *int     `json:"max_selections,omitempty" jsonschema:"Default 1"`
}
type voteInput struct {
	Message
	Options []string `json:"options"`
}
type eventInput struct {
	Chat
	Name        string `json:"name"`
	Start       string `json:"start_time"`
	Description string `json:"description,omitempty"`
}
type groupInput struct {
	Name         string   `json:"name"`
	Participants []string `json:"participants"`
}
type memberInput struct {
	Chat
	Member string `json:"member_jid"`
	Action string `json:"action" jsonschema:"add, remove, promote or demote"`
}
type blockInput struct {
	Chat
	Blocked bool `json:"blocked"`
}
type deleteInput struct {
	Chat
	Last string `json:"last_message_id"`
}

func (a *app) groupMembers(ctx context.Context, in Chat) (row, error) {
	data, err := a.call(ctx, "group-members", request{Chat: in.JID})
	if err != nil {
		return nil, err
	}
	members, ok := data["members"].([]any)
	if !ok {
		return nil, errors.New("invalid group membership response")
	}
	ids := make([]string, 0, len(members)*2)
	for _, entry := range members {
		m, ok := entry.(row)
		if !ok {
			return nil, errors.New("invalid group participant")
		}
		for _, key := range []string{"phone_jid", "jid"} {
			if jid, ok := m[key].(string); ok && jid != "" {
				ids = append(ids, jid)
			}
		}
	}
	names, err := a.index.ContactNames(ctx, ids)
	if err != nil {
		return nil, err
	}
	for _, entry := range members {
		m := entry.(row)
		for _, key := range []string{"phone_jid", "jid"} {
			jid, _ := m[key].(string)
			if name := names[jid]; name != "" {
				m["name"] = name
				break
			}
		}
	}
	return data, nil
}

func (a *app) status(ctx context.Context, _ struct{}) (row, error) {
	data, err := a.call(ctx, "status", request{})
	if err != nil {
		return nil, err
	}
	bridgeReadOnly, ok := data["read_only"].(bool)
	if !ok {
		return nil, errors.New("invalid bridge status: missing or invalid read_only flag")
	}
	readOnly := a.cfg.ReadOnly || bridgeReadOnly
	data["bridge_read_only"] = bridgeReadOnly
	data["mcp_read_only"] = a.cfg.ReadOnly
	data["read_only"] = readOnly
	data["can_send"] = !readOnly && data["connected"] == true && data["logged_in"] == true
	return data, nil
}

func (a *app) registerActions(s *sdk.Server) {
	add(s, "status", "Check connection, pairing, offline sync and whether this client can send. read_only combines the MCP and bridge restrictions.", remoteRead, a.status)
	add(s, "get_group_members", "Get the current group name, member JIDs, names and roles.", remoteRead, a.groupMembers)
	add(s, "get_business_profile", "Get public business profile details for a direct contact.", remoteRead, func(ctx context.Context, in Chat) (row, error) {
		return a.call(ctx, "business", request{Chat: in.JID})
	})
	add(s, "request_history", "Request older messages asynchronously from your phone. Check get_history_coverage later.", remoteRead, func(ctx context.Context, in historyInput) (row, error) {
		return a.call(ctx, "history", request{Chat: in.JID, Count: value(in.Count, 50)})
	})
	add(s, "download_media", "Download one attachment locally. For a reply to media use the quoted_id.", remoteRead, func(ctx context.Context, in Message) (row, error) {
		return a.call(ctx, "download", in.request())
	})
	add(s, "transcribe_audio", "Transcribe a voice note, audio file or video locally with whisper.cpp.", remoteRead, a.transcribe)
	sdk.AddTool(s, &sdk.Tool{Name: "view_media", Description: "Return a scaled image, sticker or up to six video frames. Requires FFmpeg.", Annotations: remoteRead}, a.preview)
	if a.cfg.ReadOnly {
		return
	}
	add(s, "send_message", "Send text, optionally with mentions, a quote or a supplied link preview. No site is fetched.", write, func(ctx context.Context, in sendText) (row, error) {
		return a.call(ctx, "send", request{Recipient: in.Recipient, Text: in.Text, Reply: in.Reply, Mentions: in.Mentions,
			PreviewURL: in.PreviewURL, PreviewTitle: in.PreviewTitle, PreviewDescription: in.PreviewDescription})
	})
	add(s, "send_file", "Send an outbox file. Images, videos and documents allow captions. Stickers require WebP.", write, a.sendFile)
	add(s, "send_audio_message", "Send an outbox file as a voice note. Requires FFmpeg unless already Ogg Opus.", write, a.sendVoice)
	add(s, "edit_message", "Edit your own text message within WhatsApp's edit window.", destructive, func(ctx context.Context, in editInput) (row, error) {
		return a.call(ctx, "edit", request{Chat: in.JID, ID: in.ID, Text: in.Text, Mentions: in.Mentions})
	})
	add(s, "delete_message", "Revoke your own message for everyone within WhatsApp's time limit.", destructive, func(ctx context.Context, in Message) (row, error) {
		return a.call(ctx, "delete", in.request())
	})
	add(s, "react_to_message", "React with an emoji or pass an empty string to remove your reaction.", write, func(ctx context.Context, in reactInput) (row, error) {
		return a.call(ctx, "react", request{Chat: in.JID, ID: in.ID, Emoji: in.Emoji})
	})
	add(s, "forward_message", "Forward one message from chat_jid to the specified recipient, marked as forwarded.", write, func(ctx context.Context, in forwardInput) (row, error) {
		return a.call(ctx, "forward", request{Chat: in.JID, ID: in.ID, Recipient: in.Recipient})
	})
	add(s, "mark_messages_read", "Send read receipts for 1..100 incoming messages in one chat.", write, func(ctx context.Context, in receiptsInput) (row, error) {
		return a.call(ctx, "mark-read", request{Chat: in.JID, IDs: in.IDs})
	})
	add(s, "send_typing", "Start or stop the typing indicator.", write, func(ctx context.Context, in typingInput) (row, error) {
		return a.call(ctx, "typing", request{Chat: in.JID, Typing: in.Typing})
	})
	add(s, "send_poll", "Send a native WhatsApp poll with 2..12 distinct options.", write, func(ctx context.Context, in pollInput) (row, error) {
		return a.call(ctx, "send-poll", request{Chat: in.JID, Name: in.Name, Options: in.Options, MaxSelections: value(in.Max, 1)})
	})
	add(s, "vote_poll", "Vote using exact poll option names. An empty array clears your vote.", write, func(ctx context.Context, in voteInput) (row, error) {
		return a.call(ctx, "vote-poll", request{Chat: in.JID, ID: in.ID, Options: in.Options})
	})
	add(s, "create_event", "Send a native group event with a future RFC 3339 start time including the UTC offset.", write, func(ctx context.Context, in eventInput) (row, error) {
		return a.call(ctx, "create-event", request{Chat: in.JID, Name: in.Name, Start: in.Start, Text: in.Description})
	})
	if len(a.cfg.Allowed) == 0 {
		add(s, "create_group", "Create a group with the specified phone numbers or contact JIDs. Check participants_not_added.", write, func(ctx context.Context, in groupInput) (row, error) {
			return a.call(ctx, "create-group", request{Name: in.Name, Participants: in.Participants})
		})
	}
	add(s, "leave_group", "Leave the specified WhatsApp group.", destructive, func(ctx context.Context, in Chat) (row, error) {
		return a.call(ctx, "leave-group", request{Chat: in.JID})
	})
	if !a.cfg.Admin {
		return
	}
	add(s, "update_group_member", "Change one participant's membership or role in a group you administer.", destructive, func(ctx context.Context, in memberInput) (row, error) {
		switch in.Action {
		case "add", "remove", "promote", "demote":
		default:
			return nil, errors.New("invalid participant action")
		}
		return a.call(ctx, "participant", request{Chat: in.JID, Recipient: in.Member, Action: in.Action})
	})
	add(s, "set_contact_blocked", "Block or unblock one direct contact.", destructive, func(ctx context.Context, in blockInput) (row, error) {
		action := "unblock"
		if in.Blocked {
			action = "block"
		}
		return a.call(ctx, "block", request{Chat: in.JID, Action: action})
	})
	add(s, "delete_chat", "Delete a direct chat and its media on linked devices. Confirm the reviewed last_message_id with the user.", destructive, func(ctx context.Context, in deleteInput) (row, error) {
		return a.call(ctx, "delete-chat", request{Chat: in.JID, ID: in.Last})
	})
}
