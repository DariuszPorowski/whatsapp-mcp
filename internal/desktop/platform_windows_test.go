package desktop

import (
	"os"
	"slices"
	"testing"

	"golang.org/x/sys/windows"
)

func TestLoginCommand(t *testing.T) {
	item, err := currentLoginItem()
	if err != nil {
		t.Fatal(err)
	}
	args, err := windows.DecomposeCommandLine(string(item.(windowsLogin)))
	if err != nil {
		t.Fatal(err)
	}
	path, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(args, []string{path, "desktop", "-login"}) {
		t.Fatalf("unexpected command: %q", args)
	}
}
