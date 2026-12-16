package store

import (
	"context"
	"crypto/rand"
	"errors"
	"strings"
	"time"
	"unicode/utf8"
)

type FollowUp struct {
	ID          string       `json:"id"`
	Note        string       `json:"note"`
	Due         int64        `json:"due"`
	Original    ReviewItem   `json:"original"`
	Updates     []ReviewItem `json:"updates"`
	Unavailable bool         `json:"unavailable,omitempty"`
}

func (w *Workspace) Remind(ctx context.Context, a *Reader, ref Source, note string, due int64) error {
	note = strings.TrimSpace(note)
	if utf8.RuneCountInString(note) > 240 || due <= time.Now().Unix() {
		return errors.New("choose a future reminder time and use up to 240 characters")
	}
	item, err := a.Source(ctx, ref)
	if err != nil {
		return err
	}
	_, err = w.db.ExecContext(ctx, `INSERT INTO reminders(id,chat,message,note,due,since) VALUES(?,?,?,?,?,?)
		ON CONFLICT(chat,message) DO UPDATE SET note=excluded.note,due=excluded.due`, rand.Text(), item.Chat, item.ID, note, due, item.Sequence)
	return err
}

func (w *Workspace) UpdateReminder(ctx context.Context, id string, due int64, done bool) error {
	if id == "" {
		return errors.New("select a reminder")
	}
	query, args := "DELETE FROM reminders WHERE id=?", []any{id}
	if !done {
		if due <= time.Now().Unix() {
			return errors.New("choose a future snooze time")
		}
		query, args = "UPDATE reminders SET due=? WHERE id=?", []any{due, id}
	}
	result, err := w.db.ExecContext(ctx, query, args...)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err == nil && n == 0 {
		return errors.New("reminder no longer active")
	}
	return err
}

func (w *Workspace) FollowUps(ctx context.Context, a *Reader) ([]FollowUp, error) {
	rows, err := w.db.QueryContext(ctx, `SELECT id,chat,message,note,due,since FROM reminders ORDER BY due,id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := []FollowUp{}
	for rows.Next() {
		var f FollowUp
		var ref Source
		var since int64
		if err = rows.Scan(&f.ID, &ref.Chat, &ref.ID, &f.Note, &f.Due, &since); err != nil {
			return nil, err
		}
		original, err := a.Source(ctx, ref)
		if err != nil {
			if !errors.Is(err, ErrUnavailable) && !errors.Is(err, ErrChatNotAllowed) {
				return nil, err
			}
			f.Unavailable = true
			f.Note = ""
		} else {
			f.Original = original
			if original.Sequence > since {
				f.Original.Signal = "Updated since you set this reminder"
			}
			f.Updates, err = a.Changes(ctx, original.Chat, since, original.ID, 0)
			if err != nil {
				return nil, err
			}
		}
		items = append(items, f)
	}
	return items, rows.Err()
}

func (w *Workspace) Counts(ctx context.Context) (due, drafts int, err error) {
	err = w.db.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM reminders WHERE due<=unixepoch()),
		(SELECT count(*) FROM drafts WHERE state IN ('draft','pending'))`).Scan(&due, &drafts)
	return
}
