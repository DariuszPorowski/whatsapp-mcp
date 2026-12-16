package store

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
)

type TranscriptKey struct {
	Chat, ID, Model, Language string
	Translate                 bool
	Hash                      []byte
}

func (a *Reader) Transcript(ctx context.Context, key *TranscriptKey) (row, error) {
	chat, err := a.Canonical(ctx, key.Chat)
	if err != nil {
		return nil, err
	}
	key.Chat = chat
	if err = a.CheckAllowed(ctx, chat); err != nil {
		return nil, err
	}
	var lang, text sql.NullString
	err = a.db.QueryRowContext(ctx, `SELECT m.file_sha256,t.detected,t.content FROM messages m
		LEFT JOIN transcripts t ON t.chat_jid=m.chat_jid AND t.message_id=m.id AND t.file_hash=m.file_sha256
		AND t.model=? AND t.language=? AND t.translate=?
		WHERE m.chat_jid=? AND m.id=? AND m.media_type IN ('audio','video') AND m.kind NOT IN ('deleted','view_once')`,
		key.Model, key.Language, key.Translate, key.Chat, key.ID).Scan(&key.Hash, &lang, &text)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, errors.New("no available audio or video for this message")
	}
	if err != nil {
		return nil, err
	}
	if !text.Valid {
		return nil, nil
	}
	return row{"language": lang.String, "text": text.String, "cached": true}, nil
}

// Keep ordinary queries on the read-only handle. Only cache a result if the
// original attachment still exists and did not change while whisper ran.
func (key TranscriptKey) Save(ctx context.Context, dir, detected, text string) error {
	if len(key.Hash) != 32 {
		return errors.New("missing attachment hash")
	}
	db, err := sql.Open("sqlite", dataSource(filepath.Join(dir, "messages.db"), "mode=rw&_pragma=foreign_keys(1)"))
	if err != nil {
		return err
	}
	defer db.Close()
	result, err := db.ExecContext(ctx, `INSERT OR REPLACE INTO transcripts(chat_jid,message_id,file_hash,model,language,translate,detected,content)
		SELECT chat_jid,id,file_sha256,?,?,?,?,? FROM messages WHERE chat_jid=? AND id=? AND file_sha256=?
		AND media_type IN ('audio','video') AND kind NOT IN ('deleted','view_once')`,
		key.Model, key.Language, key.Translate, detected, text, key.Chat, key.ID, key.Hash)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return errors.New("attachment changed while transcribing")
	}
	return nil
}
