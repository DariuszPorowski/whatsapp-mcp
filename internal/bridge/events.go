package bridge

import (
	"encoding/json"
	"fmt"
	"net/http"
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
		return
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
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-store")
	ctrl := http.NewResponseController(w)
	queue := make(chan []byte, 32)
	b.subscribers.Store(queue, true)
	defer b.subscribers.Delete(queue)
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
			if _, err := fmt.Fprintf(w, "data: %s\n\n", data); err != nil {
				return
			}
		}
	}
}
