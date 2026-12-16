package desktop

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/DariuszPorowski/whatsapp-mcp/internal/bridge"
	"github.com/DariuszPorowski/whatsapp-mcp/internal/config"
)

type testLogin struct{ on bool }

func (l *testLogin) enabled() (bool, error) { return l.on, nil }
func (l *testLogin) set(v bool) error       { l.on = v; return nil }

func TestDesktopPanel(t *testing.T) {
	cfg := config.Config{BridgeAddr: "127.0.0.1:0", StoreDir: t.TempDir(), ReadOnly: true}
	api, err := bridge.Listen(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer api.Close()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	login := &testLogin{}
	c := &controller{api: api, cfg: cfg, key: "test-only", quit: cancel, startup: login, retry: make(chan struct{}, 1), qr: []byte("synthetic picture")}
	openCount := 0
	api.EnableDesktop(c.panel(), func() error { openCount++; return nil })
	h := api.Handler(c)
	origin := "http://" + api.Addr()
	send := func(path, from, key string, want int) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, origin+path, nil)
		req.Header.Set("Origin", from)
		req.Header.Set("X-Desktop-Key", key)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Code != want {
			t.Fatalf("%s: got HTTP %d; want %d", path, w.Code, want)
		}
		return w
	}
	page := httptest.NewRecorder()
	h.ServeHTTP(page, httptest.NewRequest(http.MethodGet, origin+"/desktop/", nil))
	if page.Code != 200 || strings.Contains(page.Body.String(), c.key) || strings.Contains(page.Body.String(), "synthetic picture") {
		t.Fatal("panel shell contains private state or is unavailable")
	}
	send("/desktop/status", origin, "", 403)
	send("/desktop/start-at-login", "https://example.org", c.key, 403)
	send("/desktop/quit", origin, "incorrect", 403)
	send("/api/send", origin, c.key, 403)
	send("/api/open-desktop", "", "", 401)
	if login.on || ctx.Err() != nil || openCount != 0 {
		t.Fatal("unexpected side effect")
	}
	read := func() state {
		t.Helper()
		w := send("/desktop/status", origin, c.key, 200)
		var s state
		if err := json.Unmarshal(w.Body.Bytes(), &s); err != nil {
			t.Fatal(err)
		}
		if w.Header().Get("Cache-Control") != "no-store" {
			t.Fatal("state was cacheable")
		}
		return s
	}
	if s := read(); !bytes.Equal(s.QR, c.qr) || s.Login || !s.ReadOnly {
		t.Fatal(s)
	}
	send("/desktop/start-at-login", origin, c.key, 200)
	if !read().Login {
		t.Fatal("start at sign-in was not enabled")
	}
	send("/desktop/disable-login", origin, c.key, 200)
	if read().Login {
		t.Fatal("start at sign-in stayed enabled")
	}
	send("/desktop/retry", origin, c.key, 409)
	c.qr = nil
	c.failure = "Pairing expired"
	if s := read(); s.Failure == "" || len(s.QR) != 0 {
		t.Fatal(s)
	}
	send("/desktop/retry", origin, c.key, 200)
	send("/desktop/retry", origin, c.key, 409)
	send("/desktop/quit", origin, c.key, 204)
	if ctx.Err() == nil {
		t.Fatal("quit did not stop the bridge")
	}
}

func TestTerminalBridgeDoesNotExposeDesktop(t *testing.T) {
	cfg := config.Config{BridgeAddr: "127.0.0.1:0", StoreDir: t.TempDir()}
	api, err := bridge.Listen(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer api.Close()
	w := httptest.NewRecorder()
	api.Handler(&controller{}).ServeHTTP(w, httptest.NewRequest("GET", "http://"+api.Addr()+"/desktop/", nil))
	if w.Code == http.StatusOK {
		t.Fatal("desktop controls available in terminal mode")
	}
}
