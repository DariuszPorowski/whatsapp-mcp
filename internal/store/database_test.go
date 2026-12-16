package store

import (
	"database/sql"
	"path/filepath"
	"strings"
	"testing"

	"github.com/DariuszPorowski/whatsapp-mcp/internal/config"
)

func TestVersionedIndexUpgrade(t *testing.T) {
	dir := t.TempDir()
	db, err := OpenDB(filepath.Join(dir, "messages.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := t.Context()
	if err = Transaction(ctx, db, createBaseIndex); err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`PRAGMA user_version=1;
		INSERT INTO chats(jid,name) VALUES('12345@g.us','Łódź'),('54321@g.us','Lodz');
		INSERT INTO messages(id,chat_jid,sender,content,timestamp)
			VALUES ('keep','12345@g.us','12345@s.whatsapp.net','coffee OR tea','2025-01-02T00:00:00.000Z')`)
	if err != nil {
		t.Fatal(err)
	}
	if err = Transaction(ctx, db, Initialize); err != nil {
		t.Fatal(err)
	}
	reader, err := OpenReader(config.Config{StoreDir: dir})
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	hits, err := reader.Messages(ctx, MessageList{SearchMode: "all_terms", Query: "tea OR coffee"})
	if err != nil || len(hits) != 1 || hits[0]["id"] != "keep" {
		t.Fatal(hits, err)
	}
	chats, err := reader.Chats(ctx, ChatFilter{ChatList: ChatList{Query: "lodz"}})
	if err != nil || len(chats) != 2 || chats[0]["name"] != "Lodz" || chats[1]["name"] != "Łódź" {
		t.Fatal(chats, err)
	}
	if _, err = db.Exec(`UPDATE messages SET content='replaced' WHERE id='keep'`); err != nil {
		t.Fatal(err)
	}
	if rows, err := reader.Messages(ctx, MessageList{Query: "coffee"}); err != nil || len(rows) != 0 {
		t.Fatal("stale index", rows, err)
	}
}

func TestInitializeRefusesUnversionedData(t *testing.T) {
	db, err := OpenDB(filepath.Join(t.TempDir(), "messages.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TABLE messages(content TEXT); INSERT INTO messages VALUES('saved')`); err != nil {
		t.Fatal(err)
	}
	if err := Transaction(t.Context(), db, Initialize); err == nil || !strings.Contains(err.Error(), "unversioned") {
		t.Fatalf("expected an unversioned database error, got %v", err)
	}
	var content string
	var version, tables int
	if err := db.QueryRow(`SELECT content, user_version, (SELECT count(*) FROM sqlite_schema)
		FROM messages, pragma_user_version`).Scan(&content, &version, &tables); err != nil {
		t.Fatal(err)
	}
	if content != "saved" || version != 0 || tables != 1 {
		t.Fatal("unversioned database was modified")
	}
}

func TestReopenIndexAfterIdentityResolution(t *testing.T) {
	db, err := OpenDB(filepath.Join(t.TempDir(), "messages.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := t.Context()
	if err := Transaction(ctx, db, Initialize); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO chats(jid) VALUES('123456@lid'), ('15550100001@s.whatsapp.net');
		INSERT INTO messages(id,chat_jid,sender,content) VALUES ('a','123456@lid','123456@lid','saved caption')`); err != nil {
		t.Fatal(err)
	}
	if err := Transaction(ctx, db, func(tx *sql.Tx) error {
		return SaveAlias(tx, "123456@lid", "15550100001@s.whatsapp.net")
	}); err != nil {
		t.Fatal(err)
	}
	if err := Transaction(ctx, db, Initialize); err != nil {
		t.Fatal(err)
	}
	var chat, sender string
	if err := db.QueryRow(`SELECT chat_jid,sender FROM messages WHERE rowid IN
		(SELECT rowid FROM messages_fts WHERE messages_fts MATCH 'capt')`).Scan(&chat, &sender); err != nil {
		t.Fatal(err)
	}
	if chat != "15550100001@s.whatsapp.net" || sender != chat {
		t.Fatalf("unexpected chat %q and sender %q", chat, sender)
	}
}
