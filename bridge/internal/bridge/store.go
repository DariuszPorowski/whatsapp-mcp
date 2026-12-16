package bridge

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
	_ "modernc.org/sqlite"
)

const timeLayout = "2006-01-02T15:04:05.000Z"

func openDB(path string) (*sql.DB, error) {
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
	p := filepath.ToSlash(path)
	if filepath.VolumeName(path) != "" {
		p = "/" + p
	}
	u := url.URL{Scheme: "file", Path: p, RawQuery: "_pragma=busy_timeout(10000)&_pragma=foreign_keys(1)&_pragma=journal_mode(WAL)"}
	db, err := sql.Open("sqlite", u.String())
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

func transaction(ctx context.Context, db *sql.DB, fn func(*sql.Tx) error) error {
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
func migrate(tx *sql.Tx) error {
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

func saveContact(tx *sql.Tx, jid, name string, priority int) error {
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
func saveAlias(tx *sql.Tx, lid, pn string) error {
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

func saveChat(tx *sql.Tx, jid, name string, ts time.Time) error {
	var stamp any
	if !ts.IsZero() {
		stamp = ts.UTC().Format(timeLayout)
	}
	_, err := tx.Exec(`INSERT INTO chats(jid,name,last_message_time) VALUES(?,nullif(?,''),?)
		ON CONFLICT(jid) DO UPDATE SET name=coalesce(excluded.name,chats.name),
			last_message_time=CASE WHEN chats.last_message_time IS NULL OR excluded.last_message_time>chats.last_message_time
				THEN excluded.last_message_time ELSE chats.last_message_time END
		WHERE chats.last_message_time IS NULL OR excluded.last_message_time>chats.last_message_time
			OR (excluded.name IS NOT NULL AND excluded.name IS NOT chats.name)`, jid, name, stamp)
	return err
}

type record struct {
	info                                  types.MessageInfo
	sourceChat, sourceSender              string
	content, kind, quotedID, quotedSender string
	pollOptions                           string
	maxSelections                         int
	media
	read, edited bool
}

func (r *record) save(tx *sql.Tx, chatName string) error {
	i := r.info
	if i.ID == "" || i.Timestamp.Unix() <= 0 || i.Chat.IsEmpty() {
		return errors.New("missing message identity or timestamp")
	}
	if err := saveChat(tx, i.Chat.String(), chatName, i.Timestamp); err != nil {
		return err
	}
	_, err := tx.Exec(`INSERT INTO messages(id,chat_jid,sender,content,timestamp,is_from_me,media_type,
		filename,url,media_key,file_sha256,file_enc_sha256,file_length,direct_path,mime_type,quoted_id,
		quoted_sender,kind,is_read,edited,poll_options,max_selections,duration,voice,source_chat,source_sender)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
		ON CONFLICT(id,chat_jid) DO UPDATE SET
			content=excluded.content, kind=excluded.kind, sender=excluded.sender,
			media_type=excluded.media_type, filename=excluded.filename, url=excluded.url,
			media_key=excluded.media_key,file_sha256=excluded.file_sha256,file_enc_sha256=excluded.file_enc_sha256,
			file_length=excluded.file_length,direct_path=coalesce(nullif(excluded.direct_path,''),messages.direct_path),
			mime_type=excluded.mime_type, quoted_id=excluded.quoted_id, quoted_sender=excluded.quoted_sender,
			edited=excluded.edited, duration=excluded.duration,voice=excluded.voice,
			poll_options=excluded.poll_options,max_selections=excluded.max_selections,
			source_chat=excluded.source_chat,source_sender=excluded.source_sender
		WHERE messages.kind!='deleted' AND (excluded.kind='deleted' OR excluded.edited OR NOT messages.edited)`,
		i.ID, i.Chat.String(), i.Sender.String(), r.content, i.Timestamp.UTC().Format(timeLayout), i.IsFromMe,
		r.media.typ, r.filename, r.url, r.key, r.hash, r.encHash, r.length, r.directPath, r.mime,
		r.quotedID, r.quotedSender, r.kind, i.IsFromMe || r.read || r.kind == "deleted", r.edited,
		r.pollOptions, r.maxSelections, r.duration, r.voice, r.sourceChat, r.sourceSender)
	return err
}

func loadRecord(ctx context.Context, db *sql.DB, chat types.JID, id string) (*record, error) {
	var r record
	var sender, stamp string
	err := db.QueryRowContext(ctx, `SELECT sender,cast(timestamp AS TEXT),is_from_me,coalesce(content,''),kind,
		coalesce(media_type,''),coalesce(filename,''),coalesce(url,''),media_key,file_sha256,file_enc_sha256,
		coalesce(file_length,0),coalesce(direct_path,''),coalesce(mime_type,''),coalesce(duration,0),coalesce(voice,0),
		coalesce(poll_options,''),coalesce(max_selections,0),coalesce(source_chat,''),coalesce(source_sender,'')
		FROM messages WHERE chat_jid=? AND id=?`, chat.String(), id).Scan(&sender, &stamp, &r.info.IsFromMe,
		&r.content, &r.kind, &r.typ, &r.filename, &r.url, &r.key, &r.hash, &r.encHash, &r.length,
		&r.directPath, &r.mime, &r.duration, &r.voice, &r.pollOptions, &r.maxSelections, &r.sourceChat, &r.sourceSender)
	if err != nil {
		return nil, fmt.Errorf("message lookup: %w", err)
	}
	r.info.Chat, r.info.ID, r.info.IsGroup = chat, id, chat.Server == types.GroupServer
	if r.info.Sender, err = types.ParseJID(sender); err != nil {
		return nil, err
	}
	if r.info.Timestamp, err = time.Parse(time.RFC3339Nano, stamp); err != nil {
		return nil, err
	}
	return &r, nil
}

// Poll votes and receipts need the original wire identities, not display aliases.
func (r *record) original() types.MessageInfo {
	i := r.info
	if j, err := types.ParseJID(r.sourceChat); err == nil && j.User != "" {
		i.Chat = j
	}
	if j, err := types.ParseJID(r.sourceSender); err == nil && j.User != "" {
		i.Sender = j
	}
	return i
}
