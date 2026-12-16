package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"time"

	"go.mau.fi/whatsmeow/types"
)

func SetChatState(tx *sql.Tx, jid string, at int64, archived *bool, until *int64) error {
	if archived == nil && until == nil {
		return nil
	}
	var archiveAt, muteAt *int64
	if archived != nil {
		archiveAt = &at
	}
	if until != nil {
		muteAt = &at
	}
	_, err := tx.Exec(`INSERT INTO chats(jid,archived,archive_ms,mute_until_ms,mute_ms) VALUES(?,?,?,?,?)
		ON CONFLICT(jid) DO UPDATE SET
		archived=CASE WHEN excluded.archive_ms>=coalesce(chats.archive_ms,-1) THEN excluded.archived ELSE chats.archived END,
		archive_ms=max(coalesce(chats.archive_ms,-1),coalesce(excluded.archive_ms,-1)),
		mute_until_ms=CASE WHEN excluded.mute_ms>=coalesce(chats.mute_ms,-1) THEN excluded.mute_until_ms ELSE chats.mute_until_ms END,
		mute_ms=max(coalesce(chats.mute_ms,-1),coalesce(excluded.mute_ms,-1))`, jid, archived, archiveAt, until, muteAt)
	return err
}

type executor interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

func Delivery(ctx context.Context, db executor, chat types.JID, ids []string, kind types.ReceiptType, at time.Time) error {
	if (chat.Server != types.DefaultUserServer && chat.Server != types.HiddenUserServer) || at.Unix() <= 0 {
		return nil
	}
	var column string
	switch kind {
	case types.ReceiptTypeDelivered:
		column = "delivered_at"
	case types.ReceiptTypeRead:
		column = "read_at"
	case types.ReceiptTypePlayed:
		column = "played_at"
	default:
		return nil
	}
	raw, err := json.Marshal(ids)
	if err != nil {
		return err
	}
	_, err = db.ExecContext(ctx, `UPDATE messages SET `+column+`=?1 WHERE chat_jid=?2 AND is_from_me=1
		AND id IN (SELECT value FROM json_each(?3)) AND (`+column+` IS NULL OR `+column+`>?1)`, at.UTC().Format(TimeLayout), chat.String(), string(raw))
	return err
}

// Summarize the latest update per sender. Missing vote data is not a withdrawal.
func (a *Reader) activity(ctx context.Context, message row) (row, error) {
	out := row{}
	if message["kind"] == "deleted" || message["kind"] == "view_once" {
		return out, nil
	}
	rows, err := a.db.QueryContext(ctx, `SELECT kind,content,vote_hashes FROM (
		SELECT kind,content,vote_hashes,row_number() OVER (PARTITION BY kind,sender
			ORDER BY coalesce(nullif(activity_ms,0),unixepoch(timestamp,'subsec')*1000) DESC,id DESC) AS n
		FROM messages WHERE chat_jid=? AND quoted_id=? AND quoted_id!='' AND kind IN ('reaction','vote')
	) WHERE n=1`, message["chat_jid"], message["id"])
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	options := map[[32]byte]string{}
	totals := map[string]int{}
	if names, ok := message["poll_options"].([]string); ok {
		for _, name := range names {
			options[sha256.Sum256([]byte(name))] = name
			totals[name] = 0
		}
	}
	reactions := map[string]int{}
	unknown, voters := 0, 0
	for rows.Next() {
		var kind, text string
		var hashes *string
		if err = rows.Scan(&kind, &text, &hashes); err != nil {
			return nil, err
		}
		if kind == "reaction" {
			if text != "" && text != "[Reaction removed]" {
				reactions[text]++
			}
			continue
		}
		if hashes == nil {
			unknown++
			continue
		}
		var votes [][]byte
		if err = json.Unmarshal([]byte(*hashes), &votes); err != nil {
			return nil, err
		}
		if len(votes) == 0 {
			continue
		}
		seen := map[string]bool{}
		for _, hash := range votes {
			if len(hash) != 32 {
				break
			}
			name, ok := options[[32]byte(hash)]
			if !ok {
				break
			}
			seen[name] = true
		}
		if len(seen) != len(votes) {
			unknown++
			continue
		}
		voters++
		for name := range seen {
			totals[name]++
		}
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	out["reactions"] = reactions
	if message["kind"] == "poll" {
		out["poll_results"] = row{"counts": totals, "known_voters": voters, "unknown_votes": unknown, "scope": "locally observed votes"}
	}
	return out, nil
}

func (a *Reader) attachQuotes(ctx context.Context, hits []row) error {
	// Only the already scoped results supply chat IDs, never the quoted payload.
	var anchors [][3]any
	for i, r := range hits {
		if id, _ := r["quoted_id"].(string); id != "" {
			anchors = append(anchors, [3]any{i, r["chat_jid"], id})
		}
	}
	if len(anchors) == 0 {
		return nil
	}
	raw, err := json.Marshal(anchors)
	if err != nil {
		return err
	}
	return a.each(ctx, `SELECT json_extract(h.value,'$[0]') AS anchor,m.id,m.sender,m.kind,m.content
		FROM json_each(?) h CROSS JOIN messages m ON m.chat_jid=json_extract(h.value,'$[1]') AND m.id=json_extract(h.value,'$[2]')
		WHERE m.kind NOT IN ('deleted','view_once')`, []any{string(raw)}, func(q row) error {
		r := hits[q["anchor"].(int64)]
		delete(q, "anchor")
		r["quote"] = q
		return nil
	})
}
