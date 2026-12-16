package bridge

import (
	"bufio"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"go.mau.fi/whatsmeow/types"

	"github.com/DariuszPorowski/whatsapp-mcp/internal/config"
)

func TestLocalEventReplay(t *testing.T) {
	cfg := config.Config{BridgeAddr: "127.0.0.1:0", StoreDir: t.TempDir(), EventReplay: true}
	api, err := Listen(cfg)
	if err != nil {
		t.Fatal(err)
	}
	chat := types.NewJID("12345", types.GroupServer)
	api.Notify(chat, Result{"message_id": "one"})
	api.Notify(types.NewJID("99999", types.GroupServer), Result{"message_id": "hidden"})
	api.Notify(chat, Result{"message_id": "three"})
	if err = api.Close(); err != nil {
		t.Fatal(err)
	}
	cfg.Allowed = map[string]bool{chat.String(): true}
	api, err = Listen(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer api.Close()
	s := httptest.NewServer(api.Handler(nil))
	defer s.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "GET", s.URL+"/api/events", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+api.token)
	req.Header.Set("Last-Event-ID", "1")
	res, err := s.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	reader := bufio.NewReader(res.Body)
	for _, want := range []string{"id: 3", `"three"`, "\n", "id: 4", `"four"`} {
		if want == "id: 4" {
			api.Notify(chat, Result{"message_id": "four"})
		}
		line, err := reader.ReadString('\n')
		if err != nil || !strings.Contains(line, want) {
			t.Fatal(line, err)
		}
	}
}

func TestStoreOwner(t *testing.T) {
	cfg := config.Config{BridgeAddr: "127.0.0.1:0"}
	if t.Name() == os.Getenv("MCP_LOCK_TEST") {
		cfg.StoreDir = os.Getenv("MCP_LOCK_DIR")
		if _, err := Listen(cfg); err != nil {
			t.Fatal(err)
		}
		os.Exit(0) // Exit without Close to exercise OS cleanup.
	}
	cfg.StoreDir = t.TempDir()
	api, err := Listen(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if other, err := Listen(cfg); err == nil || !strings.Contains(err.Error(), "another copy") {
		if other != nil {
			other.Close()
		}
		t.Fatal("second owner not refused", err)
	}
	if err = api.Close(); err != nil {
		t.Fatal(err)
	}
	child := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestStoreOwner$")
	child.Env = append(os.Environ(), "MCP_LOCK_TEST="+t.Name(), "MCP_LOCK_DIR="+cfg.StoreDir)
	if output, err := child.CombinedOutput(); err != nil {
		t.Fatalf("%s: %v", output, err)
	}
	api, err = Listen(cfg)
	if err != nil {
		t.Fatal("lock survived owner exit", err)
	}
	api.Close()
}
