package desktop

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/DariuszPorowski/whatsapp-mcp/internal/bridge"
	"github.com/DariuszPorowski/whatsapp-mcp/internal/config"
	"github.com/DariuszPorowski/whatsapp-mcp/internal/store"
)

type testLogin struct {
	state loginState
	err   error
}

func (l *testLogin) status() (loginState, error) { return l.state, l.err }
func (l *testLogin) set(v bool) error {
	if l.err != nil {
		return l.err
	}
	l.state = loginOff
	if v {
		l.state = loginOn
	}
	return nil
}

func TestClientSetup(t *testing.T) {
	const exe = `C:\My Apps\WhatsApp MCP\whatsapp-mcp.exe`
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("APPDATA", home)
	t.Setenv("XDG_CONFIG_HOME", home)
	t.Setenv("CODEX_HOME", "")
	t.Setenv("COPILOT_HOME", "")
	t.Setenv("WHATSAPP_STORE_DIR", `C:\Users\Example\My "test" store`)
	t.Setenv("WHATSAPP_BRIDGE_PORT", "41234")
	t.Setenv("WHATSAPP_ALLOWED_CHATS", "15550100001")
	t.Setenv("WHATSAPP_READ_ONLY", "false")
	t.Setenv("WHATSAPP_MCP_TRANSPORT", "streamable-http")
	t.Setenv("WHATSAPP_MCP_TOKEN", "not-for-clients")
	t.Setenv("WHATSAPP_WHISPER_MODEL", "")
	setup, err := setupConfig(exe)
	if err != nil {
		t.Fatal(err)
	}
	if setup.Command != exe || !maps.Equal(setup.Env, map[string]string{
		"WHATSAPP_READ_ONLY": "true", "WHATSAPP_MCP_TRANSPORT": "stdio",
		"WHATSAPP_STORE_DIR": os.Getenv("WHATSAPP_STORE_DIR"), "WHATSAPP_BRIDGE_PORT": "41234", "WHATSAPP_ALLOWED_CHATS": "15550100001",
	}) {
		t.Fatal("unexpected MCP client config")
	}
	configDir, err := os.UserConfigDir()
	if err != nil {
		t.Fatal(err)
	}
	if !maps.Equal(setup.Files, map[string]string{
		"claude":      filepath.Join(configDir, "Claude", "claude_desktop_config.json"),
		"copilot":     filepath.Join(home, ".copilot", "mcp-config.json"),
		"codex":       filepath.Join(home, ".codex", "config.toml"),
		"cursor":      filepath.Join(home, ".cursor", "mcp.json"),
		"antigravity": filepath.Join(home, ".gemini", "config", "mcp_config.json"),
	}) {
		t.Fatal(setup.Files)
	}
	t.Setenv("CODEX_HOME", filepath.Join(home, "custom codex"))
	t.Setenv("COPILOT_HOME", filepath.Join(home, "custom copilot"))
	setup, err = setupConfig(exe)
	if err != nil {
		t.Fatal(err)
	}
	if setup.Files["codex"] != filepath.Join(os.Getenv("CODEX_HOME"), "config.toml") ||
		setup.Files["copilot"] != filepath.Join(os.Getenv("COPILOT_HOME"), "mcp-config.json") {
		t.Fatal("ignored custom client directories")
	}
}

func TestDesktopPanel(t *testing.T) {
	cfg := config.Config{BridgeAddr: "127.0.0.1:0", StoreDir: t.TempDir(), ReadOnly: true}
	api, err := bridge.Listen(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer api.Close()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	login := &testLogin{state: loginOff}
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
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if page.Code != 200 || strings.Contains(page.Body.String(), c.key) || strings.Contains(page.Body.String(), "synthetic picture") || strings.Contains(page.Body.String(), exe) {
		t.Fatal("panel shell contains private state or is unavailable")
	}
	send("/desktop/status", origin, "", 403)
	send("/desktop/setup", origin, "", 403)
	send("/desktop/setup", "https://example.org", c.key, 403)
	var setup clientSetup
	response := send("/desktop/setup", origin, c.key, 200)
	if err := json.Unmarshal(response.Body.Bytes(), &setup); err != nil || setup.Command != exe || setup.Env["WHATSAPP_READ_ONLY"] != "true" {
		t.Fatalf("expected read-only setup for this executable: %v", err)
	}
	send("/desktop/start-at-login", "https://example.org", c.key, 403)
	send("/desktop/quit", origin, "incorrect", 403)
	send("/api/send", origin, c.key, 403)
	send("/api/open-desktop", "", "", 401)
	if login.state != loginOff || ctx.Err() != nil || openCount != 0 {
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
	if s := read(); !bytes.Equal(s.QR, c.qr) || s.Login != loginOff || !s.ReadOnly {
		t.Fatal(s)
	}
	c.startupErr = errors.New("startup path unavailable")
	if s := read(); s.LoginError != c.startupErr.Error() || !bytes.Equal(s.QR, c.qr) {
		t.Fatal(s)
	}
	send("/desktop/start-at-login", origin, c.key, 409)
	c.startupErr = nil
	login.state = loginStale
	if s := read(); s.Login != loginStale || login.state != loginStale {
		t.Fatal("stale entry was hidden or silently changed")
	}
	send("/desktop/start-at-login", origin, c.key, 200)
	if read().Login != loginOn {
		t.Fatal("start at sign-in was not repaired")
	}
	send("/desktop/disable-login", origin, c.key, 200)
	if read().Login != loginOff {
		t.Fatal("start at sign-in stayed enabled")
	}
	login.err = errors.New("access denied")
	if s := read(); s.LoginError != login.err.Error() || s.Status != "Link your phone" || !bytes.Equal(s.QR, c.qr) {
		t.Fatal(s)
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

func TestPanelHistoryAvailability(t *testing.T) {
	cfg := config.Config{StoreDir: t.TempDir(), Allowed: map[string]bool{"12345@g.us": true}}
	index, err := store.OpenReader(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer index.Close()
	c := &controller{index: index, linked: true, startup: &testLogin{state: loginOff}}
	if s := c.panelState(t.Context()); s.HistoryError == "" || s.HistoryAvailable != nil {
		t.Fatal("unavailable database reported as empty")
	}
	db, err := store.OpenDB(filepath.Join(cfg.StoreDir, "messages.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := store.Transaction(t.Context(), db, store.Initialize); err != nil {
		t.Fatal(err)
	}
	for _, chat := range []string{"54321@g.us", "12345@g.us"} {
		if _, err := db.Exec("INSERT INTO chats(jid) VALUES(?)", chat); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec("INSERT INTO messages(id,chat_jid,content) VALUES('a',?,'example')", chat); err != nil {
			t.Fatal(err)
		}
		s := c.panelState(t.Context())
		if s.HistoryError != "" || s.HistoryAvailable == nil || *s.HistoryAvailable != cfg.Allowed[chat] {
			t.Fatalf("wrong history state after adding %s: %+v", chat, s)
		}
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

func TestDesktopMaintenance(t *testing.T) {
	cfg := config.Config{StoreDir: t.TempDir(), BridgeAddr: "127.0.0.1:0"}
	ctx := t.Context()
	api, err := bridge.Listen(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer api.Close()
	db, err := store.OpenDB(filepath.Join(cfg.StoreDir, "messages.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err = store.Transaction(ctx, db, store.Initialize); err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec(`INSERT INTO chats(jid) VALUES('12345@g.us');
			INSERT INTO messages(id,chat_jid,media_type,filename,content) VALUES('a','12345@g.us','document','a.pdf','example')`); err != nil {
		t.Fatal(err)
	}
	index, err := store.OpenReader(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer index.Close()
	c := &controller{api: api, cfg: cfg, index: index, key: "synthetic"}
	h := c.panel()
	origin := "http://" + api.Addr()
	post := func(path, key, token string, want int) []byte {
		t.Helper()
		req := httptest.NewRequest("POST", origin+"/desktop/"+path, nil)
		req.Header.Set("Origin", origin)
		req.Header.Set("X-Desktop-Key", key)
		req.Header.Set("X-Cache-Preview", token)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Code != want {
			t.Fatalf("%s returned %d: %s", path, w.Code, w.Body)
		}
		return w.Body.Bytes()
	}
	var record store.Record
	record.Info.ID = "a"
	record.Info.Chat.User, record.Info.Chat.Server = "12345", "g.us"
	record.Filename = "a.pdf"
	downloads := filepath.Join(cfg.StoreDir, "downloads")
	if err = os.Mkdir(downloads, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(downloads, record.CacheName())
	other := filepath.Join(downloads, "unrelated.pdf")
	for _, file := range []string{path, other} {
		if err = os.WriteFile(file, []byte("sample"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	post("cache?days=0", "", "", 403)
	post("clear-cache?days=0", c.key, "", 400)
	var plan store.CachePlan
	if err = json.Unmarshal(post("cache?days=30", c.key, "", 200), &plan); err != nil || plan.Files != 1 || plan.Eligible != 0 {
		t.Fatal(plan, err)
	}
	if err = json.Unmarshal(post("cache?days=0", c.key, "", 200), &plan); err != nil || plan.Eligible != 1 || plan.EligibleBytes != 6 {
		t.Fatal(plan, err)
	}
	if err = os.WriteFile(path, []byte("new size"), 0600); err != nil {
		t.Fatal(err)
	}
	post("clear-cache?days=0", c.key, plan.Token, 409)
	if err = json.Unmarshal(post("cache?days=0", c.key, "", 200), &plan); err != nil {
		t.Fatal(err)
	}
	post("clear-cache?days=0", c.key, plan.Token, 200)
	if _, err = os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("cache was not cleared")
	}
	if _, err = os.Stat(other); err != nil {
		t.Fatal("unexpected file removed", err)
	}
	post("backup", "", "", 403)
	var snapshot struct{ Path string }
	if err = json.Unmarshal(post("backup", c.key, "", 200), &snapshot); err != nil {
		t.Fatal(err)
	}
	target := t.TempDir()
	if err = store.Restore(ctx, snapshot.Path, target); err != nil {
		t.Fatal(err)
	}
	if err = store.Restore(ctx, snapshot.Path, target); err == nil {
		t.Fatal("replaced an existing index")
	}
	files, err := os.ReadDir(target)
	if err != nil || len(files) != 1 || files[0].Name() != "messages.db" {
		t.Fatal("unexpected restore files", files, err)
	}
	restored, err := store.OpenReader(config.Config{StoreDir: target})
	if err != nil {
		t.Fatal(err)
	}
	defer restored.Close()
	found, err := restored.Messages(ctx, store.MessageList{Query: "example"})
	if err != nil || len(found) != 1 {
		t.Fatal("missing restored search result", err)
	}
}
