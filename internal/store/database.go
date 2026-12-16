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

const TimeLayout = "2006-01-02T15:04:05.000Z"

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

// The original db predates schema versions, and some installs predate media.
func Migrate(tx *sql.Tx) error {
	var version int
	if err := tx.QueryRow("PRAGMA user_version").Scan(&version); err != nil {
		return err
	}
	if version > 1 {
		return fmt.Errorf("unsupported messages.db schema %d", version)
	}
	if version == 1 {
		return nil
	}
	if _, err := tx.Exec(`
		CREATE TABLE IF NOT EXISTS chats(jid TEXT PRIMARY KEY, name TEXT, last_message_time TEXT);
		CREATE TABLE IF NOT EXISTS messages(
			id TEXT, chat_jid TEXT REFERENCES chats(jid), sender TEXT, content TEXT,
			timestamp TEXT, is_from_me BOOLEAN, PRIMARY KEY(id,chat_jid));
		CREATE TABLE IF NOT EXISTS contacts(jid TEXT PRIMARY KEY, name TEXT NOT NULL, priority INTEGER NOT NULL);
		CREATE TABLE IF NOT EXISTS aliases(lid TEXT PRIMARY KEY, pn TEXT NOT NULL);
	`); err != nil {
		return err
	}
	for _, col := range []string{
		"media_type TEXT", "filename TEXT", "url TEXT", "media_key BLOB", "file_sha256 BLOB",
		"file_enc_sha256 BLOB", "file_length INTEGER", "direct_path TEXT", "mime_type TEXT",
		"quoted_id TEXT", "quoted_sender TEXT", "kind TEXT NOT NULL DEFAULT 'text'",
		"is_read BOOLEAN NOT NULL DEFAULT 1", "edited BOOLEAN NOT NULL DEFAULT 0",
		"poll_options TEXT", "max_selections INTEGER", "duration INTEGER", "voice BOOLEAN",
		"source_chat TEXT", "source_sender TEXT",
	} {
		var present bool
		if err := tx.QueryRow("SELECT EXISTS(SELECT 1 FROM pragma_table_info('messages') WHERE name=?)", strings.Fields(col)[0]).Scan(&present); err != nil {
			return err
		}
		if !present {
			if _, err := tx.Exec("ALTER TABLE messages ADD COLUMN " + col); err != nil {
				return err
			}
		}
	}
	_, err := tx.Exec(`
		CREATE INDEX IF NOT EXISTS messages_chat_time ON messages(chat_jid,timestamp DESC,id DESC);
		CREATE INDEX IF NOT EXISTS messages_time ON messages(timestamp DESC,id DESC,chat_jid);
		CREATE INDEX IF NOT EXISTS messages_sender ON messages(sender,timestamp DESC,chat_jid);
		CREATE INDEX IF NOT EXISTS messages_unread ON messages(chat_jid,timestamp) WHERE is_from_me=0 AND is_read=0;
		CREATE INDEX IF NOT EXISTS chats_time ON chats(last_message_time DESC,jid);
		-- Go time.String writes " ... -0700 MST", which SQLite cannot parse.
		WITH legacy AS (SELECT rowid AS id,19+instr(substr(timestamp,20),' ') AS offset_start
			FROM messages WHERE timestamp GLOB '* [+-][0-9][0-9][0-9][0-9] *')
		UPDATE messages SET timestamp=substr(timestamp,1,offset_start-1)||
			substr(timestamp,offset_start+1,3)||':'||substr(timestamp,offset_start+4,2)
			FROM legacy WHERE messages.rowid=legacy.id;
		UPDATE messages SET timestamp=coalesce(strftime('%Y-%m-%dT%H:%M:%fZ',timestamp), timestamp),
			kind=coalesce(nullif(media_type,''),'text'),
			source_chat=chat_jid,source_sender=CASE WHEN instr(sender,'@')>0 THEN sender END,
			sender=CASE WHEN instr(sender,'@')>0 THEN sender
				WHEN is_from_me=0 AND chat_jid LIKE '%@lid' THEN chat_jid
				ELSE sender||'@s.whatsapp.net' END;
		UPDATE chats SET last_message_time=coalesce(
			(SELECT max(timestamp) FROM messages WHERE chat_jid=chats.jid),
			strftime('%Y-%m-%dT%H:%M:%fZ',last_message_time));
		CREATE VIRTUAL TABLE messages_fts USING fts5(content,content='messages',content_rowid='rowid',tokenize='trigram');
		INSERT INTO messages_fts(messages_fts) VALUES('rebuild');
		CREATE TRIGGER messages_insert AFTER INSERT ON messages BEGIN
			INSERT INTO messages_fts(rowid,content) VALUES(new.rowid,new.content);
		END;
		CREATE TRIGGER messages_delete AFTER DELETE ON messages BEGIN
			INSERT INTO messages_fts(messages_fts,rowid,content) VALUES('delete',old.rowid,old.content);
		END;
		CREATE TRIGGER messages_update AFTER UPDATE OF content ON messages WHEN old.content IS NOT new.content BEGIN
			INSERT INTO messages_fts(messages_fts,rowid,content) VALUES('delete',old.rowid,old.content);
			INSERT INTO messages_fts(rowid,content) VALUES(new.rowid,new.content);
		END;
		PRAGMA user_version=1;`)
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
		`INSERT INTO chats SELECT ?1,name,last_message_time FROM chats WHERE jid=?2
			ON CONFLICT(jid) DO UPDATE SET last_message_time=excluded.last_message_time
			WHERE chats.last_message_time IS NULL OR excluded.last_message_time>chats.last_message_time`,
		`UPDATE messages SET sender=?1 WHERE sender=?2`,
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
