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
	args, err := windows.DecomposeCommandLine(item.(windowsLogin).command())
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

func TestWindowsStartupMatchesCurrentApp(t *testing.T) {
	item := windowsLogin(`C:\My Apps\whatsapp-mcp.exe`)
	if !item.matches(item.command()) || !item.matches(`"c:\my apps\whatsapp-mcp.exe" desktop -login`) {
		t.Fatal("current executable not recognized")
	}
	for _, command := range []string{
		`"C:\Old App\whatsapp-mcp.exe" desktop -login`,
		`"C:\My Apps\whatsapp-mcp.exe" desktop`,
		item.command() + " extra",
	} {
		if item.matches(command) {
			t.Fatalf("accepted stale startup command %q", command)
		}
	}
}
