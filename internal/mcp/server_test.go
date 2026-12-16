package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/DariuszPorowski/whatsapp-mcp/internal/bridge"
	"github.com/DariuszPorowski/whatsapp-mcp/internal/config"
	"github.com/DariuszPorowski/whatsapp-mcp/internal/store"
)

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func testApp(t *testing.T) *app {
	t.Helper()
	t.Setenv("WHATSAPP_STORE_DIR", t.TempDir())
	for _, key := range []string{"WHATSAPP_ADMIN", "WHATSAPP_READ_ONLY", "WHATSAPP_OUTBOX", "WHATSAPP_ALLOWED_CHATS", "WHATSAPP_BRIDGE_PORT"} {
		t.Setenv(key, "")
	}
	cfg, err := config.Load()
	must(t, err)
	index, err := store.OpenReader(cfg)
	must(t, err)
	a := &app{cfg: cfg, index: index, client: bridge.NewClient(cfg)}
	t.Cleanup(func() { a.index.Close(); a.client.Close() })
	must(t, os.WriteFile(filepath.Join(a.cfg.StoreDir, "bridge.token"), []byte("sample-bridge-token"), 0600))
	return a
}

type bearer string

func (token bearer) RoundTrip(req *http.Request) (*http.Response, error) {
	r := req.Clone(req.Context())
	r.Header.Set("Authorization", "Bearer "+string(token))
	return http.DefaultTransport.RoundTrip(r)
}

func TestStreamableHTTP(t *testing.T) {
	a := testApp(t)
	token := strings.Repeat("t", 32)
	h, err := httpHandler(a.server(), token)
	must(t, err)
	server := httptest.NewServer(h)
	defer server.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	endpoint := server.URL + "/mcp"
	res, err := http.Post(endpoint, "application/json", strings.NewReader("{}"))
	must(t, err)
	res.Body.Close()
	if res.StatusCode != http.StatusUnauthorized {
		t.Fatal(res.Status)
	}
	client := sdk.NewClient(&sdk.Implementation{Name: "test", Version: "1"}, nil)
	transport := &sdk.StreamableClientTransport{Endpoint: endpoint, HTTPClient: &http.Client{Transport: bearer(token)}, MaxRetries: -1}
	session, err := client.Connect(ctx, transport, nil)
	must(t, err)
	defer session.Close()
	discovery, err := session.Discover(ctx, nil)
	must(t, err)
	if !slices.Equal(discovery.SupportedVersions, []string{"2026-07-28"}) || session.ID() != "" {
		t.Fatalf("expected only current protocol without session IDs: %v, %q", discovery.SupportedVersions, session.ID())
	}
	result, err := session.CallTool(ctx, &sdk.CallToolParams{Name: "list_chats", Arguments: row{}})
	must(t, err)
	if !result.IsError || !strings.Contains(result.Content[0].(*sdk.TextContent).Text, "start the bridge") {
		t.Fatal(result)
	}
	if _, err = os.Stat(filepath.Join(a.cfg.StoreDir, "messages.db")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("read created a missing database")
	}
}

func TestRejectLegacyHandshake(t *testing.T) {
	a := testApp(t)
	st, ct := sdk.NewInMemoryTransports()
	ss, err := a.server().Connect(t.Context(), st, nil)
	must(t, err)
	defer ss.Close()
	c := sdk.NewClient(&sdk.Implementation{Name: "test", Version: "1"}, nil)
	session, err := c.Connect(t.Context(), ct, &sdk.ClientSessionOptions{ProtocolVersion: "2025-11-25"})
	if err == nil {
		session.Close()
		t.Fatal("negotiated a retired MCP protocol")
	}
	if !strings.Contains(err.Error(), "not supported") {
		t.Fatalf("unexpected rejection: %v", err)
	}
}

func TestStatusPermissions(t *testing.T) {
	for _, tc := range []struct {
		name                        string
		mcpReadOnly, bridgeReadOnly bool
		disconnected, unlinked      bool
		readOnly, canSend           bool
	}{
		{name: "writable", canSend: true},
		{name: "MCP only", mcpReadOnly: true, readOnly: true},
		{name: "bridge only", bridgeReadOnly: true, readOnly: true},
		{name: "both", mcpReadOnly: true, bridgeReadOnly: true, readOnly: true},
		{name: "disconnected", disconnected: true},
		{name: "not linked", unlinked: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := testApp(t)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				json.NewEncoder(w).Encode(row{"success": true, "connected": !tc.disconnected, "logged_in": !tc.unlinked, "read_only": tc.bridgeReadOnly})
			}))
			defer server.Close()
			a.cfg.ReadOnly = tc.mcpReadOnly
			a.cfg.BridgeAddr = server.Listener.Addr().String()
			a.client = bridge.NewClient(a.cfg)
			status, err := a.status(t.Context(), struct{}{})
			must(t, err)
			if status["read_only"] != tc.readOnly || status["can_send"] != tc.canSend ||
				status["mcp_read_only"] != tc.mcpReadOnly || status["bridge_read_only"] != tc.bridgeReadOnly {
				t.Fatal(status)
			}
		})
	}
}

func TestAdminAndActionPayloads(t *testing.T) {
	a := testApp(t)
	a.cfg.Admin = true
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer sample-bridge-token" {
			t.Error("missing bridge authorization")
		}
		var q request
		if err := json.NewDecoder(r.Body).Decode(&q); err != nil {
			t.Error(err)
		}
		json.NewEncoder(w).Encode(row{"success": true, "path": r.URL.Path, "request": q})
	}))
	defer server.Close()
	a.cfg.BridgeAddr = server.Listener.Addr().String()
	a.client = bridge.NewClient(a.cfg)
	st, ct := sdk.NewInMemoryTransports()
	ss, err := a.server().Connect(t.Context(), st, nil)
	must(t, err)
	defer ss.Close()
	c := sdk.NewClient(&sdk.Implementation{Name: "test", Version: "1"}, nil)
	session, err := c.Connect(t.Context(), ct, nil)
	must(t, err)
	defer session.Close()
	const contact = "15550100001"
	const group = "12345@g.us"
	for _, tc := range []struct {
		name, path string
		args       row
		want       request
	}{
		{"update_group_member", "participant", row{"chat_jid": group, "member_jid": contact, "action": "add"}, request{Chat: group, Recipient: contact, Action: "add"}},
		{"set_contact_blocked", "block", row{"chat_jid": contact, "blocked": false}, request{Chat: contact, Action: "unblock"}},
		{"delete_chat", "delete-chat", row{"chat_jid": contact, "last_message_id": "reviewed"}, request{Chat: contact, ID: "reviewed"}},
		{"request_history", "history", row{"chat_jid": group}, request{Chat: group, Count: 50}},
		{"send_poll", "send-poll", row{"chat_jid": group, "name": "When?", "options": []string{"Now", "Later"}}, request{Chat: group, Name: "When?", Options: []string{"Now", "Later"}, MaxSelections: 1}},
		{"send_typing", "typing", row{"chat_jid": group, "typing": false}, request{Chat: group, Typing: false}},
	} {
		result, err := session.CallTool(t.Context(), &sdk.CallToolParams{Name: tc.name, Arguments: tc.args})
		must(t, err)
		if result.IsError {
			t.Fatalf("%s: %v", tc.name, result.Content)
		}
		data := result.StructuredContent.(row)
		got, err := json.Marshal(data["request"])
		must(t, err)
		var payload request
		must(t, json.Unmarshal(got, &payload))
		if data["path"] != "/api/"+tc.path || !reflect.DeepEqual(payload, tc.want) {
			t.Errorf("%s: %s %s; want %s %+v", tc.name, data["path"], got, tc.path, tc.want)
		}
	}
}

func TestMediaProcessing(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("FFmpeg is optional")
	}
	a := testApp(t)
	downloads := filepath.Join(a.cfg.StoreDir, "downloads")
	must(t, os.Mkdir(downloads, 0700))
	must(t, os.Mkdir(a.cfg.Outbox, 0700))
	image := filepath.Join(downloads, "preview.png")
	wav := filepath.Join(a.cfg.Outbox, "source.wav")
	must(t, exec.CommandContext(t.Context(), "ffmpeg", "-loglevel", "error", "-f", "lavfi", "-i", "color=blue:s=64x48", "-frames:v", "1", image).Run())
	must(t, exec.CommandContext(t.Context(), "ffmpeg", "-loglevel", "error", "-f", "lavfi", "-i", "sine=duration=0.3", wav).Run())
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/download" {
			json.NewEncoder(w).Encode(row{"success": true, "file_path": image, "media_type": "image"})
			return
		}
		var q request
		if err := json.NewDecoder(r.Body).Decode(&q); err != nil {
			t.Error(err)
		}
		data, err := os.ReadFile(q.MediaPath)
		if err != nil || !q.Voice || !bytes.Contains(data, []byte("OpusHead")) {
			t.Error("no Opus upload", err)
		}
		fmt.Fprint(w, `{"success":true}`)
	}))
	defer server.Close()
	a.cfg.BridgeAddr = server.Listener.Addr().String()
	a.client = bridge.NewClient(a.cfg)
	res, _, err := a.preview(t.Context(), nil, Message{JID: "12345@g.us", ID: "img"})
	must(t, err)
	if len(res.Content) != 1 || !bytes.HasPrefix(res.Content[0].(*sdk.ImageContent).Data, []byte{0xff, 0xd8}) {
		t.Fatal("missing JPEG preview")
	}
	if _, err := a.sendVoice(t.Context(), Upload{Path: image}); err == nil {
		t.Fatal("uploaded from outside the outbox")
	}
	_, err = a.sendVoice(t.Context(), Upload{Path: wav, Recipient: "15550100000"})
	must(t, err)
	files, err := os.ReadDir(a.cfg.Outbox)
	must(t, err)
	if len(files) != 1 || files[0].Name() != "source.wav" {
		t.Fatal("voice conversion leaked temporary files or removed the source")
	}
}
