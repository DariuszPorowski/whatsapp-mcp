package bridge

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waCommon"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/proto/waHistorySync"
	"go.mau.fi/whatsmeow/proto/waWeb"
	"go.mau.fi/whatsmeow/store/sqlstore"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/proto"
)

func check(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func fixture(t *testing.T) *bridge {
	t.Helper()
	t.Setenv("WHATSAPP_STORE_DIR", filepath.Join(t.TempDir(), "test store"))
	t.Setenv("WHATSAPP_OUTBOX", "")
	t.Setenv("WHATSAPP_ALLOWED_CHATS", "")
	t.Setenv("WHATSAPP_READ_ONLY", "false")
	t.Setenv("WHATSAPP_ADMIN", "false")
	b, err := newBridge()
	check(t, err)
	b.db, err = openDB(filepath.Join(b.dir, "messages.db"))
	check(t, err)
	t.Cleanup(func() { b.db.Close() })
	session, err := openDB(filepath.Join(b.dir, "whatsapp.db"))
	check(t, err)
	t.Cleanup(func() { session.Close() })
	container := sqlstore.NewWithDB(session, "sqlite3", nil)
	check(t, container.Upgrade(t.Context()))
	device, err := container.GetFirstDevice(t.Context())
	check(t, err)
	me := types.NewJID("15550100000", types.DefaultUserServer)
	device.ID = &me
	device.LIDs = container.LIDMap
	b.client = whatsmeow.NewClient(device, nil)
	b.network = &testTransport{}
	return b
}

func TestUpgradeExistingStore(t *testing.T) {
	b := fixture(t)
	_, err := b.db.Exec(`
	CREATE TABLE chats(jid TEXT PRIMARY KEY,name TEXT,last_message_time TIMESTAMP);
	CREATE TABLE messages(id TEXT,chat_jid TEXT REFERENCES chats(jid),sender TEXT,content TEXT,timestamp TIMESTAMP,is_from_me BOOLEAN,PRIMARY KEY(id,chat_jid));
	INSERT INTO chats VALUES('123456@lid','123456',NULL),('15550100001@s.whatsapp.net','Alice',NULL);
	INSERT INTO messages VALUES('a','123456@lid','123456','Old caption','2025-02-01 10:00:00+03:00',0),
		('b','15550100001@s.whatsapp.net','15550100001','A reply','2025-02-01 11:00:00 -0500 EST',0);`)
	check(t, err)
	for range 2 {
		check(t, transaction(t.Context(), b.db, migrate))
	}
	check(t, transaction(t.Context(), b.db, func(tx *sql.Tx) error {
		return saveAlias(tx, "123456@lid", "15550100001@s.whatsapp.net")
	}))
	chat, _ := parseJID("15550100001")
	a, err := loadRecord(t.Context(), b.db, chat, "a")
	check(t, err)
	if a.info.Sender != chat || a.info.Timestamp.Hour() != 7 {
		t.Fatal(a.info)
	}
	r, err := loadRecord(t.Context(), b.db, chat, "b")
	check(t, err)
	if r.info.Timestamp.Hour() != 16 {
		t.Fatal(r.info.Timestamp)
	}
	var n int
	check(t, b.db.QueryRow(`SELECT count(*) FROM messages_fts WHERE messages_fts MATCH 'capt'`).Scan(&n))
	if n != 1 {
		t.Fatal("old messages not indexed")
	}
}

func TestBridgePolicy(t *testing.T) {
	b := fixture(t)
	b.readOnly = true
	h := b.handler()
	for _, tc := range []struct {
		op, token, body string
		status          int
	}{
		{"send", "", "{}", 401}, {"send", b.token, "{}", 403}, {"download", b.token, "{}{}", 400},
		{"history", b.token, strings.Repeat(" ", 256<<10) + "{}", 400},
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
	if _, err := readUpload(b.outbox, filepath.Join(b.dir, "messages.db")); err == nil {
		t.Fatal("accepted a non-outbox file")
	}
	jid, _ := parseJID("+1 (555) 010-0001")
	b.allowed = map[types.JID]bool{jid: true}
	if _, err := b.target(t.Context(), "15550100002"); err == nil {
		t.Fatal("accepted an unlisted recipient")
	}
}

func TestMedia(t *testing.T) {
	r := record{media: media{filename: `../other\report.pdf`, url: "https://mmg.whatsapp.net/v/a%20b?sig=abc%2F&n=2"}}
	if r.GetDirectPath() != "/v/a%20b?sig=abc%2F&n=2" {
		t.Fatal(r.GetDirectPath())
	}
	r.directPath = "/v/a%20b"
	r.url += "&mms3=true"
	if r.GetDirectPath() != "/v/a%20b?sig=abc%2F&n=2" {
		t.Fatal(r.GetDirectPath())
	}
	first := r.cacheName()
	r.info.ID = "another"
	if first == r.cacheName() || filepath.Base(first) != first || !strings.HasSuffix(first, ".pdf") {
		t.Fatal(first)
	}
	if _, err := opusDuration(append([]byte("OggS"), bytes.Repeat([]byte{255}, 30)...)); err == nil {
		t.Fatal("accepted truncated audio")
	}
	page := make([]byte, 47)
	copy(page, "OggS")
	page[26], page[27] = 1, 19
	copy(page[28:], "OpusHead")
	binary.LittleEndian.PutUint16(page[38:], 312)
	binary.LittleEndian.PutUint32(page[40:], 24000)
	binary.LittleEndian.PutUint64(page[6:], 48000*310+312)
	duration, err := opusDuration(page)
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
	if got.content != "hello" || got.quotedID != "original" || got.GetDirectPath() != "/signed?key=value" {
		t.Fatal(got)
	}
	e.IsViewOnce = true
	if hidden := extract(e); hidden.typ != "" || hidden.content == "hello" {
		t.Fatal("saved view-once attachment")
	}
}

func TestEventsAndCleanup(t *testing.T) {
	b := fixture(t)
	check(t, transaction(t.Context(), b.db, migrate))
	s := httptest.NewServer(b.handler())
	defer s.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "GET", s.URL+"/api/events", nil)
	check(t, err)
	req.Header.Set("Authorization", "Bearer "+b.token)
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
	var evt result
	check(t, json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &evt))
	if evt["message_id"] != "0" || strings.Contains(line, "private") {
		t.Fatal(line)
	}
	if _, err = b.deleteChat(ctx, jid, "0"); err == nil {
		t.Fatal("deleted with stale last ID")
	}
	check(t, b.clearChat(ctx, jid, time.Unix(100, 0).UTC().Format(timeLayout)))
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
	if _, err := exec.LookPath("uv"); err != nil {
		t.Skip("uv required for stdio integration")
	}
	b := fixture(t)
	check(t, transaction(t.Context(), b.db, migrate))
	chat := "12345@g.us"
	phone := "15550100001@s.whatsapp.net"
	lid := "987654321@lid"
	check(t, transaction(t.Context(), b.db, func(tx *sql.Tx) error {
		if err := saveContact(tx, phone, "Zoë", 5); err != nil {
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
	rec, err := loadRecord(t.Context(), b.db, group, "b")
	check(t, err)
	if rec.info.Sender.String() != phone || rec.original().Sender.String() != lid {
		t.Fatal("lost group author identity")
	}
	server := httptest.NewServer(b.handler())
	defer server.Close()
	u, err := url.Parse(server.URL)
	check(t, err)
	t.Setenv("WHATSAPP_BRIDGE_PORT", u.Port())
	t.Setenv("WHATSAPP_OUTBOX", b.outbox)
	t.Setenv("WHATSAPP_MCP_TRANSPORT", "stdio")
	t.Setenv("WHATSAPP_TEST_FIXTURE", "1")
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "uv", "run", "--locked", "python", "test_bridge.py")
	cmd.Dir = filepath.Join("..", "..", "..", "mcp-server")
	if data, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, data)
	}
	var before, after string
	const query = "SELECT last_message_time FROM chats WHERE jid=?"
	check(t, b.db.QueryRow(query, chat).Scan(&before))
	check(t, b.history(t.Context(), h))
	check(t, b.db.QueryRow(query, chat).Scan(&after))
	if after != before || before <= time.Unix(1700000000, 0).UTC().Format(timeLayout) {
		t.Errorf("unexpected chat time before/after replay: %s / %s", before, after)
	}
}
