package store

import (
	"database/sql"
	"path/filepath"
	"strings"
	"testing"
)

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
