package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestSharedStoreIndependentOfWorkingDirectory(t *testing.T) {
	for _, key := range []string{"WHATSAPP_STORE_DIR", "WHATSAPP_OUTBOX", "WHATSAPP_READ_ONLY", "WHATSAPP_ADMIN", "WHATSAPP_ALLOWED_CHATS", "WHATSAPP_BRIDGE_PORT"} {
		t.Setenv(key, "")
	}
	base, err := os.UserConfigDir()
	if err != nil {
		t.Fatal(err)
	}
	want := filepath.Join(base, "whatsapp-mcp", "store")
	for range 2 {
		t.Chdir(t.TempDir())
		cfg, err := Load()
		if err != nil {
			t.Fatal(err)
		}
		if cfg.StoreDir != want || cfg.Outbox != filepath.Join(want, "outbox") {
			t.Fatalf("unexpected paths: %+v", cfg)
		}
	}
	t.Setenv("WHATSAPP_STORE_DIR", "relative")
	if _, err = Load(); err == nil {
		t.Fatal("relative store would split the bridge and MCP client")
	}
}
