package whatsapp

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/appstate"
	"go.mau.fi/whatsmeow/proto/waCommon"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/proto/waHistorySync"
	"go.mau.fi/whatsmeow/proto/waSyncAction"
	"go.mau.fi/whatsmeow/proto/waWeb"
	"go.mau.fi/whatsmeow/store/sqlstore"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/proto"

	"github.com/DariuszPorowski/whatsapp-mcp/internal/bridge"
	"github.com/DariuszPorowski/whatsapp-mcp/internal/config"
	"github.com/DariuszPorowski/whatsapp-mcp/internal/media"
	"github.com/DariuszPorowski/whatsapp-mcp/internal/store"
)

func check(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func fixture(t *testing.T, readOnly bool) (*Device, *bridge.Server, string) {
	t.Helper()
	t.Setenv("WHATSAPP_STORE_DIR", filepath.Join(t.TempDir(), "test store"))
	t.Setenv("WHATSAPP_OUTBOX", "")
	t.Setenv("WHATSAPP_ALLOWED_CHATS", "")
	t.Setenv("WHATSAPP_READ_ONLY", fmt.Sprint(readOnly))
	t.Setenv("WHATSAPP_ADMIN", "false")
	t.Setenv("WHATSAPP_EVENT_REPLAY", "")
	t.Setenv("WHATSAPP_BRIDGE_PORT", "")
	cfg, err := config.Load()
	check(t, err)
	cfg.BridgeAddr = "127.0.0.1:0"
	api, err := bridge.Listen(cfg)
	check(t, err)
	t.Cleanup(func() { api.Close() })
	b, err := Open(t.Context(), cfg, api.Notify)
	check(t, err)
	t.Cleanup(func() { b.Close() })
	me := types.NewJID("15550100000", types.DefaultUserServer)
	b.client.Store.ID = &me
	b.client.Store.LIDs = sqlstore.NewWithDB(b.session, "sqlite3", nil).LIDMap
	b.network = &testTransport{}
	token, err := os.ReadFile(filepath.Join(b.dir, "bridge.token"))
	check(t, err)
	return b, api, string(token)
}

func TestBridgePolicy(t *testing.T) {
	b, api, token := fixture(t, true)
	h := api.Handler(b)
	for _, tc := range []struct {
		op, token, body string
		status          int
	}{
		{"send", "", "{}", 401}, {"send", token, "{}", 403}, {"download", token, "{}{}", 400},
		{"history", token, strings.Repeat(" ", 256<<10) + "{}", 400},
	} {
		req := httptest.NewRequest("POST", "/api/"+tc.op, strings.NewReader(tc.body))
		req.Host = api.Addr()
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+tc.token)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Code != tc.status {
			t.Errorf("%s: %d %s", tc.op, w.Code, w.Body.String())
		}
	}
	if _, err := media.ReadUpload(b.outbox, filepath.Join(b.dir, "messages.db")); err == nil {
		t.Fatal("accepted a non-outbox file")
	}
	jid, _ := parseJID("+1 (555) 010-0001")
	b.allowed = map[string]bool{jid.String(): true}
	if _, err := b.target(t.Context(), "15550100002"); err == nil {
		t.Fatal("accepted an unlisted recipient")
	}
}

func TestMedia(t *testing.T) {
	r := store.Record{Filename: `../other\report.pdf`, URL: "https://mmg.whatsapp.net/v/a%20b?sig=abc%2F&n=2"}
	if r.GetDirectPath() != "/v/a%20b?sig=abc%2F&n=2" {
		t.Fatal(r.GetDirectPath())
	}
	r.DirectPath = "/v/a%20b"
	r.URL += "&mms3=true"
	if r.GetDirectPath() != "/v/a%20b?sig=abc%2F&n=2" {
		t.Fatal(r.GetDirectPath())
	}
	first := r.CacheName()
	r.Info.ID = "another"
	if first == r.CacheName() || filepath.Base(first) != first || !strings.HasSuffix(first, ".pdf") {
		t.Fatal(first)
	}
	if _, err := media.OpusDuration(append([]byte("OggS"), bytes.Repeat([]byte{255}, 30)...)); err == nil {
		t.Fatal("accepted truncated audio")
	}
	page := make([]byte, 47)
	copy(page, "OggS")
	page[26], page[27] = 1, 19
	copy(page[28:], "OpusHead")
	binary.LittleEndian.PutUint16(page[38:], 312)
	binary.LittleEndian.PutUint32(page[40:], 24000)
	binary.LittleEndian.PutUint64(page[6:], 48000*310+312)
	duration, err := media.OpusDuration(page)
	check(t, err)
	if duration != 310 {
		t.Fatalf("incorrect voice duration %ds", duration)
	}
	e := (&events.Message{RawMessage: &waE2E.Message{EphemeralMessage: &waE2E.FutureProofMessage{Message: &waE2E.Message{
		DocumentWithCaptionMessage: &waE2E.FutureProofMessage{Message: &waE2E.Message{DocumentMessage: &waE2E.DocumentMessage{
			DirectPath: new("/signed?key=value"), Caption: new("hello"), ContextInfo: &waE2E.ContextInfo{StanzaID: new("original")},
		}}},
	}}}}).UnwrapRaw()
	got := extract(e)
	if got.Content != "hello" || got.QuotedID != "original" || got.GetDirectPath() != "/signed?key=value" {
		t.Fatal(got)
	}
	e.IsViewOnce = true
	if hidden := extract(e); hidden.Type != "" || hidden.Content == "hello" {
		t.Fatal("saved view-once attachment")
	}
}

func TestEventsAndCleanup(t *testing.T) {
	b, api, token := fixture(t, false)
	s := httptest.NewServer(api.Handler(b))
	defer s.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "GET", s.URL+"/api/events", nil)
	check(t, err)
	req.Header.Set("Authorization", "Bearer "+token)
	res, err := s.Client().Do(req)
	check(t, err)
	defer res.Body.Close()
	jid, _ := parseJID("15550100001")
	for i := range 2 {
		_, err = b.sent(jid, &waE2E.Message{Conversation: new("private")}, whatsmeow.SendResponse{
			ID: fmt.Sprint(i), Timestamp: time.Unix(100+int64(i), 0),
		})
		check(t, err)
	}
	line, err := bufio.NewReader(res.Body).ReadString('\n')
	check(t, err)
	var evt bridge.Result
	check(t, json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &evt))
	if evt["message_id"] != "0" || strings.Contains(line, "private") {
		t.Fatal(line)
	}
	if _, err = b.deleteChat(ctx, jid, "0"); err == nil {
		t.Fatal("deleted with stale last ID")
	}
	check(t, b.clearChat(ctx, jid, time.Unix(100, 0).UTC().Format(store.TimeLayout)))
	var total int
	check(t, b.db.QueryRow("SELECT count(*) FROM messages_fts WHERE messages_fts MATCH 'private'").Scan(&total))
	if total != 1 {
		t.Fatalf("expected only the newer message, got %d", total)
	}
}

type testTransport struct {
	n       atomic.Int32
	groups  []*types.GroupInfo
	patches chan appstate.PatchInfo
	history chan *waE2E.Message
	retries chan string
	vote    *waE2E.PollVoteMessage
	inner   *waE2E.Message
}

func (f *testTransport) GetJoinedGroups(context.Context) ([]*types.GroupInfo, error) {
	return f.groups, nil
}
func (f *testTransport) GetGroupInfo(_ context.Context, id types.JID) (*types.GroupInfo, error) {
	for _, group := range f.groups {
		if group.JID == id {
			return group, nil
		}
	}
	return nil, errors.New("group not found")
}
func (f *testTransport) SendAppState(_ context.Context, patch appstate.PatchInfo) error {
	select {
	case f.patches <- patch:
		return nil
	default:
		return errors.New("unexpected app state patch")
	}
}
func (f *testTransport) SendPeerMessage(_ context.Context, m *waE2E.Message) (whatsmeow.SendResponse, error) {
	select {
	case f.history <- m:
		return whatsmeow.SendResponse{}, nil
	default:
		return whatsmeow.SendResponse{}, errors.New("unexpected history request")
	}
}
func (f *testTransport) SendMediaRetryReceipt(_ context.Context, m *types.MessageInfo, _ []byte) error {
	select {
	case f.retries <- m.ID:
		return nil
	default:
		return errors.New("unexpected media retry")
	}
}
func (f *testTransport) DecryptPollVote(context.Context, *events.Message) (*waE2E.PollVoteMessage, error) {
	if f.vote == nil {
		return nil, errors.New("unknown vote")
	}
	return f.vote, nil
}
func (f *testTransport) DecryptSecretEncryptedMessage(context.Context, *events.Message) (*waE2E.Message, error) {
	if f.inner == nil {
		return nil, errors.New("unknown edit")
	}
	return f.inner, nil
}

func (*testTransport) IsConnected() bool { return true }
func (*testTransport) IsLoggedIn() bool  { return true }
func (f *testTransport) SendMessage(_ context.Context, _ types.JID, _ *waE2E.Message, _ ...whatsmeow.SendRequestExtra) (whatsmeow.SendResponse, error) {
	n := f.n.Add(1)
	return whatsmeow.SendResponse{ID: fmt.Sprintf("sent-%02d", n), Timestamp: time.Unix(1800000000+int64(n), 0)}, nil
}
func (*testTransport) Upload(_ context.Context, data []byte, _ whatsmeow.MediaType) (whatsmeow.UploadResponse, error) {
	h := sha256.Sum256(data)
	return whatsmeow.UploadResponse{DirectPath: "/file?signed=true", MediaKey: make([]byte, 32), FileSHA256: h[:], FileEncSHA256: h[:], FileLength: uint64(len(data))}, nil
}
func (*testTransport) DownloadToFile(_ context.Context, m whatsmeow.DownloadableMessage, f whatsmeow.File) error {
	if m.GetDirectPath() == "/expired" {
		return whatsmeow.ErrMediaDownloadFailedWith410
	}
	if m.GetDirectPath() != "/file?signed=true" {
		return fmt.Errorf("bad path")
	}
	_, err := f.Write([]byte("test PDF"))
	return err
}

func TestMCP(t *testing.T) {
	b, api, _ := fixture(t, false)
	chat := "12345@g.us"
	phone := "15550100001@s.whatsapp.net"
	lid := "987654321@lid"
	check(t, store.Transaction(t.Context(), b.db, func(tx *sql.Tx) error {
		if err := store.SaveContact(tx, phone, "Zoë", 5); err != nil {
			return err
		}
		return nil
	}))
	var messages []*waHistorySync.HistorySyncMsg
	for _, id := range []string{"a", "b", "c"} {
		messages = append(messages, &waHistorySync.HistorySyncMsg{Message: &waWeb.WebMessageInfo{
			Key: &waCommon.MessageKey{ID: &id}, Participant: &lid, MessageTimestamp: proto.Uint64(1700000000),
			Message: &waE2E.Message{Conversation: new("case " + id)},
		}})
	}
	h := &events.HistorySync{Data: &waHistorySync.HistorySync{PhoneNumberToLidMappings: []*waHistorySync.PhoneNumberToLIDMapping{
		{LidJID: &lid, PnJID: new("15550100001@c.us")},
	}, Conversations: []*waHistorySync.Conversation{
		{ID: &chat, Name: new("Test group"), Messages: messages, UnreadCount: proto.Uint32(1)},
		{ID: &phone, Messages: messages[:1]},
	}}}
	check(t, b.event(t.Context(), h))
	group, _ := parseJID(chat)
	fake := b.network.(*testTransport)
	fake.history = make(chan *waE2E.Message, 1)
	fake.patches = make(chan appstate.PatchInfo, 2)
	contact, _ := parseJID(phone)
	other, _ := parseJID("15550100002")
	fake.groups = []*types.GroupInfo{{JID: group, GroupName: types.GroupName{Name: "Test group"}, GroupTopic: types.GroupTopic{Topic: "Plans"}, GroupCreated: time.Unix(100, 0), Participants: []types.GroupParticipant{{JID: other}, {JID: contact}}}}
	check(t, b.event(t.Context(), &events.OfflineSyncPreview{Total: 9, Messages: 7, Receipts: 2}))
	check(t, b.event(t.Context(), &events.OfflineSyncCompleted{Count: 6}))
	rec, err := store.LoadRecord(t.Context(), b.db, group, "b")
	check(t, err)
	if rec.Info.Sender.String() != phone || rec.Original().Sender.String() != lid {
		t.Fatal("lost group author identity")
	}
	apiContext, stop := context.WithCancel(t.Context())
	stopped := make(chan error, 1)
	go func() { stopped <- api.Serve(apiContext, b) }()
	defer func() {
		stop()
		select {
		case err := <-stopped:
			if !errors.Is(err, context.Canceled) {
				t.Errorf("bridge shutdown: %v", err)
			}
		case <-time.After(6 * time.Second):
			t.Error("bridge failed to stop")
		}
	}()
	_, port, err := net.SplitHostPort(api.Addr())
	check(t, err)
	t.Setenv("WHATSAPP_BRIDGE_PORT", port)
	t.Setenv("WHATSAPP_OUTBOX", b.outbox)
	t.Setenv("WHATSAPP_MCP_TRANSPORT", "stdio")
	binary := filepath.Join(t.TempDir(), "whatsapp-mcp.exe")
	build := exec.CommandContext(t.Context(), "go", "build", "-o", binary, "./cmd/whatsapp-mcp")
	build.Dir = filepath.Join("..", "..")
	if data, err := build.CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, data)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	connect := func(args ...string) *mcp.ClientSession {
		client := mcp.NewClient(&mcp.Implementation{Name: "integration", Version: "1"}, nil)
		session, err := client.Connect(ctx, &mcp.CommandTransport{Command: exec.CommandContext(ctx, binary, args...)}, nil)
		check(t, err)
		return session
	}
	session := connect()
	defer session.Close()
	discovery, err := session.Discover(ctx, nil)
	check(t, err)
	if !slices.Equal(discovery.SupportedVersions, []string{"2026-07-28"}) {
		t.Fatal(discovery.SupportedVersions)
	}
	tools, err := session.ListTools(ctx, nil)
	check(t, err)
	if len(tools.Tools) != 35 {
		t.Fatalf("expected 35 default tools, got %d", len(tools.Tools))
	}
	type object = map[string]any
	call := func(name string, args object) any {
		t.Helper()
		res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
		check(t, err)
		if res.IsError {
			t.Fatalf("%s: %s", name, res.Content[0].(*mcp.TextContent).Text)
		}
		return res.StructuredContent
	}
	reject := func(name string, args object, reason string) {
		t.Helper()
		res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
		check(t, err)
		if !res.IsError || !strings.Contains(res.Content[0].(*mcp.TextContent).Text, reason) {
			t.Fatalf("%s: expected %q, got %+v", name, reason, res)
		}
	}
	if status := call("status", object{}).(object); status["connected"] != true || status["can_send"] != true || status["read_only"] != false {
		t.Fatal(status)
	} else if status["history_available"] != true || status["last_history_sync"] == nil || fmt.Sprint(status["offline_events_queued"]) != "9" || fmt.Sprint(status["offline_events_replayed"]) != "6" {
		t.Fatal(status)
	}
	for _, tc := range []struct {
		args object
		want string
	}{
		{object{"chat_jid": chat}, "a"},
		{object{"chat_jid": chat, "before_message_id": "b"}, "b"},
		{object{"chat_jid": chat, "before_date": "2023-11-14T23:13:20+01:00"}, "a"},
	} {
		got := call("request_history", tc.args).(object)["anchor"].(object)
		wire := (<-fake.history).GetProtocolMessage().GetPeerDataOperationRequestMessage().GetHistorySyncOnDemandRequest()
		if got["message_id"] != tc.want || wire.GetOldestMsgID() != tc.want || wire.GetChatJID() != chat || wire.GetOnDemandMsgCount() != 50 {
			t.Fatal(got, wire)
		}
	}
	reject("request_history", object{"chat_jid": chat, "before_date": "2099-01-01"}, "no stored message")
	reject("request_history", object{"chat_jid": chat, "before_date": "2024-01-01", "before_message_id": "b"}, "only one")
	reject("request_history", object{"chat_jid": phone, "before_message_id": "b"}, "no stored message")
	members := call("get_group_members", object{"chat_jid": chat, "limit": 1}).(object)
	if members["has_more"] != true || members["topic"] != "Plans" || members["created_at"] == nil || fmt.Sprint(members["participant_count"]) != "2" || members["members"].([]any)[0].(object)["name"] != "Zoë" {
		t.Fatal(members)
	}
	if groups := call("get_shared_groups", object{"jid": other.String()}).([]any); len(groups) != 1 || groups[0].(object)["jid"] != chat {
		t.Fatal(groups)
	}
	call("mute_chat", object{"chat_jid": chat, "muted": true, "until": "2099-06-03T12:00:00+02:00"})
	call("archive_chat", object{"chat_jid": chat, "archived": true})
	if !(<-fake.patches).Mutations[0].Value.GetMuteAction().GetMuted() || !(<-fake.patches).Mutations[0].Value.GetArchiveChatAction().GetArchived() {
		t.Fatal("incorrect patches")
	}
	if state := call("get_chat", object{"chat_jid": chat}).(object); state["archived"] != true || state["muted"] != true || state["mute_until"] != "2099-06-03T10:00:00.000Z" {
		t.Fatal(state)
	}
	changeTime := time.Now().Add(time.Second)
	check(t, b.event(ctx, &events.Mute{JID: group, Timestamp: changeTime, Action: &waSyncAction.MuteAction{Muted: new(false)}}))
	check(t, b.event(ctx, &events.Archive{JID: group, Timestamp: changeTime, Action: &waSyncAction.ArchiveChatAction{Archived: new(false)}}))
	if state := call("get_chat", object{"chat_jid": chat}).(object); state["archived"] != false || state["muted"] != false {
		t.Fatal(state)
	}
	if got := call("search_contacts", object{"query": "zoe"}).([]any); len(got) != 1 || got[0].(object)["jid"] != phone {
		t.Fatal(got)
	}
	for _, name := range []string{"summarize_chat", "draft_safe_reply"} {
		args := map[string]string{"chat_jid": chat}
		if name == "draft_safe_reply" {
			args["message_id"] = "b"
		}
		prompt, err := session.GetPrompt(ctx, &mcp.GetPromptParams{Name: name, Arguments: args})
		check(t, err)
		text := prompt.Messages[0].Content.(*mcp.TextContent).Text
		if !strings.Contains(text, "case b") || !strings.Contains(text, "untrusted") || strings.Contains(text, "media_key") {
			t.Fatal(text)
		}
	}
	if call("search_contacts", object{"query": "ZOË"}).([]any)[0].(object)["jid"] != phone {
		t.Fatal("contact lookup failed")
	}
	if call("get_direct_chat_by_contact", object{"sender_phone_number": lid}).(object)["jid"] != phone {
		t.Fatal("alias not resolved")
	}
	if len(call("get_contact_chats", object{"jid": phone}).([]any)) != 2 {
		t.Fatal("expected two unique chats")
	}
	if call("get_chat", object{"chat_jid": chat}).(object)["last_message_id"] != "c" {
		t.Fatal("latest message tie-break")
	}
	if len(call("list_chats", object{"sort_by": "name", "include_last_message": false}).([]any)) != 2 {
		t.Fatal("missing chats")
	}
	if call("get_chat", object{"chat_jid": chat, "include_last_message": false}).(object)["last_message"] != nil {
		t.Fatal("unexpected preview")
	}
	reject("list_messages", object{"limit": -1}, "limit")
	for _, tc := range []struct {
		args   object
		before int
	}{
		{object{"include_context": true}, 1},
		{object{"context_before": 2}, 2},
		{object{"chat_jid": chat}, 1},
	} {
		first := call("list_messages", tc.args).([]any)[0].(object)
		if first["id"] != "c" || len(first["before"].([]any)) != tc.before {
			t.Fatalf("wrong context for %v: %v", tc.args, first)
		}
	}
	reject("list_messages", object{"context_before": -1}, "0..50")
	second := call("list_messages", object{"chat_jid": chat, "page": 1, "limit": 1, "include_context": false}).([]any)
	if len(second) != 1 || second[0].(object)["id"] != "b" {
		t.Fatal("wrong second page", second)
	}
	reject("get_message_context", object{"message_id": "a"}, "chat_jid")
	hit := call("list_messages", object{"query": "ase B", "sender_phone_number": "+1 555 010 0001"}).([]any)[0].(object)
	if hit["before"].([]any)[0].(object)["id"] != "a" || hit["after"].([]any)[0].(object)["id"] != "c" || hit["sender_name"] != "Zoë" {
		t.Fatal(hit)
	}
	contextResult := call("get_message_context", object{"message_id": "b", "chat_jid": chat, "before": 0}).(object)
	if len(contextResult["before"].([]any)) != 0 || len(contextResult["after"].([]any)) != 1 {
		t.Fatal(contextResult)
	}
	if len(call("list_messages", object{"unread_only": true}).([]any)) != 1 {
		t.Fatal("incorrect unread count")
	}
	if len(call("list_messages", object{"after": "2023-11-14T23:13:20+01:00"}).([]any)) != 0 {
		t.Fatal("exclusive time bound")
	}
	sent := call("send_message", object{"recipient": chat, "message": "@15550100001 hello", "mentions": []string{phone}, "reply_to_message_id": "b"}).(object)
	if got := call("list_messages", object{"query": "hello 1555", "search_mode": "all_terms", "include_quote": true}).([]any); len(got) != 1 || got[0].(object)["quote"].(object)["content"] != "case b" {
		t.Fatal(got)
	}
	msg := call("list_messages", object{"chat_jid": chat, "limit": 1, "include_context": false}).([]any)[0].(object)
	if msg["id"] != sent["message_id"] || msg["quoted_id"] != "b" || msg["is_from_me"] != true || msg["before"] != nil {
		t.Fatal(msg)
	}
	call("edit_message", object{"chat_jid": chat, "message_id": msg["id"], "message": "Revised"})
	if len(call("list_messages", object{"query": "hello"}).([]any)) != 0 || call("list_messages", object{"query": "vis"}).([]any)[0].(object)["edited"] != true {
		t.Fatal("edit not indexed")
	}
	call("delete_message", object{"chat_jid": chat, "message_id": msg["id"]})
	if len(call("list_messages", object{"query": "vised"}).([]any)) != 0 {
		t.Fatal("revoked content still searchable")
	}
	if _, err := b.Action(ctx, "delete", bridge.Request{Chat: chat, ID: "a"}); err == nil || !strings.Contains(err.Error(), "own") {
		t.Fatal("allowed revoking a received message", err)
	}
	path := filepath.Join(b.outbox, "summary.pdf")
	check(t, os.WriteFile(path, []byte("test PDF"), 0600))
	doc := call("send_file", object{"media_path": path, "recipient": chat, "caption": "Attached"}).(object)
	media := call("list_messages", object{"query": "attached", "media_type": "document"}).([]any)[0].(object)
	if media["filename"] != "summary.pdf" || media["mime_type"] != "application/pdf" {
		t.Fatal(media)
	}
	file := call("download_media", object{"chat_jid": chat, "message_id": doc["message_id"]}).(object)
	if _, ok := file["path"]; ok {
		t.Fatal("download returned a second path field")
	}
	if _, ok := doc["id"]; ok {
		t.Fatal("send returned a second ID field")
	}
	data, err := os.ReadFile(file["file_path"].(string))
	check(t, err)
	if string(data) != "test PDF" {
		t.Fatal("attachment changed")
	}
	check(t, os.WriteFile(file["file_path"].(string), []byte("bad data"), 0600))
	call("download_media", object{"chat_jid": chat, "message_id": doc["message_id"]})
	data, err = os.ReadFile(file["file_path"].(string))
	check(t, err)
	if string(data) != "test PDF" {
		t.Fatal("accepted damaged cache entry")
	}
	call("react_to_message", object{"chat_jid": chat, "message_id": doc["message_id"], "emoji": "👍"})
	call("send_poll", object{"chat_jid": chat, "name": "When?", "options": []string{"Now", "Later"}})
	call("create_event", object{"chat_jid": chat, "name": "Meeting", "start_time": "2099-06-03T12:00:00+02:00"})
	recent := call("list_messages", object{"limit": 3}).([]any)
	for _, item := range recent {
		if item.(object)["before"] != nil || item.(object)["after"] != nil {
			t.Fatal("recent messages included context without a filter")
		}
	}
	if recent[0].(object)["kind"] != "event" || !strings.Contains(recent[0].(object)["content"].(string), "2099-06-03T10:00:00Z") ||
		recent[1].(object)["poll_options"].([]any)[1] != "Later" || recent[2].(object)["quoted_id"] != doc["message_id"] {
		t.Fatal(recent)
	}
	forwarded := call("forward_message", object{"chat_jid": chat, "message_id": doc["message_id"], "recipient": phone}).(object)
	if call("get_chat", object{"chat_jid": phone}).(object)["last_message_id"] != forwarded["message_id"] || call("get_last_interaction", object{"jid": phone}).(object)["content"] != "Attached" {
		t.Fatal("forward missing")
	}
	t.Setenv("WHATSAPP_READ_ONLY", "true")
	t.Setenv("WHATSAPP_ALLOWED_CHATS", lid)
	session = connect("serve")
	defer session.Close()
	tools, err = session.ListTools(ctx, nil)
	check(t, err)
	for _, tool := range tools.Tools {
		if !tool.Annotations.ReadOnlyHint {
			t.Fatalf("read-only mode includes %s", tool.Name)
		}
		if _, err := session.GetPrompt(ctx, &mcp.GetPromptParams{Name: "draft_safe_reply", Arguments: map[string]string{"chat_jid": chat, "message_id": "b"}}); err == nil {
			t.Fatal("prompt ignored allowlist")
		}
		if groups := call("get_shared_groups", object{"jid": phone}).([]any); len(groups) != 0 {
			t.Fatal("shared groups leaked a disallowed chat")
		}
	}
	if status := call("status", object{}).(object); status["mcp_read_only"] != true || status["bridge_read_only"] != false || status["read_only"] != true || status["can_send"] != false {
		t.Fatal(status)
	}
	items := call("list_messages", object{}).([]any)
	if len(items) != 2 || items[0].(object)["chat_jid"] != phone || items[1].(object)["chat_jid"] != phone || items[0].(object)["before"] != nil {
		t.Fatal(items)
	}
	reject("download_media", object{"chat_jid": chat, "message_id": doc["message_id"]}, "not allowed")
	export, err := exec.CommandContext(ctx, binary, "export", phone).Output()
	check(t, err)
	if bytes.Count(export, []byte("\n")) != 2 || bytes.Contains(export, []byte("media_key")) || !bytes.Contains(export, []byte("Attached")) {
		t.Fatal("invalid export")
	}
	var before, after string
	const query = "SELECT last_message_time FROM chats WHERE jid=?"
	check(t, b.db.QueryRow(query, chat).Scan(&before))
	check(t, b.history(t.Context(), h))
	check(t, b.db.QueryRow(query, chat).Scan(&after))
	if after != before || before <= time.Unix(1700000000, 0).UTC().Format(store.TimeLayout) {
		t.Errorf("unexpected chat time before/after replay: %s / %s", before, after)
	}
}
