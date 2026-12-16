package bridge

import (
	"context"
	"crypto/subtle"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net"
	"net/http"
	"slices"
	"strings"
	"time"
)

func respond(w http.ResponseWriter, status int, data Result) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	data["success"] = status < 400
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(data)
}

func (b *Server) Handler(device Service) http.Handler {
	mux := http.NewServeMux()
	if b.openPanel != nil {
		mux.HandleFunc("POST /api/open-desktop", func(w http.ResponseWriter, r *http.Request) {
			if err := b.openPanel(); err != nil {
				respond(w, http.StatusInternalServerError, Result{"message": err.Error()})
				return
			}
			respond(w, http.StatusOK, Result{})
		})
	}
	mux.HandleFunc("GET /api/events", b.stream)
	mux.HandleFunc("GET /api/status", func(w http.ResponseWriter, r *http.Request) {
		data := device.Status()
		data["read_only"] = b.cfg.ReadOnly
		respond(w, 200, data)
	})
	operations := []string{"send", "download", "edit", "delete", "react", "forward", "history", "mark-read", "group-members", "shared-groups", "mute", "archive", "create-group", "leave-group", "typing", "send-poll", "vote-poll", "create-event", "business"}
	if b.cfg.Admin {
		operations = append(operations, "block", "delete-chat", "participant")
	}
	for _, op := range operations {
		mux.HandleFunc("POST /api/"+op, func(w http.ResponseWriter, r *http.Request) {
			write := op != "download" && op != "group-members" && op != "shared-groups" && op != "history" && op != "business"
			profile := r.Header.Get("X-WhatsApp-Profile")
			if write && (b.cfg.ReadOnly || profile != "") {
				respond(w, 403, Result{"message": "bridge is read-only"})
				return
			}
			if t, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type")); t != "application/json" {
				respond(w, 415, Result{"message": "expected application/json"})
				return
			}
			var q Request
			d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 256<<10))
			d.DisallowUnknownFields()
			if err := d.Decode(&q); err != nil || d.Decode(new(any)) != io.EOF {
				respond(w, 400, Result{"message": "invalid or oversized JSON request"})
				return
			}
			var scope []string
			if profile != "" {
				p, err := b.Workspace.Profile(r.Context(), profile)
				if err != nil || !slices.Contains(p.Chats, q.Chat) {
					respond(w, 403, Result{"message": "chat not allowed"})
					return
				}
				scope = p.Chats
			}
			if !device.Ready() {
				respond(w, 503, Result{"message": "WhatsApp not connected; check the bridge and Linked Devices"})
				return
			}
			if write && !b.limiter.Allow() {
				respond(w, 429, Result{"message": "too many outgoing actions; wait before trying again"})
				return
			}
			ctx, cancel := context.WithTimeout(r.Context(), 90*time.Second)
			defer cancel()
			data, err := device.Action(ctx, op, q)
			if err != nil {
				status := 400
				if errors.Is(err, sql.ErrNoRows) {
					status = 404
				}
				if errors.Is(err, context.DeadlineExceeded) {
					status = 504
				}
				respond(w, status, Result{"message": err.Error()})
				return
			}
			if profile != "" && op == "shared-groups" {
				groups, ok := data["groups"].([]Result)
				if !ok {
					respond(w, 500, Result{"message": "invalid shared groups response"})
					return
				}
				data["groups"] = slices.DeleteFunc(groups, func(g Result) bool { id, _ := g["jid"].(string); return !slices.Contains(scope, id) })
			}
			respond(w, 200, data)
		})
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if b.panel != nil && strings.HasPrefix(r.URL.Path, "/desktop/") {
			b.panel.ServeHTTP(w, r)
			return
		}
		host, _, err := net.SplitHostPort(r.Host)
		if err != nil {
			host = r.Host
		}
		if (host != "localhost" && host != "127.0.0.1") || r.Header.Get("Origin") != "" || r.Header.Get("Sec-Fetch-Site") != "" {
			respond(w, 403, Result{"message": "use a local non-browser client"})
			return
		}
		if b.token == "" || subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte("Bearer "+b.token)) != 1 {
			respond(w, 401, Result{"message": "invalid bridge token; check WHATSAPP_STORE_DIR"})
			return
		}
		if r.Header.Get("X-WhatsApp-Profile") != "" && (r.URL.Path == "/api/events" || r.URL.Path == "/api/open-desktop") {
			respond(w, 403, Result{"message": "unavailable to managed clients"})
			return
		}
		mux.ServeHTTP(w, r)
	})
}
