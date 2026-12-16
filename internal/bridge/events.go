package bridge

import (
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"

	"go.mau.fi/whatsmeow/types"
)

// Notifications are hints. Never block WhatsApp ingestion on a slow subscriber.
func (b *Server) Notify(chat types.JID, data Result) {
	if b.cfg.Allowed != nil && !b.cfg.Allowed[chat.String()] {
		return
	}
	data["chat_jid"] = chat.String()
	payload, err := json.Marshal(data)
	if err != nil {
		log.Printf("encode event: %v", err)
		return
	}
	if b.events != nil {
		if _, err = b.events.Exec("INSERT INTO events(chat,data) VALUES(?,?)", chat.String(), payload); err != nil {
			log.Printf("record event: %v", err)
			return
		}
		// Subscribers read from their own cursors. One wakeup covers a burst.
		payload = nil
	}
	b.subscribers.Range(func(key, _ any) bool {
		select {
		case key.(chan []byte) <- payload:
		default:
		}
		return true
	})
}

func (b *Server) stream(w http.ResponseWriter, r *http.Request) {
	ctrl := http.NewResponseController(w)
	queue := make(chan []byte, 32)
	b.subscribers.Store(queue, true)
	defer b.subscribers.Delete(queue)
	var cursor int64
	last := r.Header.Get("Last-Event-ID")
	if b.events != nil {
		var oldest int64
		if err := b.events.QueryRowContext(r.Context(), "SELECT coalesce(min(seq),0),coalesce(max(seq),0) FROM events").Scan(&oldest, &cursor); err != nil {
			http.Error(w, "event log unavailable", http.StatusServiceUnavailable)
			return
		}
		if last != "" {
			n, err := strconv.ParseInt(last, 10, 64)
			if err != nil || n < 0 {
				http.Error(w, "invalid Last-Event-ID", http.StatusBadRequest)
				return
			}
			if n > cursor || n < oldest-1 {
				http.Error(w, "event cursor expired; refresh saved messages", http.StatusConflict)
				return
			}
			cursor = n
			select {
			case queue <- nil:
			default:
			}
		}
	} else if last != "" {
		http.Error(w, "event replay is disabled", http.StatusConflict)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-store")
	tick := time.NewTicker(20 * time.Second)
	defer tick.Stop()
	for {
		if ctrl.SetWriteDeadline(time.Now().Add(30*time.Second)) != nil || ctrl.Flush() != nil {
			return
		}
		select {
		case <-r.Context().Done():
			return
		case <-tick.C:
			if _, err := fmt.Fprint(w, ": keepalive\n\n"); err != nil {
				return
			}
		case data := <-queue:
			if b.events != nil {
				var err error
				cursor, err = b.replay(w, r, cursor)
				if err != nil {
					if r.Context().Err() == nil {
						log.Printf("replay events: %v", err)
					}
					return
				}
				continue
			}
			if _, err := fmt.Fprintf(w, "data: %s\n\n", data); err != nil {
				return
			}
		}
	}
}

func (b *Server) replay(w http.ResponseWriter, r *http.Request, cursor int64) (int64, error) {
	rows, err := b.events.QueryContext(r.Context(), "SELECT seq,chat,data FROM events WHERE seq>? ORDER BY seq", cursor)
	if err != nil {
		return cursor, err
	}
	defer rows.Close()
	var buf strings.Builder
	for rows.Next() {
		var seq int64
		var chat string
		var payload []byte
		if err = rows.Scan(&seq, &chat, &payload); err != nil {
			return cursor, err
		}
		if seq != cursor+1 {
			return cursor, fmt.Errorf("event cursor %d expired", cursor)
		}
		cursor = seq
		if b.cfg.Allowed == nil || b.cfg.Allowed[chat] {
			fmt.Fprintf(&buf, "id: %d\ndata: %s\n\n", seq, payload)
		}
	}
	if err = rows.Err(); err != nil {
		return cursor, err
	}
	// Release the single DB connection before a slow subscriber can block.
	_, err = fmt.Fprint(w, buf.String())
	return cursor, err
}
