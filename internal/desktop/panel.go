package desktop

import (
	"crypto/subtle"
	_ "embed"
	"encoding/json"
	"net/http"
)

//go:embed panel.html
var panelHTML []byte

// The browser gets a per-run panel key, never the bridge bearer token. No
// message, contact, file or account API is reachable with the panel key.
func (c *controller) panel() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Content-Security-Policy", "default-src 'none'; script-src 'unsafe-inline'; style-src 'unsafe-inline'; img-src data:; connect-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'none'")
		if r.Host != c.api.Addr() {
			http.Error(w, "invalid host", http.StatusForbidden)
			return
		}
		if r.Method == http.MethodGet && r.URL.Path == "/desktop/" {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.Write(panelHTML)
			return
		}
		if r.Method != http.MethodPost || r.Header.Get("Origin") != "http://"+r.Host ||
			subtle.ConstantTimeCompare([]byte(r.Header.Get("X-Desktop-Key")), []byte(c.key)) != 1 {
			http.Error(w, "Reopen WhatsApp MCP from the desktop.", http.StatusForbidden)
			return
		}
		var err error
		switch r.URL.Path {
		case "/desktop/status":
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
		s := c.snapshot()
		s.Login, err = c.loginEnabled()
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(s)
	})
}
