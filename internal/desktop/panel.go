package desktop

import (
	"cmp"
	"context"
	"crypto/subtle"
	_ "embed"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/DariuszPorowski/whatsapp-mcp/internal/store"
)

//go:embed panel.html
var panelHTML []byte

//go:embed workspace.js
var workspaceJS []byte

type clientSetup struct {
	Command string            `json:"command"`
	Env     map[string]string `json:"env"`
	Files   map[string]string `json:"files"`
}

func setupConfig(exe string) (clientSetup, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return clientSetup{}, err
	}
	configDir, err := os.UserConfigDir()
	if err != nil {
		return clientSetup{}, err
	}
	env := map[string]string{"WHATSAPP_READ_ONLY": "true", "WHATSAPP_MCP_TRANSPORT": "stdio"}
	// Match the desktop account and its chat restrictions, never copy credentials.
	for _, key := range []string{"WHATSAPP_STORE_DIR", "WHATSAPP_BRIDGE_PORT", "WHATSAPP_ALLOWED_CHATS", "WHATSAPP_WHISPER_MODEL"} {
		if value := os.Getenv(key); value != "" {
			env[key] = value
		}
	}
	return clientSetup{
		Command: exe,
		Env:     env,
		Files: map[string]string{
			"claude":      filepath.Join(configDir, "Claude", "claude_desktop_config.json"),
			"codex":       filepath.Join(cmp.Or(os.Getenv("CODEX_HOME"), filepath.Join(home, ".codex")), "config.toml"),
			"copilot":     filepath.Join(cmp.Or(os.Getenv("COPILOT_HOME"), filepath.Join(home, ".copilot")), "mcp-config.json"),
			"cursor":      filepath.Join(home, ".cursor", "mcp.json"),
			"antigravity": filepath.Join(home, ".gemini", "config", "mcp_config.json"),
		},
	}, nil
}

func (c *controller) clientSetup() (clientSetup, error) {
	exe, err := os.Executable()
	if err != nil {
		return clientSetup{}, err
	}
	if runtime.GOOS == "darwin" && strings.Contains(exe, "/AppTranslocation/") {
		return clientSetup{}, errors.New("move WhatsApp MCP to Applications and reopen it before setting up your client")
	}
	s, err := setupConfig(exe)
	if err != nil {
		return clientSetup{}, err
	}
	s.Env["WHATSAPP_STORE_DIR"] = c.cfg.StoreDir
	if c.cfg.Outbox != "" {
		s.Env["WHATSAPP_OUTBOX"] = c.cfg.Outbox
	}
	return s, nil
}

func (c *controller) panelState(ctx context.Context) state {
	s := c.snapshot()
	var err error
	s.Login, err = c.loginStatus()
	if err != nil {
		s.LoginError = err.Error()
	}
	if c.api != nil {
		s.Due, s.Drafts, err = c.api.Workspace.Counts(ctx)
		if err != nil {
			s.HistoryError = err.Error()
		}
	}
	if s.Status == "Connected" || s.Status == "Reconnecting" {
		ctx, cancel := context.WithTimeout(ctx, time.Second)
		defer cancel()
		found, err := c.index.HasMessages(ctx)
		if err != nil {
			s.HistoryError = err.Error()
		} else {
			s.HistoryAvailable = &found
		}
	}
	return s
}

// The per-run panel key authorizes the local operator UI, never the bridge API.
func (c *controller) panel() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Content-Security-Policy", "default-src 'none'; script-src 'self' 'unsafe-inline'; style-src 'unsafe-inline'; img-src data:; connect-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'none'")
		if r.Host != c.api.Addr() {
			http.Error(w, "invalid host", http.StatusForbidden)
			return
		}
		if r.Method == http.MethodGet && r.URL.Path == "/desktop/" {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.Write(panelHTML)
			return
		}
		if r.Method == http.MethodGet && r.URL.Path == "/desktop/workspace.js" {
			w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
			w.Write(workspaceJS)
			return
		}
		if r.Method != http.MethodPost || r.Header.Get("Origin") != "http://"+r.Host ||
			subtle.ConstantTimeCompare([]byte(r.Header.Get("X-Desktop-Key")), []byte(c.key)) != 1 {
			http.Error(w, "Reopen WhatsApp MCP from the desktop.", http.StatusForbidden)
			return
		}
		var err error
		if action, ok := strings.CutPrefix(r.URL.Path, "/desktop/workspace/"); ok {
			c.handleWorkspace(w, r, action)
			return
		}
		switch r.URL.Path {
		case "/desktop/status":
		case "/desktop/cache", "/desktop/clear-cache":
			days, parseErr := strconv.Atoi(r.URL.Query().Get("days"))
			var token string
			if r.URL.Path == "/desktop/clear-cache" {
				token = r.Header.Get("X-Cache-Preview")
			}
			if parseErr != nil || r.URL.Path == "/desktop/clear-cache" && token == "" {
				http.Error(w, "preview the cache before clearing it", http.StatusBadRequest)
				return
			}
			plan, err := c.index.Cache(r.Context(), c.cfg.StoreDir, days, token)
			if err != nil {
				http.Error(w, err.Error(), http.StatusConflict)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(plan)
			return
		case "/desktop/backup":
			path, err := store.Backup(r.Context(), c.cfg.StoreDir)
			if err != nil {
				http.Error(w, err.Error(), http.StatusConflict)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]string{"path": path})
			return
		case "/desktop/setup":
			setup, err := c.clientSetup()
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(setup)
			return
		case "/desktop/retry":
			err = c.retryPairing()
		case "/desktop/start-at-login":
			err = c.setLogin(true)
		case "/desktop/disable-login":
			err = c.setLogin(false)
		case "/desktop/quit":
			w.WriteHeader(http.StatusNoContent)
			http.NewResponseController(w).Flush()
			c.quit()
			return
		default:
			http.NotFound(w, r)
			return
		}
		if err != nil {
			http.Error(w, err.Error(), http.StatusConflict)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(c.panelState(r.Context()))
	})
}
