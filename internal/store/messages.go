package store

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"unicode/utf8"
)

const messageFields = `m.id,m.chat_jid,` + chatName + ` AS chat_name,m.timestamp,m.sender,
	` + senderName + ` AS sender_name,m.is_from_me,m.content,m.kind,m.is_read,m.edited,
	m.media_type,m.filename,m.mime_type,m.file_length,m.duration,m.voice,
	m.quoted_id,m.quoted_sender,m.poll_options,m.max_selections,m.mentioned_me,m.delivered_at,m.read_at,m.played_at,m.gif_playback`
const messageJoins = ` JOIN chats c ON c.jid=m.chat_jid LEFT JOIN contacts person ON person.jid=c.jid` + senderJoins
const messagesSQL = `SELECT ` + messageFields + ` FROM messages m` + messageJoins
const latest = ` ORDER BY m.timestamp DESC,m.id DESC,m.chat_jid`

func (a *Reader) HasMessages(ctx context.Context) (bool, error) {
	f, err := a.scoped(ctx, "chat_jid")
	if err != nil {
		return false, err
	}
	var found bool
	err = a.db.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM messages"+f.where()+")", f.args...).Scan(&found)
	return found, err
}

type MessageList struct {
	Page
	After          string `json:"after,omitempty" jsonschema:"Exclusive ISO-8601 lower bound (UTC by default)"`
	Before         string `json:"before,omitempty" jsonschema:"Exclusive ISO-8601 upper bound (UTC by default)"`
	Sender         string `json:"sender_phone_number,omitempty"`
	Chat           string `json:"chat_jid,omitempty"`
	Query          string `json:"query,omitempty" jsonschema:"Literal text to search for"`
	SearchMode     string `json:"search_mode,omitempty" jsonschema:"substring (newest first) or all_terms (literal space-separated terms in any order, ranked)"`
	MentionedMe    bool   `json:"mentioned_me,omitempty" jsonschema:"Only messages explicitly mentioning this account"`
	IncludeQuote   bool   `json:"include_quote,omitempty" jsonschema:"Look up quoted text within each matching chat"`
	VoiceOnly      bool   `json:"voice_only,omitempty" jsonschema:"Only voice notes"`
	IncludeContext *bool  `json:"include_context,omitempty" jsonschema:"Attach surrounding messages. Defaults to true for filtered results or explicit context sizes, false for unfiltered pages."`
	ContextBefore  *int   `json:"context_before,omitempty" jsonschema:"Earlier messages per match (default 1)"`
	ContextAfter   *int   `json:"context_after,omitempty" jsonschema:"Later messages per match (default 1)"`
	Unread         bool   `json:"unread_only,omitempty"`
	MediaType      string `json:"media_type,omitempty"`
}

func (a *Reader) Messages(ctx context.Context, in MessageList) ([]row, error) {
	f, err := a.scoped(ctx, "m.chat_jid")
	if err != nil {
		return nil, err
	}
	scopeClauses := len(f.clauses)
	for op, bound := range map[string]string{">": in.After, "<": in.Before} {
		if bound != "" {
			ts, err := date(bound)
			if err != nil {
				return nil, err
			}
			f.add("m.timestamp "+op+" ?", ts)
		}
	}
	for col, raw := range map[string]string{"m.sender": in.Sender, "m.chat_jid": in.Chat} {
		if raw != "" {
			id, err := a.Canonical(ctx, raw)
			if err != nil {
				return nil, err
			}
			f.add(col+"=?", id)
		}
	}
	if in.MediaType != "" {
		f.add("m.media_type=?", in.MediaType)
	}
	if in.Unread {
		f.add("m.is_from_me=0 AND m.is_read=0")
	}
	if in.MentionedMe {
		f.add("m.mentioned_me=1")
	}
	if in.VoiceOnly {
		f.add("m.voice=1 AND m.media_type='audio'")
	}
	var terms []string
	switch in.SearchMode {
	case "", "substring":
		if in.Query != "" {
			terms = []string{in.Query}
		}
	case "all_terms":
		terms = strings.Fields(in.Query)
		if len(terms) == 0 || len(terms) > 32 {
			return nil, errors.New("all_terms requires 1..32 terms")
		}
	default:
		return nil, errors.New("search_mode must be substring or all_terms")
	}
	if strings.ContainsRune(in.Query, 0) {
		return nil, errors.New("NUL is not supported in search terms")
	}
	query, order := messagesSQL, latest
	var matches []string
	for _, q := range terms {
		if utf8.RuneCountInString(q) >= 3 {
			matches = append(matches, `"`+strings.ReplaceAll(q, `"`, `""`)+`"`)
		} else {
			f.add("instr(fold(m.content),fold(?))", q)
		}
	}
	if len(matches) > 0 {
		query += " JOIN messages_fts ON messages_fts.rowid=m.rowid"
		f.add("messages_fts MATCH ?", strings.Join(matches, " AND "))
		if in.SearchMode == "all_terms" {
			order = " ORDER BY messages_fts.rank,m.timestamp DESC,m.id DESC,m.chat_jid"
		}
	}
	args, err := in.Page.params(f.args, 20)
	if err != nil {
		return nil, err
	}
	hits, err := a.rows(ctx, query+f.where()+order+" LIMIT ? OFFSET ?", args)
	if err == nil && in.IncludeQuote {
		err = a.attachQuotes(ctx, hits)
	}
	withContext := len(f.clauses) > scopeClauses || in.ContextBefore != nil || in.ContextAfter != nil
	if err == nil && value(in.IncludeContext, withContext) {
		err = a.neighbors(ctx, hits, value(in.ContextBefore, 1), value(in.ContextAfter, 1))
	}
	return hits, err
}

// One batched index seek query per side, even when many matches share a chat.
func (a *Reader) neighbors(ctx context.Context, hits []row, before, after int) error {
	if before < 0 || before > 50 || after < 0 || after > 50 || (before+after)*len(hits) > 500 {
		return errors.New("use 0..50 per side and no more than 500 context messages per page")
	}
	if len(hits) == 0 {
		return nil
	}
	anchors := make([][3]any, len(hits))
	for i, r := range hits {
		anchors[i] = [3]any{r["chat_jid"], r["timestamp"], r["id"]}
	}
	data, err := json.Marshal(anchors)
	if err != nil {
		return err
	}
	for _, side := range []struct {
		key, op, order string
		count          int
	}{
		{"before", "<", "DESC", before}, {"after", ">", "ASC", after},
	} {
		for _, r := range hits {
			r[side.key] = []row{}
		}
		if side.count == 0 {
			continue
		}
		query := `SELECT h.key AS anchor,` + messageFields + ` FROM json_each(?) h
			CROSS JOIN messages m ON m.rowid IN (
				SELECT rowid FROM messages WHERE chat_jid=json_extract(h.value,'$[0]')
				AND (timestamp,id) ` + side.op + ` (json_extract(h.value,'$[1]'),json_extract(h.value,'$[2]'))
				ORDER BY timestamp ` + side.order + `,id ` + side.order + ` LIMIT ?)` +
			messageJoins + ` ORDER BY h.key,m.timestamp,m.id`
		err = a.each(ctx, query, []any{string(data), side.count}, func(r row) error {
			hit := hits[r["anchor"].(int64)]
			delete(r, "anchor")
			hit[side.key] = append(hit[side.key].([]row), r)
			return nil
		})
		if err != nil {
			return err
		}
	}
	return nil
}

type ContextInput struct {
	ID            string `json:"message_id"`
	Chat          string `json:"chat_jid,omitempty"`
	Before        *int   `json:"before,omitempty" jsonschema:"Earlier messages (default 5)"`
	After         *int   `json:"after,omitempty" jsonschema:"Later messages (default 5)"`
	IncludeQuote  bool   `json:"include_quote,omitempty"`
	ContentOffset int    `json:"content_offset,omitempty" jsonschema:"Continue a long message from next_content_offset (characters)"`
}

func (a *Reader) MessageContext(ctx context.Context, in ContextInput) (row, error) {
	f, err := a.scoped(ctx, "m.chat_jid")
	if err != nil {
		return nil, err
	}
	f.add("m.id=?", in.ID)
	if in.Chat != "" {
		chat, err := a.Canonical(ctx, in.Chat)
		if err != nil {
			return nil, err
		}
		f.add("m.chat_jid=?", chat)
	}
	hits, err := a.rows(ctx, messagesSQL+f.where()+" LIMIT 2", f.args)
	if err != nil {
		return nil, err
	}
	if len(hits) == 0 {
		return nil, errors.New("message not found")
	}
	if len(hits) > 1 {
		return nil, errors.New("ambiguous message_id; specify chat_jid")
	}
	if err = a.neighbors(ctx, hits, value(in.Before, 5), value(in.After, 5)); err != nil {
		return nil, err
	}
	r := hits[0]
	out, err := a.activity(ctx, r)
	if err != nil {
		return nil, err
	}
	if in.IncludeQuote {
		if err = a.attachQuotes(ctx, hits); err != nil {
			return nil, err
		}
		if q := r["quote"]; q != nil {
			out["quote"] = q
			delete(r, "quote")
		}
	}
	if in.ContentOffset != 0 {
		text, _ := r["content"].(string)
		if in.ContentOffset < 0 || in.ContentOffset >= utf8.RuneCountInString(text) {
			return nil, errors.New("invalid content_offset")
		}
		r["content"] = string([]rune(text)[in.ContentOffset:])
	}
	out["message"], out["before"], out["after"] = r, r["before"], r["after"]
	delete(r, "before")
	delete(r, "after")
	return out, nil
}

func (a *Reader) Export(ctx context.Context, raw string, w io.Writer) error {
	f, err := a.scoped(ctx, "m.chat_jid")
	if err != nil {
		return err
	}
	chat, err := a.Canonical(ctx, raw)
	if err != nil {
		return err
	}
	f.add("m.chat_jid=?", chat)
	enc := json.NewEncoder(w)
	found := false
	err = a.each(ctx, messagesSQL+f.where()+" ORDER BY m.timestamp,m.id", f.args, func(r row) error {
		found = true
		return enc.Encode(r)
	})
	if err == nil && !found {
		return errors.New("chat unavailable or empty")
	}
	return err
}

func (a *Reader) LastInteraction(ctx context.Context, jid string) (row, error) {
	f, err := a.scoped(ctx, "m.chat_jid")
	if err != nil {
		return nil, err
	}
	jid, err = a.Canonical(ctx, jid)
	if err != nil {
		return nil, err
	}
	f.add("(m.chat_jid=? OR m.sender=?)", jid, jid)
	return First(a.rows(ctx, messagesSQL+f.where()+latest+" LIMIT 1", f.args))

}
