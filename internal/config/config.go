// Package config keeps the bridge, MCP server and exporter on the same device store.
package config

import (
	"cmp"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

type Config struct {
	StoreDir    string
	Outbox      string
	BridgeAddr  string
	Allowed     map[string]bool
	ReadOnly    bool
	Admin       bool
	EventReplay bool
	Profile     string
}

func Load() (Config, error) {
	var c Config
	dir := os.Getenv("WHATSAPP_STORE_DIR")
	if dir == "" {
		base, err := os.UserConfigDir()
		if err != nil {
			return c, fmt.Errorf("set WHATSAPP_STORE_DIR: %w", err)
		}
		dir = filepath.Join(base, "whatsapp-mcp", "store")
	}
	c.StoreDir = filepath.Clean(dir)
	c.Outbox = filepath.Clean(cmp.Or(os.Getenv("WHATSAPP_OUTBOX"), filepath.Join(c.StoreDir, "outbox")))
	if !filepath.IsAbs(c.StoreDir) || !filepath.IsAbs(c.Outbox) {
		return c, errors.New("WHATSAPP_STORE_DIR and WHATSAPP_OUTBOX must be absolute paths")
	}
	var err error
	c.BridgeAddr, err = loopback("WHATSAPP_BRIDGE_PORT", "28741")
	if err != nil {
		return c, err
	}
	for key, dest := range map[string]*bool{"WHATSAPP_READ_ONLY": &c.ReadOnly, "WHATSAPP_ADMIN": &c.Admin, "WHATSAPP_EVENT_REPLAY": &c.EventReplay} {
		*dest, err = strconv.ParseBool(cmp.Or(os.Getenv(key), "false"))
		if err != nil {
			return c, fmt.Errorf("%s: %w", key, err)
		}
	}
	if raw := os.Getenv("WHATSAPP_ALLOWED_CHATS"); raw != "" {
		c.Allowed = make(map[string]bool)
		for entry := range strings.SplitSeq(raw, ",") {
			jid, err := NormalizeJID(entry)
			if err != nil {
				return c, fmt.Errorf("WHATSAPP_ALLOWED_CHATS: %w", err)
			}
			c.Allowed[jid] = true
		}
	}
	return c, nil
}

func MCPAddr() (string, error) {
	return loopback("WHATSAPP_MCP_PORT", "28742")
}

func loopback(key, defaultPort string) (string, error) {
	port, err := strconv.ParseUint(cmp.Or(os.Getenv(key), defaultPort), 10, 16)
	if err != nil || port == 0 {
		return "", fmt.Errorf("%s must be 1..65535", key)
	}
	return fmt.Sprintf("127.0.0.1:%d", port), nil
}

var address = regexp.MustCompile(`^(?:[0-9]{5,15}@s\.whatsapp\.net|[0-9]+@lid|[0-9]+(?:-[0-9]+)?@g\.us)$`)
var phoneFormatting = strings.NewReplacer(" ", "", "-", "", "(", "", ")", "")

func NormalizeJID(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if !strings.Contains(raw, "@") {
		raw = phoneFormatting.Replace(strings.TrimPrefix(raw, "+")) + "@s.whatsapp.net"
	}
	if !address.MatchString(raw) {
		return "", errors.New("use an international phone number or a direct, LID or group JID")
	}
	return raw, nil
}
