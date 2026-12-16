package desktop

import (
	"errors"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/godbus/dbus/v5"
)

const opener = "xdg-open"

func GraphicalLaunch() bool { return false }

func installMenuEntry() error {
	dir := os.Getenv("XDG_DATA_HOME")
	if dir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return err
		}
		dir = filepath.Join(home, ".local", "share")
	}
	if !filepath.IsAbs(dir) {
		return errors.New("XDG_DATA_HOME must be an absolute path")
	}
	item, err := launcher(filepath.Join(dir, "applications"), "desktop")
	if err != nil {
		return err
	}
	return item.set(true)
}

func prepareSession(install bool) error {
	if os.Getenv("DISPLAY") == "" && os.Getenv("WAYLAND_DISPLAY") == "" {
		return errors.New("desktop mode needs a graphical session; use whatsapp-mcp bridge on a headless host")
	}
	if _, err := exec.LookPath(opener); err != nil {
		return errors.New("install xdg-utils to open the WhatsApp MCP desktop panel")
	}
	if install {
		return installMenuEntry()
	}
	return nil
}

func hasTray() bool {
	conn, err := dbus.ConnectSessionBus()
	if err != nil {
		return false
	}
	defer conn.Close()
	var present bool
	err = conn.BusObject().Call("org.freedesktop.DBus.NameHasOwner", 0, "org.kde.StatusNotifierWatcher").Store(&present)
	return err == nil && present
}

func Alert(err error) {
	if e := exec.Command("zenity", "--error", "--title="+title, "--no-markup", "--text="+err.Error()).Run(); e != nil {
		log.Print(err)
	}
}

func currentLoginItem() (loginItem, error) {
	base, err := os.UserConfigDir()
	if err != nil {
		return nil, err
	}
	return launcher(filepath.Join(base, "autostart"), "desktop -login")
}

func launcher(dir, args string) (loginFile, error) {
	exe, err := os.Executable()
	if err != nil {
		return loginFile{}, err
	}
	if strings.ContainsAny(exe, "\r\n") {
		return loginFile{}, errors.New("invalid executable path for desktop entry")
	}
	quoted := strings.NewReplacer(`\`, `\\\\`, `"`, `\\"`, "`", "\\\\`", "$", "\\\\$", "%", "%%").Replace(exe)
	return loginFile{filepath.Join(dir, "whatsapp-mcp.desktop"), `[Desktop Entry]
Type=Application
Name=WhatsApp MCP
Comment=Connect WhatsApp to local MCP clients
Icon=mail-message-new
Exec="` + quoted + `" ` + args + `
Terminal=false
Categories=Network;InstantMessaging;
`}, nil
}
