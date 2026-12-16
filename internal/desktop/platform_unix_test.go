//go:build linux || darwin

package desktop

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLoginFile(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("XDG_CONFIG_HOME", dir)
	item, err := currentLoginItem()
	if err != nil {
		t.Fatal(err)
	}
	if state, err := item.status(); err != nil || state != loginOff {
		t.Fatalf("login item is not opt-in: %v, %v", state, err)
	}
	if err = item.set(true); err != nil {
		t.Fatal(err)
	}
	if state, err := item.status(); err != nil || state != loginOn {
		t.Fatalf("login item not enabled: %v, %v", state, err)
	}
	found := false
	err = filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		found = strings.Contains(string(data), "desktop") && strings.Contains(string(data), "-login")
		name := filepath.Base(os.Args[0])
		stale := strings.Replace(string(data), name, strings.Repeat("x", len(name)), 1)
		return os.WriteFile(path, []byte(stale), 0600)
	})
	if err != nil || !found {
		t.Fatalf("missing login launch arguments: %v", err)
	}
	if state, err := item.status(); err != nil || state != loginStale {
		t.Fatalf("moved app not detected: %v, %v", state, err)
	}
	if err = item.set(true); err != nil {
		t.Fatal(err)
	}
	if state, err := item.status(); err != nil || state != loginOn {
		t.Fatalf("startup repair failed: %v, %v", state, err)
	}
	if err = item.set(false); err != nil {
		t.Fatal(err)
	}
	if state, err := item.status(); err != nil || state != loginOff {
		t.Fatalf("login entry not removed: %v, %v", state, err)
	}
}
