package store

import (
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/DariuszPorowski/whatsapp-mcp/internal/config"
)

func TestReviewSequence(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	db, err := OpenDB(filepath.Join(dir, "messages.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err = Transaction(ctx, db, Initialize); err != nil {
		t.Fatal(err)
	}
	w, err := OpenWorkspace(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	a, err := OpenReader(config.Config{StoreDir: dir})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	chats := []string{"12345@g.us", "54321@g.us"}
	if _, err = db.Exec("INSERT INTO chats(jid) VALUES(?),(?)", chats[0], chats[1]); err != nil {
		t.Fatal(err)
	}
	at := time.Now().UTC().Format(TimeLayout)
	for i := range 55 {
		if _, err = db.Exec("INSERT INTO messages(chat_jid,id,timestamp,content) VALUES(?,?,?,?)", chats[i%2], fmt.Sprint(i), at, "please review"); err != nil {
			t.Fatal(err)
		}
	}
	first, err := w.CatchUp(ctx, a, chats, 0)
	if err != nil || !first.More || first.Next != 50 || !first.Shorten() || first.Next != 25 {
		t.Fatal(err, first.Next)
	}
	if err = w.MarkReviewed(ctx, first); err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec("UPDATE messages SET content=content,is_read=1"); err != nil {
		t.Fatal(err)
	}
	for _, after := range []int64{0, first.Next} {
		next, err := w.CatchUp(ctx, a, chats, after)
		if err != nil || next.More || len(next.Conversations) != 2 {
			t.Fatal(err, next)
		}
		seen := map[string]bool{}
		for _, group := range next.Conversations {
			for _, item := range group.Items {
				seen[item.ID] = true
			}
		}
		if len(seen) != 30 || !seen["25"] || !seen["54"] {
			t.Fatal("lost interleaved review results", seen)
		}
	}
}
