package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"time"

	"go.mau.fi/whatsmeow/types"

	"github.com/DariuszPorowski/whatsapp-mcp/internal/media"
)

type Record struct {
	Info                                  types.MessageInfo
	SourceChat, SourceSender              string
	Content, Kind, QuotedID, QuotedSender string
	PollOptions                           string
	MaxSelections                         int
	media.Attachment
	Read, Edited       bool
	EditMS, ActivityMS int64
	Mentions           []string
	MentionedMe        *bool
	VoteHashes         *string
	RemovedCache       string
}

func (r *Record) applyEdit(tx *sql.Tx) error {
	i := r.Info
	if i.Sender.IsEmpty() {
		return errors.New("edit without author")
	}
	if r.EditMS <= 0 {
		r.EditMS = i.Timestamp.UnixMilli()
	}
	args := []any{i.Chat.String(), i.ID, i.Sender.String(), i.IsFromMe, r.Content, r.EditMS, r.MentionedMe}
	_, err := tx.Exec(`UPDATE messages SET content=?5,edited=1,edit_ms=?6,mentioned_me=coalesce(?7,mentioned_me)
		WHERE chat_jid=?1 AND id=?2 AND sender=?3 AND is_from_me=?4 AND kind NOT IN ('deleted','view_once')
		AND (edit_ms IS NULL OR edit_ms<?6)`, args...)
	if err != nil {
		return err
	}
	// History may be newest-first. Keep an edit only while its original is missing.
	_, err = tx.Exec(`INSERT INTO pending_edits SELECT ?1,?2,?3,?4,?5,?6,?7
		WHERE NOT EXISTS(SELECT 1 FROM messages WHERE chat_jid=?1 AND id=?2)
		ON CONFLICT DO UPDATE SET content=excluded.content,edit_ms=excluded.edit_ms,mentioned_me=excluded.mentioned_me
		WHERE excluded.edit_ms>pending_edits.edit_ms`, args...)
	return err
}

func (r *Record) Save(tx *sql.Tx, chatName string) error {
	i := r.Info
	if i.ID == "" || i.Timestamp.Unix() <= 0 || i.Chat.IsEmpty() {
		return errors.New("missing message identity or timestamp")
	}
	if r.Edited && r.Kind != "deleted" {
		return r.applyEdit(tx)
	}
	if r.Kind == "deleted" {
		old := Record{Info: i}
		err := tx.QueryRow(`SELECT coalesce(filename,''),file_sha256 FROM messages WHERE chat_jid=? AND id=? AND media_type!=''`,
			i.Chat.String(), i.ID).Scan(&old.Filename, &old.Hash)
		if err == nil {
			r.RemovedCache = old.CacheName()
		} else if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if _, err = tx.Exec("DELETE FROM pending_edits WHERE chat_jid=? AND id=?", i.Chat.String(), i.ID); err != nil {
			return err
		}
		result, err := tx.Exec(`UPDATE messages SET kind='deleted',content='[Deleted]',is_read=1,media_type=NULL,
				url=NULL,media_key=NULL,direct_path=NULL,filename=NULL,file_sha256=NULL,file_enc_sha256=NULL,
				file_length=NULL,mime_type=NULL,poll_options=NULL,max_selections=NULL,duration=NULL,voice=NULL,quoted_id=NULL,quoted_sender=NULL,
				vote_hashes=NULL,mentioned_me=NULL,gif_playback=NULL,refreshed_ms=NULL
				WHERE chat_jid=? AND id=?`, i.Chat.String(), i.ID)
		if err != nil {
			return err
		}
		if n, err := result.RowsAffected(); err != nil || n != 0 {
			return err
		}
	}
	if err := SaveChat(tx, i.Chat.String(), chatName, i.Timestamp); err != nil {
		return err
	}
	if r.Kind != "deleted" && r.Kind != "view_once" {
		var mentioned *bool
		err := tx.QueryRow(`DELETE FROM pending_edits WHERE chat_jid=? AND id=? AND sender=? AND is_from_me=?
			RETURNING content,edit_ms,mentioned_me`, i.Chat.String(), i.ID, i.Sender.String(), i.IsFromMe).Scan(&r.Content, &r.EditMS, &mentioned)
		if err == nil {
			r.Edited = true
			if mentioned != nil {
				r.MentionedMe = mentioned
			}
		} else if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
	}
	_, err := tx.Exec(`INSERT INTO messages(id,chat_jid,sender,content,timestamp,is_from_me,media_type,
		filename,url,media_key,file_sha256,file_enc_sha256,file_length,direct_path,mime_type,quoted_id,
		quoted_sender,kind,is_read,edited,poll_options,max_selections,duration,voice,source_chat,source_sender,
		mentioned_me,vote_hashes,activity_ms,gif_playback,edit_ms)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
		ON CONFLICT(id,chat_jid) DO UPDATE SET
			content=excluded.content, kind=excluded.kind, sender=excluded.sender,
			media_type=excluded.media_type, filename=excluded.filename, url=excluded.url,
			media_key=excluded.media_key,file_sha256=excluded.file_sha256,file_enc_sha256=excluded.file_enc_sha256,
			file_length=excluded.file_length,
			direct_path=CASE WHEN messages.refreshed_ms IS NOT NULL AND messages.file_sha256 IS excluded.file_sha256
				THEN messages.direct_path ELSE coalesce(nullif(excluded.direct_path,''),messages.direct_path) END,
			refreshed_ms=CASE WHEN messages.file_sha256 IS excluded.file_sha256 THEN messages.refreshed_ms END,
			mime_type=excluded.mime_type, quoted_id=excluded.quoted_id, quoted_sender=excluded.quoted_sender,
			edited=excluded.edited, duration=excluded.duration,voice=excluded.voice,
			poll_options=excluded.poll_options,max_selections=excluded.max_selections,
			source_chat=excluded.source_chat,source_sender=excluded.source_sender,
			mentioned_me=coalesce(excluded.mentioned_me,messages.mentioned_me),
			vote_hashes=coalesce(excluded.vote_hashes,messages.vote_hashes),
			activity_ms=max(coalesce(messages.activity_ms,0),excluded.activity_ms),gif_playback=excluded.gif_playback
		WHERE messages.kind!='deleted' AND NOT messages.edited`,
		i.ID, i.Chat.String(), i.Sender.String(), r.Content, i.Timestamp.UTC().Format(TimeLayout), i.IsFromMe,
		r.Attachment.Type, r.Filename, r.URL, r.Key, r.Hash, r.EncHash, r.Length, r.DirectPath, r.MIME,
		r.QuotedID, r.QuotedSender, r.Kind, i.IsFromMe || r.Read || r.Kind == "deleted", r.Edited,
		r.PollOptions, r.MaxSelections, r.Duration, r.Voice, r.SourceChat, r.SourceSender,
		r.MentionedMe, r.VoteHashes, r.ActivityMS, r.GIF, r.EditMS)
	return err
}

func HistoryAnchor(ctx context.Context, db *sql.DB, chat types.JID, id, before string) (*Record, error) {
	if id != "" && before != "" {
		return nil, errors.New("provide either before_message_id or before_date, not both")
	}
	if id != "" {
		return LoadRecord(ctx, db, chat, id)
	}
	if before != "" {
		ts, err := date(before)
		if err != nil {
			return nil, err
		}
		return queryRecord(ctx, db, chat, "AND timestamp>=? ORDER BY timestamp,id LIMIT 1", ts)
	}
	return queryRecord(ctx, db, chat, "ORDER BY timestamp,id LIMIT 1")
}

func Newest(ctx context.Context, db *sql.DB, chat types.JID) (*Record, error) {
	return queryRecord(ctx, db, chat, "ORDER BY timestamp DESC,id DESC LIMIT 1")
}

func LoadRecord(ctx context.Context, db *sql.DB, chat types.JID, id string) (*Record, error) {
	return queryRecord(ctx, db, chat, "AND id=?", id)
}

func queryRecord(ctx context.Context, db *sql.DB, chat types.JID, clause string, args ...any) (*Record, error) {
	var r Record
	var sender, timestamp string
	err := db.QueryRowContext(ctx, `SELECT id,sender,cast(timestamp AS TEXT),is_from_me,coalesce(content,''),kind,
		coalesce(media_type,''),coalesce(filename,''),coalesce(url,''),media_key,file_sha256,file_enc_sha256,
		coalesce(file_length,0),coalesce(direct_path,''),coalesce(mime_type,''),coalesce(duration,0),coalesce(voice,0),
		coalesce(poll_options,''),coalesce(max_selections,0),coalesce(source_chat,''),coalesce(source_sender,''),coalesce(gif_playback,0)
		FROM messages WHERE chat_jid=? `+clause, append([]any{chat.String()}, args...)...).Scan(&r.Info.ID, &sender, &timestamp, &r.Info.IsFromMe,
		&r.Content, &r.Kind, &r.Type, &r.Filename, &r.URL, &r.Key, &r.Hash, &r.EncHash, &r.Length,
		&r.DirectPath, &r.MIME, &r.Duration, &r.Voice, &r.PollOptions, &r.MaxSelections, &r.SourceChat, &r.SourceSender, &r.GIF)
	if err != nil {
		return nil, fmt.Errorf("message lookup: %w", err)
	}
	r.Info.Chat, r.Info.IsGroup = chat, chat.Server == types.GroupServer
	if r.Info.Sender, err = types.ParseJID(sender); err != nil {
		return nil, err
	}
	if r.Info.Timestamp, err = time.Parse(time.RFC3339Nano, timestamp); err != nil {
		return nil, err
	}
	return &r, nil
}

// Poll votes and receipts need the original wire identities, not display aliases.
func (r *Record) Original() types.MessageInfo {
	i := r.Info
	if j, err := types.ParseJID(r.SourceChat); err == nil && j.User != "" {
		i.Chat = j
	}
	if j, err := types.ParseJID(r.SourceSender); err == nil && j.User != "" {
		i.Sender = j
	}
	return i
}

var safeExtension = regexp.MustCompile(`^\.[A-Za-z0-9]{1,10}$`)

func (r *Record) CacheName() string {
	return cacheName(r.Info.Chat.String(), r.Info.ID, r.Filename, r.Hash)
}

func cacheName(chat, id, filename string, hash []byte) string {
	ext := filepath.Ext(filename)
	if !safeExtension.MatchString(ext) {
		ext = ".bin"
	}
	sum := sha256.Sum256([]byte(chat + "\x00" + id + "\x00" + string(hash)))
	return fmt.Sprintf("%x%s", sum[:16], ext)
}

func (r *Record) UpdateDirectPath(ctx context.Context, db *sql.DB, path string, at time.Time) error {
	if at.IsZero() {
		at = time.Now()
	}
	result, err := db.ExecContext(ctx, `UPDATE messages SET direct_path=?,refreshed_ms=? WHERE chat_jid=? AND id=?
		AND file_sha256=? AND media_key=? AND (refreshed_ms IS NULL OR refreshed_ms<=?) AND kind!='deleted'`,
		path, at.UnixMilli(), r.Info.Chat.String(), r.Info.ID, r.Hash, r.Key, at.UnixMilli())
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return errors.New("attachment changed or a newer download path is already stored")
	}
	r.DirectPath = path
	return nil
}

func MarkRead(ctx context.Context, db *sql.DB, jid types.JID, ids []string) error {
	data, err := json.Marshal(ids)
	if err != nil {
		return err
	}
	_, err = db.ExecContext(ctx, `UPDATE messages SET is_read=1 WHERE chat_jid=? AND is_read=0
		AND id IN (SELECT value FROM json_each(?))`, jid.String(), string(data))
	return err
}

func MarkReadThrough(ctx context.Context, db *sql.DB, jid types.JID, until time.Time) error {
	_, err := db.ExecContext(ctx, "UPDATE messages SET is_read=1 WHERE chat_jid=? AND is_from_me=0 AND is_read=0 AND timestamp<=?", jid.String(), until.UTC().Format(TimeLayout))
	return err
}

// ClearChat returns only cache names belonging to records removed by the transaction.
func ClearChat(ctx context.Context, db *sql.DB, chat types.JID, until string) ([]string, error) {
	var files []string
	err := Transaction(ctx, db, func(tx *sql.Tx) error {
		if _, err := tx.Exec("DELETE FROM pending_edits WHERE chat_jid=? AND edit_ms<=unixepoch(?)*1000", chat.String(), until); err != nil {
			return err
		}
		rows, err := tx.Query(`DELETE FROM messages WHERE chat_jid=? AND timestamp<=?
			RETURNING id,coalesce(media_type,''),coalesce(filename,''),file_sha256`, chat.String(), until)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var r Record
			if err = rows.Scan(&r.Info.ID, &r.Type, &r.Filename, &r.Hash); err != nil {
				return err
			}
			if r.Type != "" {
				r.Info.Chat = chat
				files = append(files, r.CacheName())
			}
		}
		if err = rows.Err(); err != nil {
			return err
		}
		_, err = tx.Exec("DELETE FROM chats WHERE jid=? AND NOT EXISTS(SELECT 1 FROM messages WHERE chat_jid=chats.jid)", chat.String())
		return err
	})
	if err != nil {
		return nil, err
	}
	return files, nil
}
