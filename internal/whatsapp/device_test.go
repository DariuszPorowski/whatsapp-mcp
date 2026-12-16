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
	"go.mau.fi/whatsmeow/proto/waCommon"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/proto/waHistorySync"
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
	t.Setenv("WHATSAPP_BRIDGE_PORT", "8080")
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

func TestUpgradeExistingStore(t *testing.T) {
	db, err := store.OpenDB(filepath.Join(t.TempDir(), "messages.db"))
	check(t, err)
	defer db.Close()
	_, err = db.Exec(`
	CREATE TABLE chats(jid TEXT PRIMARY KEY,name TEXT,last_message_time TIMESTAMP);
	CREATE TABLE messages(id TEXT,chat_jid TEXT REFERENCES chats(jid),sender TEXT,content TEXT,timestamp TIMESTAMP,is_from_me BOOLEAN,PRIMARY KEY(id,chat_jid));
	INSERT INTO chats VALUES('123456@lid','123456',NULL),('15550100001@s.whatsapp.net','Alice',NULL);
	INSERT INTO messages VALUES('a','123456@lid','123456','Old caption','2025-02-01 10:00:00+03:00',0),
		('b','15550100001@s.whatsapp.net','15550100001','A reply','2025-02-01 11:00:00 -0500 EST',0);`)
	check(t, err)
	for range 2 {
		check(t, store.Transaction(t.Context(), db, store.Migrate))
	}
	check(t, store.Transaction(t.Context(), db, func(tx *sql.Tx) error {
		return store.SaveAlias(tx, "123456@lid", "15550100001@s.whatsapp.net")
	}))
	chat, _ := parseJID("15550100001")
	a, err := store.LoadRecord(t.Context(), db, chat, "a")
	check(t, err)
	if a.Info.Sender != chat || a.Info.Timestamp.Hour() != 7 {
		t.Fatal(a.Info)
	}
	r, err := store.LoadRecord(t.Context(), db, chat, "b")
	check(t, err)
	if r.Info.Timestamp.Hour() != 16 {
		t.Fatal(r.Info.Timestamp)
	}
	var n int
	check(t, db.QueryRow(`SELECT count(*) FROM messages_fts WHERE messages_fts MATCH 'capt'`).Scan(&n))
	if n != 1 {
		t.Fatal("old messages not indexed")
	}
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
		req.Host = "127.0.0.1:8080"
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
	r := store.Record{Attachment: media.Attachment{Filename: `../other\report.pdf`, URL: "https://mmg.whatsapp.net/v/a%20b?sig=abc%2F&n=2"}}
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
			DirectPath: proto.String("/signed?key=value"), Caption: proto.String("hello"), ContextInfo: &waE2E.ContextInfo{StanzaID: proto.String("original")},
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
		_, err = b.sent(jid, &waE2E.Message{Conversation: proto.String("private")}, whatsmeow.SendResponse{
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

type testTransport struct{ n atomic.Int32 }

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
			Message: &waE2E.Message{Conversation: proto.String("case " + id)},
		}})
	}
	h := &events.HistorySync{Data: &waHistorySync.HistorySync{PhoneNumberToLidMappings: []*waHistorySync.PhoneNumberToLIDMapping{
		{LidJID: &lid, PnJID: proto.String("15550100001@c.us")},
	}, Conversations: []*waHistorySync.Conversation{
		{ID: &chat, Name: proto.String("Test group"), Messages: messages, UnreadCount: proto.Uint32(1)},
		{ID: &phone, Messages: messages[:1]},
	}}}
	check(t, b.event(t.Context(), h))
	group, _ := parseJID(chat)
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
	if len(tools.Tools) != 30 {
		t.Fatalf("expected 30 default tools, got %d", len(tools.Tools))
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
	if call("status", object{}).(object)["connected"] != true {
		t.Fatal("status unavailable")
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
	reject("delete_message", object{"chat_jid": chat, "message_id": "a"}, "own")
	path := filepath.Join(b.outbox, "summary.pdf")
	check(t, os.WriteFile(path, []byte("test PDF"), 0600))
	doc := call("send_file", object{"media_path": path, "recipient": chat, "caption": "Attached"}).(object)
	media := call("list_messages", object{"query": "attached", "media_type": "document"}).([]any)[0].(object)
	if media["filename"] != "summary.pdf" || media["mime_type"] != "application/pdf" {
		t.Fatal(media)
	}
	file := call("download_media", object{"chat_jid": chat, "message_id": doc["id"]}).(object)
	data, err := os.ReadFile(file["file_path"].(string))
	check(t, err)
	if string(data) != "test PDF" {
		t.Fatal("attachment changed")
	}
	call("react_to_message", object{"chat_jid": chat, "message_id": doc["id"], "emoji": "👍"})
	call("send_poll", object{"chat_jid": chat, "name": "When?", "options": []string{"Now", "Later"}})
	call("create_event", object{"chat_jid": chat, "name": "Meeting", "start_time": "2099-06-03T12:00:00+02:00"})
	recent := call("list_messages", object{"limit": 3, "include_context": false}).([]any)
	if recent[0].(object)["kind"] != "event" || !strings.Contains(recent[0].(object)["content"].(string), "2099-06-03T10:00:00Z") ||
		recent[1].(object)["poll_options"].([]any)[1] != "Later" || recent[2].(object)["quoted_id"] != doc["id"] {
		t.Fatal(recent)
	}
	forwarded := call("forward_message", object{"chat_jid": chat, "message_id": doc["id"], "recipient": phone}).(object)
	if call("get_chat", object{"chat_jid": phone}).(object)["last_message_id"] != forwarded["id"] || call("get_last_interaction", object{"jid": phone}).(object)["content"] != "Attached" {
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
	}
	items := call("list_messages", object{"include_context": false}).([]any)
	if len(items) != 2 || items[0].(object)["chat_jid"] != phone || items[1].(object)["chat_jid"] != phone {
		t.Fatal(items)
	}
	reject("download_media", object{"chat_jid": chat, "message_id": doc["id"]}, "not allowed")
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
