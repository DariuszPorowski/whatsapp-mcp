package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"regexp"
	"slices"
	"strings"
	"time"
)

type Source struct {
	Chat string `json:"chat_jid"`
	ID   string `json:"message_id"`
}

type ReviewItem struct {
	Source
	Name     string `json:"chat_name"`
	Sender   string `json:"sender"`
	Time     string `json:"timestamp"`
	Content  string `json:"content"`
	Kind     string `json:"kind"`
	FromMe   bool   `json:"is_from_me"`
	Edited   bool   `json:"edited"`
	Sequence int64  `json:"sequence"`
	Signal   string `json:"suggestion,omitempty"`
	Quoted   string `json:"quoted_id,omitempty"`
}

type Conversation struct {
	Chat  string       `json:"chat_jid"`
	Name  string       `json:"name"`
	Items []ReviewItem `json:"items"`
}

type Review struct {
	Conversations []Conversation `json:"conversations"`
	More          bool           `json:"more"`
	Next          int64          `json:"next,omitempty"`
}

// Clip by sequence rather than by conversation. Interleaved chats must not
// disappear when the MCP client requests the next page.
func (r *Review) Shorten() bool {
	var seq []int64
	for _, group := range r.Conversations {
		for _, item := range group.Items {
			seq = append(seq, item.Sequence)
		}
	}
	if len(seq) < 2 {
		return false
	}
	slices.Sort(seq)
	r.Next = seq[len(seq)/2-1]
	r.More = true
	for i := range r.Conversations {
		group := &r.Conversations[i]
		group.Items = slices.DeleteFunc(group.Items, func(item ReviewItem) bool { return item.Sequence > r.Next })
	}
	r.Conversations = slices.DeleteFunc(r.Conversations, func(group Conversation) bool { return len(group.Items) == 0 })
	return true
}

var (
	ErrUnavailable = errors.New("source no longer available")
	changedPlan    = regexp.MustCompile(`(?i)\b(rescheduled?|moved|postponed|instead|cancelled|canceled|new time|change of plan[s]?|deadline|pushed back|moved up|przełożon\w*|odwołan\w*|zmiana)\b`)
	requestText    = regexp.MustCompile(`(?i)\b(please|could you|can you|would you|let me know|send me|need you|remember to|proszę|możesz)\b`)
)

const reviewColumns = `m.chat_jid,m.id,` + chatName + `,coalesce(` + senderName + `,'Unknown'),coalesce(m.timestamp,''),coalesce(m.content,''),m.kind,
	coalesce(m.is_from_me,0),m.edited,m.review_seq,coalesce(m.quoted_id,'')`

func scanReview(s interface{ Scan(...any) error }) (ReviewItem, error) {
	var r ReviewItem
	err := s.Scan(&r.Chat, &r.ID, &r.Name, &r.Sender, &r.Time, &r.Content, &r.Kind, &r.FromMe, &r.Edited, &r.Sequence, &r.Quoted)
	return r, err
}

func (a *Reader) Source(ctx context.Context, ref Source) (ReviewItem, error) {
	var empty ReviewItem
	if ref.ID == "" {
		return empty, errors.New("message_id is required")
	}
	id, err := a.Canonical(ctx, ref.Chat)
	if err != nil {
		return empty, err
	}
	if err = a.CheckAllowed(ctx, id); err != nil {
		return empty, err
	}
	r, err := scanReview(a.db.QueryRowContext(ctx, `SELECT `+reviewColumns+` FROM messages m`+messageJoins+
		` WHERE m.chat_jid=? AND m.id=? AND m.kind NOT IN ('deleted','view_once')`, id, ref.ID))
	if errors.Is(err, sql.ErrNoRows) {
		return empty, ErrUnavailable
	}
	return r, err
}

func (a *Reader) LatestSequence(ctx context.Context, chat string) (int64, error) {
	if err := a.CheckAllowed(ctx, chat); err != nil {
		return 0, err
	}
	var seq int64
	err := a.db.QueryRowContext(ctx, `SELECT coalesce(max(review_seq),0) FROM messages WHERE chat_jid=?`, chat).Scan(&seq)
	return seq, err
}

func (w *Workspace) SelectReview(ctx context.Context, a *Reader, chats []string) error {
	selected, err := a.Selected(ctx, chats)
	if err != nil {
		return err
	}
	return Transaction(ctx, w.db, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, "DELETE FROM review_chats"); err != nil {
			return err
		}
		for _, chat := range selected {
			if _, err := tx.ExecContext(ctx, "INSERT INTO review_chats VALUES(?)", chat); err != nil {
				return err
			}
		}
		return nil
	})
}

func (w *Workspace) ReviewChats(ctx context.Context) ([]string, error) {
	rows, err := w.db.QueryContext(ctx, "SELECT chat FROM review_chats ORDER BY chat")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var chat string
		if err = rows.Scan(&chat); err != nil {
			return nil, err
		}
		out = append(out, chat)
	}
	return out, rows.Err()
}

func (w *Workspace) CatchUp(ctx context.Context, a *Reader, chats []string, after int64) (Review, error) {
	result := Review{Conversations: []Conversation{}}
	if len(chats) == 0 {
		return result, nil
	}
	if after < 0 || len(chats) > 500 {
		return result, errors.New("invalid review cursor or selection")
	}
	if err := a.checkIndex(ctx); err != nil {
		return result, err
	}
	positions := map[string]int64{}
	for _, raw := range chats {
		chat, err := a.Canonical(ctx, raw)
		if err != nil {
			return result, err
		}
		if err = a.CheckAllowed(ctx, chat); err != nil {
			return result, err
		}
		var cursor int64
		err = w.db.QueryRowContext(ctx, "SELECT coalesce(max(seq),0) FROM checkpoints WHERE chat IN (?,?)", raw, chat).Scan(&cursor)
		if err != nil {
			return result, err
		}
		positions[chat] = max(positions[chat], cursor)
	}
	raw, err := json.Marshal(positions)
	if err != nil {
		return result, err
	}
	// A first review covers the past day. Later reviews include late arrivals
	// and edits regardless of the message's original WhatsApp timestamp.
	rows, err := a.db.QueryContext(ctx, `SELECT `+reviewColumns+` FROM json_each(?) j
		CROSS JOIN messages m ON m.chat_jid=j.key `+messageJoins+`
		WHERE m.review_seq>max(j.value,?) AND (j.value>0 OR m.timestamp>=?)
		AND m.kind NOT IN ('deleted','view_once','reaction','vote')
		ORDER BY m.review_seq LIMIT 51`, string(raw), after, time.Now().UTC().Add(-24*time.Hour).Format(TimeLayout))
	if err != nil {
		return result, err
	}
	defer rows.Close()
	index := map[string]int{}
	total, bytes := 0, 0
	for rows.Next() {
		r, err := scanReview(rows)
		if err != nil {
			return result, err
		}
		if total == 50 || total > 0 && bytes+len(r.Content) > 12000 {
			result.More = true
			break
		}
		total++
		result.Next = r.Sequence
		i, found := index[r.Chat]
		if !found {
			i = len(result.Conversations)
			index[r.Chat] = i
			result.Conversations = append(result.Conversations, Conversation{Chat: r.Chat, Name: r.Name})
		}
		items := result.Conversations[i].Items
		switch {
		case r.FromMe:
			for j := range items {
				if items[j].Signal == "Possible unanswered question" && (r.Quoted == items[j].ID || !strings.HasSuffix(r.Chat, "@g.us") && r.Time >= items[j].Time) {
					items[j].Signal = ""
				}
			}
		case changedPlan.MatchString(r.Content):
			r.Signal = "Possible plan change"
		case strings.ContainsAny(r.Content, "?？"):
			r.Signal = "Possible unanswered question"
		case requestText.MatchString(r.Content):
			r.Signal = "Possible request"
		case r.Edited:
			r.Signal = "Edited message"
		}
		if len(r.Content) > 1200 {
			t := []rune(r.Content)
			if len(t) > 400 {
				r.Content = string(t[:400]) + "…"
			}
		}
		bytes += len(r.Content)
		result.Conversations[i].Items = append(items, r)
	}
	return result, rows.Err()
}

func (w *Workspace) MarkReviewed(ctx context.Context, review Review) error {
	return Transaction(ctx, w.db, func(tx *sql.Tx) error {
		for _, group := range review.Conversations {
			if len(group.Items) == 0 {
				continue
			}
			seq := group.Items[len(group.Items)-1].Sequence
			if _, err := tx.ExecContext(ctx, `INSERT INTO checkpoints(chat,seq) VALUES(?,?)
				ON CONFLICT(chat) DO UPDATE SET seq=max(seq,excluded.seq)`, group.Chat, seq); err != nil {
				return err
			}
		}
		return nil
	})
}

func (a *Reader) Changes(ctx context.Context, chat string, since int64, source string, before int64) ([]ReviewItem, error) {
	if err := a.CheckAllowed(ctx, chat); err != nil {
		return nil, err
	}
	rows, err := a.db.QueryContext(ctx, `SELECT `+reviewColumns+` FROM messages m`+messageJoins+`
		WHERE m.chat_jid=?1 AND m.review_seq>?2 AND m.kind NOT IN ('deleted','view_once') AND m.id!=?3
		AND (?4=0 OR m.review_seq<?4)
		ORDER BY (m.quoted_id=?3 AND ?3!='') DESC,m.review_seq DESC LIMIT 11`, chat, since, source, before)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []ReviewItem{}
	for rows.Next() {
		r, err := scanReview(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}
