package bridge

import (
	"cmp"
	"context"
	"crypto/subtle"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/proto"
)

type request struct {
	Recipient          string   `json:"recipient"`
	Chat               string   `json:"chat_jid"`
	ID                 string   `json:"message_id"`
	IDs                []string `json:"message_ids"`
	Text               string   `json:"message"`
	MediaPath          string   `json:"media_path"`
	Voice              bool     `json:"voice"`
	Sticker            bool     `json:"sticker"`
	Reply              string   `json:"reply_to_message_id"`
	Mentions           []string `json:"mentions"`
	Emoji              string   `json:"emoji"`
	Name               string   `json:"name"`
	Participants       []string `json:"participants"`
	Count              int      `json:"count"`
	Options            []string `json:"options"`
	MaxSelections      int      `json:"max_selections"`
	Start              string   `json:"start_time"`
	Typing             bool     `json:"typing"`
	Action             string   `json:"action"`
	PreviewURL         string   `json:"preview_url"`
	PreviewTitle       string   `json:"preview_title"`
	PreviewDescription string   `json:"preview_description"`
}

type result map[string]any

var address = regexp.MustCompile(`^(?:[0-9]{5,15}@s\.whatsapp\.net|[0-9]+@lid|[0-9]+(?:-[0-9]+)?@g\.us)$`)

func parseJID(raw string) (types.JID, error) {
	raw = strings.TrimSpace(raw)
	if !strings.Contains(raw, "@") {
		raw = strings.NewReplacer(" ", "", "-", "", "(", "", ")", "").Replace(strings.TrimPrefix(raw, "+")) + "@s.whatsapp.net"
	}
	if !address.MatchString(raw) {
		return types.EmptyJID, errors.New("use an international phone number or a direct, LID or group JID")
	}
	return types.ParseJID(raw)
}

func (b *bridge) target(ctx context.Context, raw string) (types.JID, error) {
	id, err := parseJID(raw)
	if err != nil {
		return id, err
	}
	canonical, err := b.resolve(ctx, id, types.EmptyJID)
	if err != nil {
		return id, err
	}
	if canonical.Server == types.HiddenUserServer {
		var pn string
		err = b.db.QueryRowContext(ctx, "SELECT pn FROM aliases WHERE lid=?", canonical.String()).Scan(&pn)
		if err == nil {
			canonical, err = types.ParseJID(pn)
		}
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return id, err
		}
	}
	if b.allowed != nil && !b.allowed[id] && !b.allowed[canonical] {
		return id, errors.New("chat not allowed")
	}
	return canonical, nil
}

func respond(w http.ResponseWriter, status int, data result) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	data["success"] = status < 400
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(data)
}

func (b *bridge) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/events", b.stream)
	mux.HandleFunc("GET /api/status", func(w http.ResponseWriter, r *http.Request) {
		data := result{"connected": b.network.IsConnected(), "logged_in": b.network.IsLoggedIn(), "offline_sync_complete": b.caughtUp.Load(), "read_only": b.readOnly}
		if ts := b.lastSync.Load(); ts > 0 {
			data["last_history_sync"] = time.Unix(ts, 0).UTC()
		}
		respond(w, 200, data)
	})
	operations := []string{"send", "download", "edit", "delete", "react", "forward", "history", "mark-read", "group-members", "create-group", "leave-group", "typing", "send-poll", "vote-poll", "create-event", "business"}
	if b.admin {
		operations = append(operations, "block", "delete-chat", "participant")
	}
	for _, op := range operations {
		mux.HandleFunc("POST /api/"+op, func(w http.ResponseWriter, r *http.Request) {
			write := op != "download" && op != "group-members" && op != "history" && op != "business"
			if write && b.readOnly {
				respond(w, 403, result{"message": "bridge is read-only"})
				return
			}
			if t, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type")); t != "application/json" {
				respond(w, 415, result{"message": "expected application/json"})
				return
			}
			var q request
			d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 256<<10))
			d.DisallowUnknownFields()
			if err := d.Decode(&q); err != nil || d.Decode(new(any)) != io.EOF {
				respond(w, 400, result{"message": "invalid or oversized JSON request"})
				return
			}
			if !b.network.IsConnected() || !b.network.IsLoggedIn() {
				respond(w, 503, result{"message": "WhatsApp not connected; check the bridge and Linked Devices"})
				return
			}
			if write && !b.limiter.Allow() {
				respond(w, 429, result{"message": "too many outgoing actions; wait before trying again"})
				return
			}
			ctx, cancel := context.WithTimeout(r.Context(), 90*time.Second)
			defer cancel()
			data, err := b.action(ctx, op, q)
			if err != nil {
				status := 400
				if errors.Is(err, sql.ErrNoRows) {
					status = 404
				}
				if errors.Is(err, context.DeadlineExceeded) {
					status = 504
				}
				respond(w, status, result{"message": err.Error()})
				return
			}
			respond(w, 200, data)
		})
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host, _, err := net.SplitHostPort(r.Host)
		if err != nil {
			host = r.Host
		}
		if (host != "localhost" && host != "127.0.0.1") || r.Header.Get("Origin") != "" || r.Header.Get("Sec-Fetch-Site") != "" {
			respond(w, 403, result{"message": "use a local non-browser client"})
			return
		}
		if b.token == "" || subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte("Bearer "+b.token)) != 1 {
			respond(w, 401, result{"message": "invalid bridge token; check WHATSAPP_STORE_DIR"})
			return
		}
		mux.ServeHTTP(w, r)
	})
}

func (b *bridge) action(ctx context.Context, op string, q request) (result, error) {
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
	case "download":
		r, err := loadRecord(ctx, b.db, chat, q.ID)
		if err != nil {
			return nil, err
		}
		path, err := b.download(ctx, r)
		if err != nil {
			return nil, err
		}
		return result{"path": path, "file_path": path, "filename": r.filename, "media_type": r.typ, "mime_type": r.mime, "message": "Media downloaded"}, nil
	case "history":
		if q.Count < 1 || q.Count > 100 {
			return nil, errors.New("count must be 1..100")
		}
		var oldest string
		err = b.db.QueryRowContext(ctx, "SELECT id FROM messages WHERE chat_jid=? ORDER BY timestamp,id LIMIT 1", chat.String()).Scan(&oldest)
		if err != nil {
			return nil, fmt.Errorf("history requires an existing message: %w", err)
		}
		r, err := loadRecord(ctx, b.db, chat, oldest)
		if err != nil {
			return nil, err
		}
		original := r.original()
		_, err = b.client.SendPeerMessage(ctx, b.client.BuildHistorySyncRequest(&original, q.Count))
		return result{"message": "History requested; check coverage after phone sync"}, err
	case "group-members", "leave-group":
		if chat.Server != types.GroupServer {
			return nil, errors.New("a group JID is required")
		}
		if op == "leave-group" {
			return result{"message": "Left group"}, b.client.LeaveGroup(ctx, chat)
		}
		group, err := b.client.GetGroupInfo(ctx, chat)
		if err != nil {
			return nil, err
		}
		members := make([]result, 0, len(group.Participants))
		for _, p := range group.Participants {
			members = append(members, result{"jid": p.JID.String(), "phone_jid": p.PhoneNumber.String(), "lid": p.LID.String(),
				"name": p.DisplayName, "admin": p.IsAdmin, "owner": p.IsSuperAdmin})
		}
		return result{"name": group.Name, "members": members}, nil
	case "mark-read":
		return b.markRead(ctx, chat, q.IDs)
	case "typing":
		state := types.ChatPresencePaused
		if q.Typing {
			state = types.ChatPresenceComposing
		}
		return result{"message": "Typing status sent"}, b.client.SendChatPresence(ctx, chat, state, types.ChatPresenceMediaText)
	}
	if chat.Server == types.HiddenUserServer {
		return nil, errors.New("unresolved LID; sync contacts or provide the phone number")
	}
	msg, err := b.build(ctx, op, chat, q)
	if err != nil {
		return nil, err
	}
	sent, err := b.network.SendMessage(ctx, chat, msg)
	if err != nil {
		return nil, fmt.Errorf("WhatsApp send failed: %w", err)
	}
	return b.sent(chat, msg, sent)
}

func (b *bridge) sent(chat types.JID, msg *waE2E.Message, sent whatsmeow.SendResponse) (result, error) {
	if sent.ID == "" || sent.Timestamp.IsZero() {
		return nil, errors.New("incomplete WhatsApp acknowledgement; check your phone before resending")
	}
	e := (&events.Message{RawMessage: msg, Info: types.MessageInfo{ID: sent.ID, Timestamp: sent.Timestamp,
		MessageSource: types.MessageSource{Chat: chat, Sender: b.client.Store.GetJID().ToNonAD(), IsFromMe: true, IsGroup: chat.Server == types.GroupServer}}}).UnwrapRaw()
	// The remote send already happened, even if the HTTP caller disconnected.
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	r := extract(e)
	if r == nil {
		return nil, fmt.Errorf("WhatsApp accepted %s but its content could not be indexed; do not resend", sent.ID)
	}
	if err := b.live(ctx, r); err != nil {
		return nil, fmt.Errorf("WhatsApp accepted %s but local storage failed; do not resend: %w", sent.ID, err)
	}
	id := r.info.ID
	return result{"message": "Accepted by WhatsApp", "id": id, "message_id": id, "chat_jid": chat.String(), "timestamp": sent.Timestamp.UTC()}, nil
}

func (b *bridge) build(ctx context.Context, op string, chat types.JID, q request) (*waE2E.Message, error) {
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
			r, err := loadRecord(ctx, b.db, chat, q.ID)
			if err != nil {
				return nil, err
			}
			if !r.info.IsFromMe || r.kind != "text" {
				return nil, errors.New("only your own text messages can be edited")
			}
			return b.client.BuildEdit(chat, q.ID, media{}.message(q.Text, c)), nil
		}
		var m media
		if q.MediaPath != "" {
			data, err := readUpload(b.outbox, q.MediaPath)
			if err != nil {
				return nil, err
			}
			m, err = prepareUpload(q.MediaPath, data, q.Voice, q.Sticker)
			if err != nil {
				return nil, err
			}
			if (m.typ == "audio" || m.typ == "sticker") && q.Text != "" {
				return nil, errors.New("audio and stickers do not support captions")
			}
			upload, err := b.network.Upload(ctx, data, m.GetMediaType())
			if err != nil {
				return nil, fmt.Errorf("WhatsApp upload failed: %w", err)
			}
			m.url, m.directPath, m.key, m.hash, m.encHash, m.length = upload.URL, upload.DirectPath, upload.MediaKey, upload.FileSHA256, upload.FileEncSHA256, upload.FileLength
		}
		return m.message(q.Text, c), nil
	case "forward":
		source, err := b.target(ctx, q.Chat)
		if err != nil {
			return nil, err
		}
		r, err := loadRecord(ctx, b.db, source, q.ID)
		if err != nil {
			return nil, err
		}
		if r.kind != "text" && r.typ == "" {
			return nil, errors.New("only text and media can be forwarded")
		}
		return r.message(r.content, &waE2E.ContextInfo{IsForwarded: proto.Bool(true), ForwardingScore: proto.Uint32(1)}), nil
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
		return &waE2E.Message{EventMessage: &waE2E.EventMessage{Name: &q.Name, Description: &q.Text, StartTime: proto.Int64(start.Unix())}}, nil
	}
	r, err := loadRecord(ctx, b.db, chat, q.ID)
	if err != nil {
		return nil, err
	}
	if r.kind == "deleted" {
		return nil, errors.New("message already deleted")
	}
	switch op {
	case "delete":
		if !r.info.IsFromMe {
			return nil, errors.New("only your own messages can be revoked")
		}
		return b.client.BuildRevoke(chat, types.EmptyJID, q.ID), nil
	case "react":
		if utf8.RuneCountInString(q.Emoji) > 16 {
			return nil, errors.New("use a single emoji or an empty string to remove a reaction")
		}
		return b.client.BuildReaction(chat, r.original().Sender, q.ID, q.Emoji), nil
	case "vote-poll":
		var choices []string
		if r.kind != "poll" || json.Unmarshal([]byte(r.pollOptions), &choices) != nil {
			return nil, errors.New("target is not a poll")
		}
		if r.maxSelections > 0 && len(q.Options) > r.maxSelections {
			return nil, errors.New("too many options selected")
		}
		for i, opt := range q.Options {
			if !slices.Contains(choices, opt) || slices.Contains(q.Options[:i], opt) {
				return nil, errors.New("invalid poll option")
			}
		}
		original := r.original()
		return b.client.BuildPollVote(ctx, &original, q.Options)
	}
	return nil, errors.New("unsupported operation")
}

func (b *bridge) messageContext(ctx context.Context, chat types.JID, q request) (*waE2E.ContextInfo, error) {
	if q.Reply == "" && len(q.Mentions) == 0 {
		return nil, nil
	}
	c := &waE2E.ContextInfo{}
	if q.Reply != "" {
		r, err := loadRecord(ctx, b.db, chat, q.Reply)
		if err != nil {
			return nil, err
		}
		if r.kind == "deleted" || r.kind == "view_once" {
			return nil, errors.New("cannot quote unavailable content")
		}
		c.StanzaID, c.Participant = &q.Reply, proto.String(r.original().Sender.String())
		c.QuotedMessage = r.message(r.content, nil)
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

func (b *bridge) markRead(ctx context.Context, chat types.JID, ids []string) (result, error) {
	if len(ids) == 0 || len(ids) > 100 {
		return nil, errors.New("provide 1..100 incoming message IDs")
	}
	batches := make(map[types.JID][]string)
	for _, id := range ids {
		r, err := loadRecord(ctx, b.db, chat, id)
		if err != nil {
			return nil, err
		}
		if r.info.IsFromMe {
			return nil, errors.New("cannot mark your outgoing message as read")
		}
		sender := types.EmptyJID
		if r.info.IsGroup {
			sender = r.original().Sender
		}
		batches[sender] = append(batches[sender], id)
	}
	for sender, batch := range batches {
		if err := b.client.MarkRead(ctx, batch, time.Now(), chat, sender); err != nil {
			return nil, err
		}
		if err := b.markLocal(ctx, chat, batch); err != nil {
			return nil, err
		}
	}
	return result{"message": "Read receipts sent"}, nil
}

func (b *bridge) createGroup(ctx context.Context, q request) (result, error) {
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
	data := result{"chat_jid": g.JID.String(), "message": "Group created"}
	var failed []string
	for _, p := range g.Participants {
		if p.Error != 0 {
			failed = append(failed, p.JID.String())
		}
	}
	if len(failed) > 0 {
		data["participants_not_added"] = failed
	}
	if err = transaction(ctx, b.db, func(tx *sql.Tx) error { return saveChat(tx, g.JID.String(), cmp.Or(g.Name, q.Name), time.Time{}) }); err != nil {
		return nil, fmt.Errorf("group %s created but local save failed: %w", g.JID, err)
	}
	return data, nil
}
