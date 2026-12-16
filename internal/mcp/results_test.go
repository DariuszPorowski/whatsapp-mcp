package mcp

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/DariuszPorowski/whatsapp-mcp/internal/store"
)

func clientFixture(t *testing.T, a *app, opts *sdk.ClientOptions) (*sdk.ClientSession, *sql.DB) {
	t.Helper()
	ctx := t.Context()
	db, err := store.OpenDB(filepath.Join(a.cfg.StoreDir, "messages.db"))
	must(t, err)
	t.Cleanup(func() { db.Close() })
	must(t, store.Transaction(ctx, db, store.Initialize))
	_, err = db.Exec("INSERT INTO chats(jid) VALUES('12345@g.us')")
	must(t, err)
	st, ct := sdk.NewInMemoryTransports()
	server, err := a.server().Connect(ctx, st, nil)
	must(t, err)
	t.Cleanup(func() { server.Close() })
	session, err := sdk.NewClient(&sdk.Implementation{Name: "test", Version: "1"}, opts).Connect(ctx, ct, nil)
	must(t, err)
	t.Cleanup(func() { session.Close() })
	return session, db
}

func TestResultContinuation(t *testing.T) {
	a := testApp(t)
	session, db := clientFixture(t, a, nil)
	text := strings.Repeat("Hello \"世界\"\n", 3500)
	for i := range 4 {
		content := text
		if i != 3 {
			content = text[:10000]
		}
		_, err := db.Exec("INSERT INTO messages(id,chat_jid,timestamp,content) VALUES(?,'12345@g.us',?,?)", fmt.Sprint(i), fmt.Sprintf("2025-01-0%dT00:00:00.000Z", i+1), content)
		must(t, err)
	}
	call := func(name string, args row) *sdk.CallToolResult {
		t.Helper()
		r, err := session.CallTool(t.Context(), &sdk.CallToolParams{Name: name, Arguments: args})
		must(t, err)
		wire, err := json.Marshal(r)
		must(t, err)
		if r.IsError || len(wire) > 64<<10 {
			t.Fatalf("%s: %d bytes: %.200s", name, len(wire), wire)
		}
		return r
	}
	count := 0
	for count < 4 {
		r := call("list_messages", row{"offset": count, "chat_jid": "12345@g.us"})
		items := r.StructuredContent.([]any)
		if len(items) == 0 {
			t.Fatal("empty page")
		}
		for _, item := range items {
			if item.(row)["id"] != fmt.Sprint(3-count) {
				t.Fatal("skipped or duplicated result")
			}
			count++
		}
		if count < 4 && fmt.Sprint(r.Meta["next_offset"]) != fmt.Sprint(count) {
			t.Fatal("invalid continuation", r.Meta)
		}
	}
	var parts strings.Builder
	offset := 0
	for range 20 {
		r := call("get_message_context", row{"chat_jid": "12345@g.us", "message_id": "3", "content_offset": offset})
		msg := r.StructuredContent.(row)["message"].(row)
		parts.WriteString(msg["content"].(string))
		next, ok := msg["next_content_offset"]
		if !ok {
			break
		}
		n, err := strconv.Atoi(fmt.Sprint(next))
		must(t, err)
		if n <= offset {
			t.Fatal("continuation did not advance")
		}
		offset = n
	}
	if parts.String() != text {
		t.Fatal("continuation changed the content")
	}
}

func TestVoiceNoteBatchCache(t *testing.T) {
	a := testApp(t)
	model := filepath.Join(t.TempDir(), "model.bin")
	must(t, os.WriteFile(model, []byte("mock"), 0600))
	t.Setenv("WHATSAPP_WHISPER_MODEL", model)
	progress := make(chan float64, 2)
	session, db := clientFixture(t, a, &sdk.ClientOptions{ProgressNotificationHandler: func(_ context.Context, req *sdk.ProgressNotificationClientRequest) { progress <- req.Params.Progress }})
	hash := sha256.Sum256([]byte("example"))
	_, err := db.Exec(`INSERT INTO messages(id,chat_jid,media_type,voice,file_sha256) VALUES
		('audio','12345@g.us','audio',0,?1),('voice','12345@g.us','audio',1,?1)`, hash[:])
	must(t, err)
	info, err := os.Stat(model)
	must(t, err)
	key := store.TranscriptKey{Chat: "12345@g.us", ID: "voice", Hash: hash[:], Language: "auto", Model: fmt.Sprintf("%s:%d:%d", model, info.Size(), info.ModTime().UnixNano())}
	must(t, key.Save(t.Context(), a.cfg.StoreDir, "en", "saved note"))
	args := &sdk.CallToolParams{Name: "process_voice_notes", Arguments: row{"chat_jid": key.Chat, "transcribe": true}}
	args.SetProgressToken("batch")
	r, err := session.CallTool(t.Context(), args)
	must(t, err)
	if r.IsError {
		t.Fatal(r.Content)
	}
	items := r.StructuredContent.(row)["items"].([]any)
	if len(items) != 1 || items[0].(row)["cached"] != true || items[0].(row)["preview"] != "saved note" {
		t.Fatal(items)
	}
	select {
	case n := <-progress:
		if n != 1 {
			t.Fatal(n)
		}
	default:
		t.Fatal("no batch progress")
	}
	key.Translate = true
	found, err := a.index.Transcript(t.Context(), &key)
	must(t, err)
	if found != nil {
		t.Fatal("reused untranslated result")
	}
	_, err = db.Exec("DELETE FROM messages WHERE id='voice'")
	must(t, err)
	var left int
	must(t, db.QueryRow("SELECT count(*) FROM transcripts").Scan(&left))
	if left != 0 {
		t.Fatal("transcript retained after deletion")
	}
}
