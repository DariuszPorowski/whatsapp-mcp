package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"go.mau.fi/whatsmeow/types"
)

const (
	TimeLayout    = "2006-01-02T15:04:05.000Z"
	schemaVersion = 3
)

func dataSource(path, options string) string {
	p := filepath.ToSlash(path)
	if filepath.VolumeName(path) != "" {
		p = "/" + p
	}
	u := url.URL{Scheme: "file", Path: p, RawQuery: "_pragma=busy_timeout(10000)&" + options}
	return u.String()
}

func OpenDB(path string) (*sql.DB, error) {
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	if err = file.Close(); err != nil {
		return nil, err
	}
	if err = os.Chmod(path, 0600); err != nil {
		return nil, err
	}
	db, err := sql.Open("sqlite", dataSource(path, "_pragma=foreign_keys(1)&_pragma=journal_mode(WAL)"))
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if err = db.Ping(); err != nil {
		db.Close()
		return nil, err
	}
	return db, nil
}

func Transaction(ctx context.Context, db *sql.DB, fn func(*sql.Tx) error) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = fn(tx); err != nil {
		return err
	}
	return tx.Commit()
}

// Initialize runs inside a transaction so readers never see a partial upgrade.
func Initialize(tx *sql.Tx) error {
	var version int
	if err := tx.QueryRow("PRAGMA user_version").Scan(&version); err != nil {
		return err
	}
	if version == schemaVersion {
		return nil
	}
	if version == 2 {
		return addReviewSequence(tx)
	}
	if version == 1 {
		return upgradeIndex(tx)
	}
	if version != 0 {
		return fmt.Errorf("unsupported messages.db schema %d (expected %d)", version, schemaVersion)
	}
	var populated bool
	if err := tx.QueryRow("SELECT EXISTS(SELECT 1 FROM sqlite_schema)").Scan(&populated); err != nil {
		return err
	}
	if populated {
		return errors.New("unversioned messages.db is not supported; set WHATSAPP_STORE_DIR to a new directory")
	}
	if err := createBaseIndex(tx); err != nil {
		return err
	}
	return upgradeIndex(tx)
}

func createBaseIndex(tx *sql.Tx) error {
	_, err := tx.Exec(`
		CREATE TABLE chats(jid TEXT PRIMARY KEY, name TEXT, last_message_time TEXT);
		CREATE TABLE messages(
			id TEXT, chat_jid TEXT REFERENCES chats(jid), sender TEXT, content TEXT,
			timestamp TEXT, is_from_me BOOLEAN, media_type TEXT, filename TEXT, url TEXT,
			media_key BLOB, file_sha256 BLOB, file_enc_sha256 BLOB, file_length INTEGER,
			direct_path TEXT, mime_type TEXT, quoted_id TEXT, quoted_sender TEXT,
			kind TEXT NOT NULL DEFAULT 'text', is_read BOOLEAN NOT NULL DEFAULT 1,
			edited BOOLEAN NOT NULL DEFAULT 0, poll_options TEXT, max_selections INTEGER,
			duration INTEGER, voice BOOLEAN, source_chat TEXT, source_sender TEXT,
			PRIMARY KEY(id,chat_jid));
		CREATE TABLE contacts(jid TEXT PRIMARY KEY, name TEXT NOT NULL, priority INTEGER NOT NULL);
		CREATE TABLE aliases(lid TEXT PRIMARY KEY, pn TEXT NOT NULL);
		CREATE INDEX messages_chat_time ON messages(chat_jid,timestamp DESC,id DESC);
		CREATE INDEX messages_time ON messages(timestamp DESC,id DESC,chat_jid);
		CREATE INDEX messages_sender ON messages(sender,timestamp DESC,chat_jid);
		CREATE INDEX messages_unread ON messages(chat_jid,timestamp) WHERE is_from_me=0 AND is_read=0;
		CREATE INDEX chats_time ON chats(last_message_time DESC,jid);
		CREATE VIRTUAL TABLE messages_fts USING fts5(content,content='messages',content_rowid='rowid',tokenize='trigram');
		CREATE TRIGGER messages_insert AFTER INSERT ON messages BEGIN
			INSERT INTO messages_fts(rowid,content) VALUES(new.rowid,new.content);
		END;
		CREATE TRIGGER messages_delete AFTER DELETE ON messages BEGIN
			INSERT INTO messages_fts(messages_fts,rowid,content) VALUES('delete',old.rowid,old.content);
		END;
		CREATE TRIGGER messages_update AFTER UPDATE OF content ON messages WHEN old.content IS NOT new.content BEGIN
			INSERT INTO messages_fts(messages_fts,rowid,content) VALUES('delete',old.rowid,old.content);
			INSERT INTO messages_fts(rowid,content) VALUES(new.rowid,new.content);
		END;`)
	return err
}

func upgradeIndex(tx *sql.Tx) error {
	_, err := tx.Exec(`
		ALTER TABLE chats ADD COLUMN archived INTEGER;
		ALTER TABLE chats ADD COLUMN archive_ms INTEGER;
		ALTER TABLE chats ADD COLUMN mute_until_ms INTEGER;
		ALTER TABLE chats ADD COLUMN mute_ms INTEGER;
		ALTER TABLE messages ADD COLUMN edit_ms INTEGER;
		ALTER TABLE messages ADD COLUMN mentioned_me INTEGER;
		ALTER TABLE messages ADD COLUMN vote_hashes TEXT;
		ALTER TABLE messages ADD COLUMN activity_ms INTEGER;
		ALTER TABLE messages ADD COLUMN refreshed_ms INTEGER;
		ALTER TABLE messages ADD COLUMN delivered_at TEXT;
		ALTER TABLE messages ADD COLUMN read_at TEXT;
		ALTER TABLE messages ADD COLUMN played_at TEXT;
		ALTER TABLE messages ADD COLUMN gif_playback INTEGER;
		CREATE INDEX messages_updates ON messages(chat_jid,quoted_id,kind,sender) WHERE quoted_id!='';
		CREATE INDEX messages_mentions ON messages(timestamp DESC,id DESC,chat_jid) WHERE mentioned_me=1;
		CREATE TABLE sync_state(id INTEGER PRIMARY KEY CHECK(id=1),last_history INTEGER NOT NULL);
		CREATE TABLE pending_edits(
			chat_jid TEXT NOT NULL, id TEXT NOT NULL, sender TEXT NOT NULL, is_from_me INTEGER NOT NULL,
			content TEXT NOT NULL, edit_ms INTEGER NOT NULL, mentioned_me INTEGER,
			PRIMARY KEY(chat_jid,id,sender,is_from_me));
		CREATE TABLE transcripts(
			chat_jid TEXT NOT NULL, message_id TEXT NOT NULL, file_hash BLOB NOT NULL,
			model TEXT NOT NULL, language TEXT NOT NULL, translate INTEGER NOT NULL,
			detected TEXT NOT NULL, content TEXT NOT NULL,
			PRIMARY KEY(chat_jid,message_id,file_hash,model,language,translate),
			FOREIGN KEY(message_id,chat_jid) REFERENCES messages(id,chat_jid) ON DELETE CASCADE ON UPDATE CASCADE);
		CREATE TRIGGER forget_transcript AFTER UPDATE OF kind,file_sha256 ON messages
		WHEN new.kind='deleted' OR new.file_sha256 IS NOT old.file_sha256 BEGIN
			DELETE FROM transcripts WHERE chat_jid=new.chat_jid AND message_id=new.id;
		END;
		PRAGMA user_version=2;`)
	if err != nil {
		return err
	}
	return addReviewSequence(tx)
}

// A timestamp cursor loses edits and late or same-second messages. Advance only
// on visible changes, not on history replays or read-receipt updates.
func addReviewSequence(tx *sql.Tx) error {
	_, err := tx.Exec(`ALTER TABLE messages ADD COLUMN review_seq INTEGER NOT NULL DEFAULT 0;
		CREATE TABLE review_clock(seq INTEGER NOT NULL);
		INSERT INTO review_clock VALUES(0);
		WITH ranked AS (SELECT rowid AS rid,row_number() OVER (ORDER BY timestamp,id,chat_jid) AS n FROM messages)
		UPDATE messages SET review_seq=ranked.n FROM ranked WHERE messages.rowid=ranked.rid;
		UPDATE review_clock SET seq=(SELECT coalesce(max(review_seq),0) FROM messages);
		CREATE INDEX chat_changes ON messages(chat_jid,review_seq);
		CREATE TRIGGER review_insert AFTER INSERT ON messages BEGIN
			UPDATE review_clock SET seq=seq+1;
			UPDATE messages SET review_seq=(SELECT seq FROM review_clock) WHERE rowid=new.rowid;
		END;
		CREATE TRIGGER review_change AFTER UPDATE OF content,kind,edited,file_sha256 ON messages
		WHEN new.content IS NOT old.content OR new.kind!=old.kind OR new.edited!=old.edited OR new.file_sha256 IS NOT old.file_sha256 BEGIN
			UPDATE review_clock SET seq=seq+1;
			UPDATE messages SET review_seq=(SELECT seq FROM review_clock) WHERE rowid=new.rowid;
		END;
		PRAGMA user_version=3;`)
	return err
}

// Both the live device and the read-only index must resolve the same aliases.
func ResolveAlias(ctx context.Context, db interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, jid string) (string, error) {
	if !strings.HasSuffix(jid, "@lid") {
		return jid, nil
	}
	var pn string
	err := db.QueryRowContext(ctx, "SELECT pn FROM aliases WHERE lid=?", jid).Scan(&pn)
	if errors.Is(err, sql.ErrNoRows) {
		return jid, nil
	}
	return pn, err
}

func UnresolvedLIDs(tx *sql.Tx) ([]types.JID, error) {
	rows, err := tx.Query(`SELECT jid FROM chats WHERE jid LIKE '%@lid'
		UNION SELECT sender FROM messages WHERE sender LIKE '%@lid'`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []types.JID
	for rows.Next() {
		var id types.JID
		if err = rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

func SaveContact(tx *sql.Tx, jid, name string, priority int) error {
	if strings.TrimSpace(name) == "" || jid == "" {
		return nil
	}
	_, err := tx.Exec(`INSERT INTO contacts(jid,name,priority) VALUES(?,?,?)
		ON CONFLICT(jid) DO UPDATE SET name=excluded.name,priority=excluded.priority
		WHERE excluded.priority>=contacts.priority AND (excluded.name!=contacts.name OR excluded.priority!=contacts.priority)`,
		jid, name, priority)
	return err
}

// Only merge identities linked by WhatsApp, never by a name or number substring.
func SaveAlias(tx *sql.Tx, lid, pn string) error {
	if !strings.HasSuffix(lid, "@lid") || !strings.HasSuffix(pn, "@s.whatsapp.net") {
		return errors.New("unexpected WhatsApp identity mapping")
	}
	res, err := tx.Exec(`INSERT INTO aliases(lid,pn) VALUES(?,?)
		ON CONFLICT(lid) DO UPDATE SET pn=excluded.pn WHERE pn!=excluded.pn`, lid, pn)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		return err
	}
	for _, q := range []string{
		`INSERT INTO contacts SELECT ?1,name,priority FROM contacts WHERE jid=?2
			ON CONFLICT(jid) DO UPDATE SET name=excluded.name,priority=excluded.priority WHERE excluded.priority>contacts.priority`,
		`DELETE FROM contacts WHERE jid=?2`,
		`INSERT INTO chats SELECT ?1,name,last_message_time,archived,archive_ms,mute_until_ms,mute_ms FROM chats WHERE jid=?2
			ON CONFLICT(jid) DO UPDATE SET
			last_message_time=coalesce(max(chats.last_message_time,excluded.last_message_time),chats.last_message_time,excluded.last_message_time),
			archived=CASE WHEN excluded.archive_ms>coalesce(chats.archive_ms,-1) THEN excluded.archived ELSE chats.archived END,
			archive_ms=max(coalesce(chats.archive_ms,-1),coalesce(excluded.archive_ms,-1)),
			mute_until_ms=CASE WHEN excluded.mute_ms>coalesce(chats.mute_ms,-1) THEN excluded.mute_until_ms ELSE chats.mute_until_ms END,
			mute_ms=max(coalesce(chats.mute_ms,-1),coalesce(excluded.mute_ms,-1))`,
		`UPDATE messages SET sender=?1 WHERE sender=?2`,
		`UPDATE OR REPLACE pending_edits SET sender=?1 WHERE sender=?2`,
		`UPDATE OR REPLACE pending_edits SET chat_jid=?1 WHERE chat_jid=?2`,
		`UPDATE OR IGNORE messages SET chat_jid=?1 WHERE chat_jid=?2`,
		`DELETE FROM messages WHERE chat_jid=?2`,
		`DELETE FROM chats WHERE jid=?2`,
	} {
		if _, err := tx.Exec(q, pn, lid); err != nil {
			return err
		}
	}
	return nil
}

func SaveChat(tx *sql.Tx, jid, name string, ts time.Time) error {
	var stamp any
	if !ts.IsZero() {
		stamp = ts.UTC().Format(TimeLayout)
	}
	_, err := tx.Exec(`INSERT INTO chats(jid,name,last_message_time) VALUES(?,nullif(?,''),?)
		ON CONFLICT(jid) DO UPDATE SET name=coalesce(excluded.name,chats.name),
			last_message_time=CASE WHEN chats.last_message_time IS NULL OR excluded.last_message_time>chats.last_message_time
				THEN excluded.last_message_time ELSE chats.last_message_time END
		WHERE chats.last_message_time IS NULL OR excluded.last_message_time>chats.last_message_time
			OR (excluded.name IS NOT NULL AND excluded.name IS NOT chats.name)`, jid, name, stamp)
	return err
}
