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
	if on, err := item.enabled(); err != nil || on {
		t.Fatalf("login item is not opt-in: %v, %v", on, err)
	}
	if err = item.set(true); err != nil {
		t.Fatal(err)
	}
	if on, err := item.enabled(); err != nil || !on {
		t.Fatalf("login item not enabled: %v, %v", on, err)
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
		return nil
	})
	if err != nil || !found {
		t.Fatalf("missing login launch arguments: %v", err)
	}
	if err = item.set(false); err != nil {
		t.Fatal(err)
	}
	if on, err := item.enabled(); err != nil || on {
		t.Fatalf("login entry not removed: %v, %v", on, err)
	}
}
