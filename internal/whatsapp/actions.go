package whatsapp

import (
	"cmp"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/url"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/proto"

	"github.com/DariuszPorowski/whatsapp-mcp/internal/bridge"
	"github.com/DariuszPorowski/whatsapp-mcp/internal/config"
	"github.com/DariuszPorowski/whatsapp-mcp/internal/media"
	"github.com/DariuszPorowski/whatsapp-mcp/internal/store"
)

func parseJID(raw string) (types.JID, error) {
	jid, err := config.NormalizeJID(raw)
	if err != nil {
		return types.EmptyJID, err
	}
	return types.ParseJID(jid)
}

func (b *Device) target(ctx context.Context, raw string) (types.JID, error) {
	id, err := parseJID(raw)
	if err != nil {
		return id, err
	}
	canonical, err := b.storedChat(ctx, id)
	if err != nil {
		return id, err
	}
	if b.allowed != nil && !b.allowed[id.String()] && !b.allowed[canonical.String()] {
		for alias := range b.allowed {
			if !strings.HasSuffix(alias, "@lid") {
				continue
			}
			pn, err := store.ResolveAlias(ctx, b.db, alias)
			if err != nil {
				return id, err
			}
			if pn == canonical.String() {
				return canonical, nil
			}
		}
		return id, errors.New("chat not allowed")
	}
	return canonical, nil
}

func (b *Device) storedChat(ctx context.Context, id types.JID) (types.JID, error) {
	canonical, err := b.resolve(ctx, id, types.EmptyJID)
	if err != nil {
		return id, err
	}
	if canonical.Server == types.HiddenUserServer {
		pn, err := store.ResolveAlias(ctx, b.db, canonical.String())
		if err != nil {
			return id, err
		}
		canonical, err = types.ParseJID(pn)
		if err != nil {
			return id, err
		}
	}
	return canonical, nil
}

func (b *Device) Action(ctx context.Context, op string, q bridge.Request) (bridge.Result, error) {
	if op == "create-group" {
		return b.createGroup(ctx, q)
	}
	dest := q.Chat
	if op == "send" || op == "forward" {
		dest = q.Recipient
	}
	chat, err := b.target(ctx, dest)
	if err != nil {
		return nil, err
	}
	switch op {
	case "business", "block", "delete-chat", "participant":
		return b.accountAction(ctx, op, chat, q)
	case "mute", "archive":
		return b.changeSetting(ctx, chat, op, q)
	case "shared-groups":
		return b.sharedGroups(ctx, chat)
	case "download":
		r, err := store.LoadRecord(ctx, b.db, chat, q.ID)
		if err != nil {
			return nil, err
		}
		path, err := b.download(ctx, r, q.SkipRetry)
		if err != nil {
			return nil, err
		}
		return bridge.Result{"file_path": path, "filename": r.Filename, "media_type": r.Type, "mime_type": r.MIME, "message": "Media downloaded"}, nil
	case "history":
		if q.Count < 1 || q.Count > 100 {
			return nil, errors.New("count must be 1..100")
		}
		r, err := store.HistoryAnchor(ctx, b.db, chat, q.BeforeID, q.BeforeDate)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return nil, errors.New("no stored message in this chat matches the history anchor")
			}
			return nil, err
		}
		original := r.Original()
		_, err = b.network.SendPeerMessage(ctx, b.client.BuildHistorySyncRequest(&original, q.Count))
		return bridge.Result{"message": "History requested; check coverage after phone sync", "anchor": bridge.Result{"message_id": r.Info.ID, "chat_jid": chat.String(), "timestamp": r.Info.Timestamp.UTC()}}, err
	case "group-members", "leave-group":
		if chat.Server != types.GroupServer {
			return nil, errors.New("a group JID is required")
		}
		if op == "leave-group" {
			return bridge.Result{"message": "Left group"}, b.client.LeaveGroup(ctx, chat)
		}
		group, err := b.network.GetGroupInfo(ctx, chat)
		if err != nil {
			return nil, err
		}
		if q.Limit == 0 {
			q.Limit = 50
		}
		if q.Limit < 1 || q.Limit > 100 || q.Page < 0 || q.Page > 1_000_000 {
			return nil, errors.New("invalid member page or limit")
		}
		participants := slices.Clone(group.Participants)
		slices.SortFunc(participants, func(a, b types.GroupParticipant) int { return strings.Compare(a.JID.String(), b.JID.String()) })
		start := min(q.Page*q.Limit, len(participants))
		end := min(start+q.Limit, len(participants))
		members := make([]bridge.Result, 0, end-start)
		for _, p := range participants[start:end] {
			members = append(members, bridge.Result{"jid": p.JID.String(), "phone_jid": p.PhoneNumber.String(), "lid": p.LID.String(),
				"name": p.DisplayName, "admin": p.IsAdmin, "owner": p.IsSuperAdmin})
		}
		data := bridge.Result{"name": group.Name, "topic": group.Topic, "participant_count": max(group.ParticipantCount, len(group.Participants)), "members": members, "has_more": end < len(group.Participants)}
		if !group.GroupCreated.IsZero() {
			data["created_at"] = group.GroupCreated.UTC()
		}
		return data, nil
	case "mark-read":
		return b.markRead(ctx, chat, q.IDs)
	case "typing":
		state := types.ChatPresencePaused
		if q.Typing {
			state = types.ChatPresenceComposing
		}
		return bridge.Result{"message": "Typing status sent"}, b.client.SendChatPresence(ctx, chat, state, types.ChatPresenceMediaText)
	}
	if chat.Server == types.HiddenUserServer {
		return nil, errors.New("unresolved LID; sync contacts or provide the phone number")
	}
	msg, err := b.build(ctx, op, chat, q)
	if err != nil {
		return nil, err
	}
	if q.ApprovedSequence != nil {
		var seq int64
		if err = b.db.QueryRowContext(ctx, "SELECT coalesce(max(review_seq),0) FROM messages WHERE chat_jid=?", chat.String()).Scan(&seq); err != nil {
			return nil, err
		}
		if chat.String() != q.Recipient || seq != *q.ApprovedSequence {
			return nil, errors.New("conversation changed during approval; send cancelled")
		}
	}
	sent, err := b.network.SendMessage(ctx, chat, msg)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) || errors.Is(err, whatsmeow.ErrMessageTimedOut) {
			return nil, fmt.Errorf("send outcome unknown; check the chat before retrying: %w", err)
		}
		return nil, fmt.Errorf("WhatsApp send failed: %w", err)
	}
	if op == "vote-poll" {
		return b.mirror(chat, msg, sent, &waE2E.PollVoteMessage{SelectedOptions: whatsmeow.HashPollOptions(q.Options)})
	}
	return b.sent(chat, msg, sent)
}

func (b *Device) sent(chat types.JID, msg *waE2E.Message, sent whatsmeow.SendResponse) (bridge.Result, error) {
	return b.mirror(chat, msg, sent, nil)
}

func (b *Device) mirror(chat types.JID, msg *waE2E.Message, sent whatsmeow.SendResponse, vote *waE2E.PollVoteMessage) (bridge.Result, error) {
	if sent.ID == "" {
		return nil, errors.New("incomplete WhatsApp acknowledgement; check your phone before resending")
	}
	if sent.Timestamp.IsZero() {
		return bridge.Result{"message": "Accepted by WhatsApp", "message_id": sent.ID, "chat_jid": chat.String(), "indexed": false,
			"warning": "WhatsApp returned no timestamp. Check the chat; do not resend."}, nil
	}
	e := (&events.Message{RawMessage: msg, Info: types.MessageInfo{ID: sent.ID, Timestamp: sent.Timestamp,
		MessageSource: types.MessageSource{Chat: chat, Sender: b.client.Store.GetJID().ToNonAD(), IsFromMe: true, IsGroup: chat.Server == types.GroupServer}}}).UnwrapRaw()
	// The remote send already happened, even if the HTTP caller disconnected.
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	r := extract(e)
	result := bridge.Result{"message": "Accepted by WhatsApp", "message_id": sent.ID, "chat_jid": chat.String(), "timestamp": sent.Timestamp.UTC(), "indexed": false}
	if r == nil {
		result["warning"] = "Accepted but not indexed: unsupported content. Do not resend."
		return result, nil
	}
	if r.Info.ID != sent.ID {
		result["target_message_id"] = r.Info.ID
	}
	setVote(r, vote)
	if err := b.live(ctx, r); err != nil {
		log.Printf("WhatsApp accepted an action but the index update failed: %v", err)
		result["warning"] = "WhatsApp accepted the action but local storage failed. Do not resend."
		return result, nil
	}
	result["indexed"] = true
	return result, nil
}

func (b *Device) build(ctx context.Context, op string, chat types.JID, q bridge.Request) (*waE2E.Message, error) {
	switch op {
	case "send", "edit":
		if strings.TrimSpace(q.Text) == "" && (q.MediaPath == "" || op == "edit") {
			return nil, errors.New("message cannot be empty")
		}
		c, err := b.messageContext(ctx, chat, q)
		if err != nil {
			return nil, err
		}
		if q.PreviewURL != "" {
			u, err := url.Parse(q.PreviewURL)
			if err != nil || u.Hostname() == "" || (u.Scheme != "http" && u.Scheme != "https") ||
				!strings.Contains(q.Text, q.PreviewURL) || q.PreviewTitle == "" || op != "send" || q.MediaPath != "" {
				return nil, errors.New("preview requires a title and HTTP(S) URL included in the text")
			}
			return &waE2E.Message{ExtendedTextMessage: &waE2E.ExtendedTextMessage{
				Text: &q.Text, MatchedText: &q.PreviewURL, Title: &q.PreviewTitle, Description: &q.PreviewDescription,
				PreviewType: waE2E.ExtendedTextMessage_NONE.Enum(), ContextInfo: c,
			}}, nil
		}
		if op == "edit" {
			r, err := store.LoadRecord(ctx, b.db, chat, q.ID)
			if err != nil {
				return nil, err
			}
			if !r.Info.IsFromMe || r.Kind != "text" {
				return nil, errors.New("only your own text messages can be edited")
			}
			return b.client.BuildEdit(chat, q.ID, media.Attachment{}.Message(q.Text, c)), nil
		}
		var m media.Attachment
		if q.MediaPath != "" {
			data, err := media.ReadUpload(b.outbox, q.MediaPath)
			if err != nil {
				return nil, err
			}
			if q.ApprovedSequence != nil && fmt.Sprintf("%x", sha256.Sum256(data)) != q.ApprovedHash {
				return nil, errors.New("attachment changed after review; send cancelled")
			}
			m, err = media.PrepareUpload(q.MediaPath, data, q.Voice, q.Sticker)
			if err != nil {
				return nil, err
			}
			if m.MIME == "image/gif" {
				data, err = media.AnimatedGIF(ctx, data)
				if err != nil {
					return nil, err
				}
				m.Type, m.MIME, m.GIF = "video", "video/mp4", true
			}
			if (m.Type == "audio" || m.Type == "sticker") && q.Text != "" {
				return nil, errors.New("audio and stickers do not support captions")
			}
			upload, err := b.network.Upload(ctx, data, m.GetMediaType())
			if err != nil {
				return nil, fmt.Errorf("WhatsApp upload failed: %w", err)
			}
			m.URL, m.DirectPath, m.Key, m.Hash, m.EncHash, m.Length = upload.URL, upload.DirectPath, upload.MediaKey, upload.FileSHA256, upload.FileEncSHA256, upload.FileLength
		}
		return m.Message(q.Text, c), nil
	case "forward":
		source, err := b.target(ctx, q.Chat)
		if err != nil {
			return nil, err
		}
		r, err := store.LoadRecord(ctx, b.db, source, q.ID)
		if err != nil {
			return nil, err
		}
		if r.Kind != "text" && r.Type == "" {
			return nil, errors.New("only text and media can be forwarded")
		}
		return r.Message(r.Content, &waE2E.ContextInfo{IsForwarded: new(true), ForwardingScore: proto.Uint32(1)}), nil
	case "send-poll":
		if strings.TrimSpace(q.Name) == "" || len(q.Options) < 2 || len(q.Options) > 12 || q.MaxSelections < 1 || q.MaxSelections > len(q.Options) {
			return nil, errors.New("provide a poll name, 2..12 options and a valid selection count")
		}
		for i, opt := range q.Options {
			if strings.TrimSpace(opt) == "" || slices.Contains(q.Options[:i], opt) {
				return nil, errors.New("poll options must be distinct and nonempty")
			}
		}
		return b.client.BuildPollCreation(q.Name, q.Options, q.MaxSelections), nil
	case "create-event":
		start, err := time.Parse(time.RFC3339, q.Start)
		if err != nil || chat.Server != types.GroupServer || strings.TrimSpace(q.Name) == "" || !start.After(time.Now()) {
			return nil, errors.New("provide a group JID, event name and future RFC 3339 start_time with timezone")
		}
		return &waE2E.Message{EventMessage: &waE2E.EventMessage{Name: &q.Name, Description: &q.Text, StartTime: new(start.Unix())}}, nil
	}
	r, err := store.LoadRecord(ctx, b.db, chat, q.ID)
	if err != nil {
		return nil, err
	}
	if r.Kind == "deleted" {
		return nil, errors.New("message already deleted")
	}
	switch op {
	case "delete":
		if !r.Info.IsFromMe {
			return nil, errors.New("only your own messages can be revoked")
		}
		return b.client.BuildRevoke(chat, types.EmptyJID, q.ID), nil
	case "react":
		if utf8.RuneCountInString(q.Emoji) > 16 {
			return nil, errors.New("use a single emoji or an empty string to remove a reaction")
		}
		return b.client.BuildReaction(chat, r.Original().Sender, q.ID, q.Emoji), nil
	case "vote-poll":
		var choices []string
		if r.Kind != "poll" || json.Unmarshal([]byte(r.PollOptions), &choices) != nil {
			return nil, errors.New("target is not a poll")
		}
		if r.MaxSelections > 0 && len(q.Options) > r.MaxSelections {
			return nil, errors.New("too many options selected")
		}
		for i, opt := range q.Options {
			if !slices.Contains(choices, opt) || slices.Contains(q.Options[:i], opt) {
				return nil, errors.New("invalid poll option")
			}
		}
		original := r.Original()
		return b.client.BuildPollVote(ctx, &original, q.Options)
	}
	return nil, errors.New("unsupported operation")
}

func (b *Device) messageContext(ctx context.Context, chat types.JID, q bridge.Request) (*waE2E.ContextInfo, error) {
	if q.Reply == "" && len(q.Mentions) == 0 {
		return nil, nil
	}
	c := &waE2E.ContextInfo{}
	if q.Reply != "" {
		r, err := store.LoadRecord(ctx, b.db, chat, q.Reply)
		if err != nil {
			return nil, err
		}
		if r.Kind == "deleted" || r.Kind == "view_once" {
			return nil, errors.New("cannot quote unavailable content")
		}
		c.StanzaID, c.Participant = &q.Reply, new(r.Original().Sender.String())
		c.QuotedMessage = r.Message(r.Content, nil)
	}
	for _, mention := range q.Mentions {
		j, err := parseJID(mention)
		if err != nil || j.Server == types.GroupServer || chat.Server != types.GroupServer || !strings.Contains(q.Text, "@"+j.User) {
			return nil, errors.New("include @<number or LID> in the group text for each mention")
		}
		c.MentionedJID = append(c.MentionedJID, j.String())
	}
	return c, nil
}

func (b *Device) markRead(ctx context.Context, chat types.JID, ids []string) (bridge.Result, error) {
	if len(ids) == 0 || len(ids) > 100 {
		return nil, errors.New("provide 1..100 incoming message IDs")
	}
	batches := make(map[types.JID][]string)
	for _, id := range ids {
		r, err := store.LoadRecord(ctx, b.db, chat, id)
		if err != nil {
			return nil, err
		}
		if r.Info.IsFromMe {
			return nil, errors.New("cannot mark your outgoing message as read")
		}
		sender := types.EmptyJID
		if r.Info.IsGroup {
			sender = r.Original().Sender
		}
		batches[sender] = append(batches[sender], id)
	}
	for sender, batch := range batches {
		if err := b.client.MarkRead(ctx, batch, time.Now(), chat, sender); err != nil {
			return nil, err
		}
		if err := store.MarkRead(ctx, b.db, chat, batch); err != nil {
			return nil, err
		}
	}
	return bridge.Result{"message": "Read receipts sent"}, nil
}

func (b *Device) createGroup(ctx context.Context, q bridge.Request) (bridge.Result, error) {
	if b.allowed != nil {
		return nil, errors.New("group creation disabled with a chat allowlist")
	}
	if strings.TrimSpace(q.Name) == "" || utf8.RuneCountInString(q.Name) > 25 || len(q.Participants) == 0 {
		return nil, errors.New("provide a group name (1..25 characters) and participants")
	}
	var participants []types.JID
	for _, raw := range q.Participants {
		j, err := b.target(ctx, raw)
		if err != nil || j.Server != types.DefaultUserServer {
			return nil, errors.New("participants must be phone numbers or resolved contacts")
		}
		participants = append(participants, j)
	}
	g, err := b.client.CreateGroup(ctx, whatsmeow.ReqCreateGroup{Name: q.Name, Participants: participants})
	if err != nil {
		return nil, err
	}
	data := bridge.Result{"chat_jid": g.JID.String(), "message": "Group created"}
	var failed []string
	for _, p := range g.Participants {
		if p.Error != 0 {
			failed = append(failed, p.JID.String())
		}
	}
	if len(failed) > 0 {
		data["participants_not_added"] = failed
	}
	if err = store.Transaction(ctx, b.db, func(tx *sql.Tx) error { return store.SaveChat(tx, g.JID.String(), cmp.Or(g.Name, q.Name), time.Time{}) }); err != nil {
		return nil, fmt.Errorf("group %s created but local save failed: %w", g.JID, err)
	}
	return data, nil
}
