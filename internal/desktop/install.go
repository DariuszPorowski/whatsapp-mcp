package desktop

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"

	"github.com/pelletier/go-toml/v2"
)

func (s clientSetup) snippet(client, profile string) ([]byte, error) {
	if profile == "" {
		return nil, errors.New("save access before configuring a client")
	}
	env := maps.Clone(s.Env)
	env["WHATSAPP_PROFILE"] = profile
	entry := map[string]any{"command": s.Command, "args": []string{}, "env": env}
	if client == "codex" {
		raw, err := toml.Marshal(map[string]any{"mcp_servers": map[string]any{"whatsapp": entry}})
		return bytes.TrimPrefix(raw, []byte("[mcp_servers]\n")), err
	}
	if client == "copilot" || client == "cursor" {
		entry["type"] = "stdio"
	}
	if client == "copilot" {
		entry["tools"] = []string{"*"}
	}
	return json.MarshalIndent(map[string]any{"mcpServers": map[string]any{"whatsapp": entry}}, "", "  ")
}

func mergeSettings(client string, old, snippet []byte) ([]byte, error) {
	conflict := errors.New("a whatsapp entry already exists. Use Copy config to update it manually. No settings were changed")
	if client == "codex" {
		var parsed map[string]any
		if err := toml.Unmarshal(old, &parsed); err != nil {
			return nil, fmt.Errorf("cannot parse existing TOML: %w", err)
		}
		if servers, ok := parsed["mcp_servers"].(map[string]any); ok && servers["whatsapp"] != nil {
			return nil, conflict
		}
		out := bytes.Join([][]byte{old, snippet}, []byte("\n"))
		if err := toml.Unmarshal(out, &parsed); err != nil {
			return nil, fmt.Errorf("merge not possible; use manual setup: %w", err)
		}
		return out, nil
	}
	root := map[string]json.RawMessage{}
	if len(bytes.TrimSpace(old)) > 0 {
		if err := json.Unmarshal(old, &root); err != nil || root == nil {
			return nil, errors.New("expected a JSON object; use manual setup to preserve existing settings")
		}
	}
	servers := map[string]json.RawMessage{}
	if raw, ok := root["mcpServers"]; ok {
		if err := json.Unmarshal(raw, &servers); err != nil || servers == nil {
			return nil, errors.New("existing mcpServers must be an object")
		}
	}
	if _, ok := servers["whatsapp"]; ok {
		return nil, conflict
	}
	var addition map[string]map[string]json.RawMessage
	if err := json.Unmarshal(snippet, &addition); err != nil {
		return nil, err
	}
	servers["whatsapp"] = addition["mcpServers"]["whatsapp"]
	merged, err := json.Marshal(servers)
	if err != nil {
		return nil, err
	}
	root["mcpServers"] = merged
	return json.MarshalIndent(root, "", "  ")
}

// The browser selects a supported client, never a path, executable or payload.
func (s clientSetup) install(client, profile string) error {
	path := s.Files[client]
	if !filepath.IsAbs(path) {
		return errors.New("use manual setup for this client")
	}
	snippet, err := s.snippet(client, profile)
	if err != nil {
		return err
	}
	before, err := os.Lstat(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	var old []byte
	if before != nil {
		if !before.Mode().IsRegular() || before.Size() > 4<<20 {
			return errors.New("unexpected settings file; use manual setup")
		}
		if old, err = os.ReadFile(path); err != nil {
			return err
		}
	}
	out, err := mergeSettings(client, old, snippet)
	if err != nil {
		return err
	}
	dir := filepath.Dir(path)
	if err = os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".whatsapp-settings-")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	_, err = tmp.Write(out)
	if err == nil {
		err = tmp.Sync()
	}
	if err = errors.Join(err, tmp.Close()); err != nil {
		return err
	}
	if before == nil {
		return os.Link(tmp.Name(), path)
	}
	now, err := os.Lstat(path)
	if err != nil || !os.SameFile(before, now) {
		return errors.New("client settings changed; close the client and retry")
	}
	data, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(old, data) {
		return errors.New("client settings changed; close the client and retry")
	}
	return os.Rename(tmp.Name(), path)
}
