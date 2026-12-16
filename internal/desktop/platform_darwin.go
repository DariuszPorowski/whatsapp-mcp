package desktop

import (
	"bytes"
	"encoding/xml"
	"errors"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

const opener = "/usr/bin/open"

// Finder supplies this marker through the bundle's LSEnvironment only.
func GraphicalLaunch() bool     { return os.Getenv("WHATSAPP_MCP_APP") == "1" }
func prepareSession(bool) error { return nil }
func hasTray() bool             { return true }

func Alert(err error) {
	const script = `on run argv
display alert "WhatsApp MCP" message (item 1 of argv) as critical
end run`
	if e := exec.Command("/usr/bin/osascript", "-e", script, "--", err.Error()).Run(); e != nil {
		log.Print(err)
	}
}

func currentLoginItem() (loginItem, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, err
	}
	exe, err := os.Executable()
	if err != nil {
		return nil, err
	}
	var escaped bytes.Buffer
	if err = xml.EscapeText(&escaped, []byte(exe)); err != nil {
		return nil, err
	}
	const label = "com.github.DariuszPorowski.whatsapp-mcp"
	return macLogin{loginFile{filepath.Join(home, "Library", "LaunchAgents", label+".plist"),
		`<?xml version="1.0" encoding="UTF-8"?>
<plist version="1.0"><dict>
<key>Label</key><string>` + label + `</string>
<key>ProgramArguments</key><array><string>` + escaped.String() + `</string><string>desktop</string><string>-login</string></array>
<key>RunAtLoad</key><true/>
<key>LimitLoadToSessionType</key><string>Aqua</string>
</dict></plist>
`}, strings.Contains(exe, "/AppTranslocation/")}, nil
}

type macLogin struct {
	loginFile
	translocated bool
}

func (item macLogin) set(on bool) error {
	if on && item.translocated {
		return errors.New("move WhatsApp MCP to Applications and reopen it before enabling start at sign-in")
	}
	return item.loginFile.set(on)
}
