package desktop

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/pelletier/go-toml/v2"

	"github.com/DariuszPorowski/whatsapp-mcp/internal/bridge"
	"github.com/DariuszPorowski/whatsapp-mcp/internal/config"
	"github.com/DariuszPorowski/whatsapp-mcp/internal/store"
)

const projectChat = "12345@g.us"
const privateChat = "15550100001@s.whatsapp.net"

type testDevice struct {
	sends atomic.Int32
	fail  bool
}

func (d *testDevice) Ready() bool { return true }
func (d *testDevice) Status() bridge.Result {
	return bridge.Result{"connected": true, "logged_in": true}
}
func (d *testDevice) Action(_ context.Context, op string, q bridge.Request) (bridge.Result, error) {
	if op != "send" || q.Recipient != projectChat || q.Text != "confirmed" || q.ApprovedSequence == nil {
		return nil, errors.New("unexpected action")
	}
	d.sends.Add(1)
	if d.fail {
		return nil, context.DeadlineExceeded
	}
	return bridge.Result{"message_id": "accepted-1"}, nil
}

func workspaceFixture(t *testing.T) (*controller, *sql.DB) {
	t.Helper()
	dir := t.TempDir()
	cfg := config.Config{StoreDir: dir, BridgeAddr: "127.0.0.1:0", Outbox: filepath.Join(dir, "outbox")}
	if err := os.Mkdir(cfg.Outbox, 0700); err != nil {
		t.Fatal(err)
	}
	api, err := bridge.Listen(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { api.Close() })
	db, err := store.OpenDB(filepath.Join(dir, "messages.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if err = store.Transaction(t.Context(), db, store.Initialize); err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec(`INSERT INTO chats(jid,name) VALUES(?1,'Project'),(?2,'Family');
		INSERT INTO messages(id,chat_jid,sender,timestamp,is_read,is_from_me,content) VALUES
		('a',?1,?2,?3,0,0,'Can you review this?'),('a',?2,?2,?3,0,0,'family only')`, projectChat, privateChat, time.Now().UTC().Format(store.TimeLayout)); err != nil {
		t.Fatal(err)
	}
	reader, err := store.OpenReader(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { reader.Close() })
	c := &controller{cfg: cfg, api: api, index: reader, key: "test-only", startup: &testLogin{state: loginOff}}
	return c, db
}

func panelCall(t *testing.T, c *controller, action string, q workspaceRequest, want int) []byte {
	t.Helper()
	body, err := json.Marshal(q)
	if err != nil {
		t.Fatal(err)
	}
	origin := "http://" + c.api.Addr()
	req := httptest.NewRequest("POST", origin+"/desktop/workspace/"+action, bytes.NewReader(body))
	req.Header.Set("Origin", origin)
	req.Header.Set("X-Desktop-Key", c.key)
	w := httptest.NewRecorder()
	c.panel().ServeHTTP(w, req)
	if w.Code != want {
		t.Fatalf("%s: %s", action, w.Body)
	}
	return w.Body.Bytes()
}

func TestReviewAndFollowUps(t *testing.T) {
	c, db := workspaceFixture(t)
	var current struct {
		ID     string
		Review store.Review
	}
	review := func() store.Review {
		t.Helper()
		if err := json.Unmarshal(panelCall(t, c, "review", workspaceRequest{}, 200), &current); err != nil {
			t.Fatal(err)
		}
		return current.Review
	}
	panelCall(t, c, "select", workspaceRequest{Chats: []string{projectChat}}, 200)
	got := review()
	if len(got.Conversations) != 1 || got.Conversations[0].Items[0].Signal != "Possible unanswered question" {
		t.Fatal(got)
	}
	first := got.Conversations[0].Items[0]
	ref := workspaceRequest{Source: first.Source}
	if data := panelCall(t, c, "source", ref, 200); !bytes.Contains(data, []byte("Can you")) || bytes.Contains(data, []byte("family")) {
		t.Fatal(string(data))
	}
	if data := panelCall(t, c, "follow-ups", workspaceRequest{}, 200); string(data) != "[]\n" {
		t.Fatal("suggestion created a reminder")
	}
	ref.Note = "private task"
	ref.Due = time.Now().Add(time.Hour).Unix()
	panelCall(t, c, "remind", ref, 200)
	if _, err := db.Exec(`INSERT INTO messages(id,chat_jid,sender,timestamp,is_read,is_from_me,content,quoted_id)
		VALUES ('b',?1,?2,?3,0,0,'Deadline moved to Friday','a')`, projectChat, privateChat, first.Time); err != nil {
		t.Fatal(err)
	}
	panelCall(t, c, "caught-up", workspaceRequest{ID: current.ID}, 200)
	panelCall(t, c, "caught-up", workspaceRequest{ID: current.ID}, 409)
	got = review()
	if len(got.Conversations) != 1 || len(got.Conversations[0].Items) != 1 || got.Conversations[0].Items[0].Signal != "Possible plan change" {
		t.Fatal(got)
	}
	var reminders []store.FollowUp
	if err := json.Unmarshal(panelCall(t, c, "follow-ups", workspaceRequest{}, 200), &reminders); err != nil || len(reminders) != 1 || reminders[0].Original.ID != "a" || len(reminders[0].Updates) != 1 || reminders[0].Updates[0].ID != "b" {
		t.Fatal(reminders, err)
	}
	snooze := workspaceRequest{ID: reminders[0].ID, Due: ref.Due + 3600}
	panelCall(t, c, "snooze", snooze, 200)
	active, err := c.api.Workspace.FollowUps(t.Context(), c.index)
	if err != nil || active[0].Due != snooze.Due {
		t.Fatal(active, err)
	}
	panelCall(t, c, "done", snooze, 200)
	panelCall(t, c, "caught-up", workspaceRequest{ID: current.ID}, 200)
	if got = review(); len(got.Conversations) != 0 {
		t.Fatal(got)
	}
	if _, err = db.Exec(`UPDATE messages SET content='Revised plan',edited=1 WHERE chat_jid=? AND id='a'`, projectChat); err != nil {
		t.Fatal(err)
	}
	if got = review(); len(got.Conversations) != 1 || got.Conversations[0].Items[0].ID != "a" {
		t.Fatal(got)
	}
	var read int
	if err = db.QueryRow("SELECT count(*) FROM messages WHERE is_read!=0").Scan(&read); err != nil || read != 0 {
		t.Fatal(read, err)
	}
}

func TestInstallProfiles(t *testing.T) {
	s := clientSetup{Command: `C:\Program Files\WhatsApp MCP\whatsapp-mcp.exe`, Files: map[string]string{}, Env: map[string]string{"WHATSAPP_READ_ONLY": "true"}}
	for _, id := range []string{"claude", "cursor", "copilot", "antigravity", "codex"} {
		t.Run(id, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "settings")
			s.Files[id] = path
			old := `{"theme":"dark","mcpServers":{"other":{"command":"existing"}}}`
			parse := json.Unmarshal
			key := "mcpServers"
			if id == "codex" {
				old = "theme='dark'\n[mcp_servers.other]\ncommand='existing'\n"
				parse = toml.Unmarshal
				key = "mcp_servers"
			}
			if err := os.WriteFile(path, []byte(old), 0600); err != nil {
				t.Fatal(err)
			}
			if err := s.install(id, "test-profile"); err != nil {
				t.Fatal(err)
			}
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			var decoded map[string]any
			if err = parse(data, &decoded); err != nil {
				t.Fatal(err)
			}
			servers := decoded[key].(map[string]any)
			entry := servers["whatsapp"].(map[string]any)
			if decoded["theme"] != "dark" || servers["other"] == nil || entry["command"] != s.Command || entry["env"].(map[string]any)["WHATSAPP_PROFILE"] != "test-profile" {
				t.Fatal(decoded)
			}
			if err = s.install(id, "another-profile"); err == nil {
				t.Fatal("overwrote existing client")
			}
			check, err := os.ReadFile(path)
			if err != nil || !bytes.Equal(check, data) {
				t.Fatal("settings modified on conflict", err)
			}
		})
	}
	if err := s.install("generic", "id"); err == nil {
		t.Fatal("wrote settings for an unknown client")
	}
}

func TestManagedClientJourney(t *testing.T) {
	c, db := workspaceFixture(t)
	ws := c.api.Workspace
	device := new(testDevice)
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	served := make(chan error, 1)
	go func() { served <- c.api.Serve(ctx, device) }()
	defer func() { cancel(); <-served }()
	exe := filepath.Join(t.TempDir(), "whatsapp-mcp.exe")
	build := exec.CommandContext(ctx, "go", "build", "-o", exe, "./cmd/whatsapp-mcp")
	build.Dir = filepath.Join("..", "..")
	if data, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build: %v: %s", err, data)
	}
	_, port, err := net.SplitHostPort(c.api.Addr())
	if err != nil {
		t.Fatal(err)
	}
	start := func(client, mode string) (store.Profile, *sdk.ClientSession) {
		t.Helper()
		raw := panelCall(t, c, "access", workspaceRequest{Client: client, Mode: mode, Chats: []string{projectChat}}, 200)
		var p store.Profile
		if err := json.Unmarshal(raw, &p); err != nil {
			t.Fatal(err)
		}
		var snippet struct{ Text string }
		if err := json.Unmarshal(panelCall(t, c, "snippet", workspaceRequest{ID: p.ID}, 200), &snippet); err != nil {
			t.Fatal(err)
		}
		var cfg struct {
			Servers map[string]struct {
				Env map[string]string `json:"env"`
			} `json:"mcpServers"`
		}
		if err := json.Unmarshal([]byte(snippet.Text), &cfg); err != nil {
			t.Fatal(err)
		}
		cmd := exec.CommandContext(ctx, exe)
		cmd.Env = append(os.Environ(), "WHATSAPP_ALLOWED_CHATS=")
		for key, value := range cfg.Servers["whatsapp"].Env {
			cmd.Env = append(cmd.Env, key+"="+value)
		}
		cmd.Env = append(cmd.Env, "WHATSAPP_BRIDGE_PORT="+port, "WHATSAPP_ALLOWED_CHATS=")
		cl := sdk.NewClient(&sdk.Implementation{Name: "integration", Version: "1"}, nil)
		session, err := cl.Connect(ctx, &sdk.CommandTransport{Command: cmd}, nil)
		if err != nil {
			t.Fatal(err)
		}
		tools, err := session.ListTools(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		found := false
		for _, tool := range tools.Tools {
			switch tool.Name {
			case "draft_message":
				found = true
			case "send_message", "mark_messages_read", "delete_message", "send_file", "approve":
				t.Fatalf("unsafe managed tool %s", tool.Name)
			}
		}
		if found != (mode != "read") {
			t.Fatal("wrong draft mode")
		}
		return p, session
	}
	type object = map[string]any
	call := func(session *sdk.ClientSession, name string, args object) any {
		t.Helper()
		res, err := session.CallTool(ctx, &sdk.CallToolParams{Name: name, Arguments: args})
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if res.IsError {
			for _, block := range res.Content {
				if text, ok := block.(*sdk.TextContent); ok {
					t.Fatalf("%s: %s", name, text.Text)
				}
			}
			t.Fatalf("%s: tool failed without an error message", name)
		}
		return res.StructuredContent
	}
	read, readonly := start("claude", "read")
	defer readonly.Close()
	managedCfg := c.cfg
	managedCfg.BridgeAddr = c.api.Addr()
	managedCfg.Profile = read.ID
	client := bridge.NewClient(managedCfg)
	defer client.Close()
	for _, test := range []struct {
		name string
		q    bridge.Request
	}{
		{"send", bridge.Request{Recipient: projectChat, Text: "confirmed"}},
		{"download", bridge.Request{Chat: privateChat, ID: "a"}},
	} {
		if _, err := client.Call(ctx, test.name, test.q); err == nil || !strings.Contains(err.Error(), "403") {
			t.Fatal("bridge ignored client scope", test.name, err)
		}
	}
	if items := call(readonly, "list_messages", object{}).([]any); len(items) != 1 || items[0].(object)["chat_jid"] != projectChat {
		t.Fatal(items)
	}
	if hits := call(readonly, "list_messages", object{"chat_jid": privateChat}).([]any); len(hits) != 0 {
		t.Fatal("unselected chat visible")
	}
	if result := call(readonly, "catch_up", object{}).(object); len(result["conversations"].([]any)) != 1 {
		t.Fatal(result)
	}
	if r, err := readonly.CallTool(ctx, &sdk.CallToolParams{Name: "catch_up", Arguments: object{"chat_jids": []string{privateChat}}}); err != nil || !r.IsError {
		t.Fatal("unselected catch-up was visible", err)
	}
	if _, err := readonly.GetPrompt(ctx, &sdk.GetPromptParams{Name: "summarize_chat", Arguments: map[string]string{"chat_jid": privateChat}}); err == nil {
		t.Fatal("prompt ignored managed scope")
	}
	if p, err := ws.Profile(ctx, read.ID); err != nil || p.LastUse == 0 || p.LastContact == 0 {
		t.Fatal(p, err)
	}
	panelCall(t, c, "revoke", workspaceRequest{ID: read.ID}, 200)
	if r, err := readonly.CallTool(ctx, &sdk.CallToolParams{Name: "list_messages", Arguments: object{}}); err == nil && !r.IsError {
		t.Fatal("revoked process still had access")
	}
	_, draftOnly := start("copilot", "draft")
	defer draftOnly.Close()
	args := object{"chat_jid": projectChat, "message": "confirmed", "request_id": "idempotent"}
	draft := call(draftOnly, "draft_message", args).(object)
	zero := int64(0)
	if _, err := c.approve(ctx, device, workspaceRequest{ID: draft["draft_id"].(string), Sequence: &zero}); err == nil {
		t.Fatal("draft-only client could send")
	}
	panelCall(t, c, "access", workspaceRequest{Client: "copilot", Mode: "read", Chats: []string{privateChat}}, 200)
	if r, err := draftOnly.CallTool(ctx, &sdk.CallToolParams{Name: "list_messages", Arguments: object{}}); err == nil && !r.IsError {
		t.Fatal("process retained previous scope after access was changed")
	}
	if left, err := ws.Drafts(ctx, c.index, ""); err != nil || len(left) != 0 {
		t.Fatal("profile change left an old draft", left, err)
	}
	p, approved := start("cursor", "approve")
	defer approved.Close()
	if status := call(approved, "status", object{}).(object); status["can_send"] != false || status["can_request_approval"] != true {
		t.Fatal(status)
	}
	if r, err := approved.CallTool(ctx, &sdk.CallToolParams{Name: "draft_message", Arguments: object{"chat_jid": privateChat, "request_id": "x", "message": "no"}}); err != nil || !r.IsError {
		t.Fatal("unselected draft accepted", err)
	}
	file := filepath.Join(c.cfg.Outbox, "note.txt")
	if err = os.WriteFile(file, []byte("original"), 0600); err != nil {
		t.Fatal(err)
	}
	args["media_path"] = file
	request := call(approved, "draft_message", args).(object)
	id := request["draft_id"].(string)
	if again := call(approved, "draft_message", args).(object); again["draft_id"] != id || device.sends.Load() != 0 {
		t.Fatal(again)
	}
	drafts, err := ws.Drafts(ctx, c.index, id)
	if err != nil || len(drafts) != 1 || drafts[0].Size != 8 || drafts[0].Digest == "" {
		t.Fatal(drafts, err)
	}
	decision := workspaceRequest{ID: id, Sequence: &drafts[0].Current}
	if _, err = db.Exec("UPDATE messages SET content='Deadline changed' WHERE chat_jid=?", projectChat); err != nil {
		t.Fatal(err)
	}
	if _, err = c.approve(ctx, device, decision); err == nil || !strings.Contains(err.Error(), "conversation changed") {
		t.Fatal(err)
	}
	drafts, err = ws.Drafts(ctx, c.index, id)
	if err != nil || len(drafts[0].Updates) != 1 {
		t.Fatal(err, drafts)
	}
	decision.Sequence = &drafts[0].Current
	if err = os.WriteFile(file, []byte("modified"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err = c.approve(ctx, device, decision); err == nil || device.sends.Load() != 0 {
		t.Fatal("changed file sent")
	}
	if err = os.WriteFile(file, []byte("original"), 0600); err != nil {
		t.Fatal(err)
	}
	outcomes := make(chan error, 2)
	for range 2 {
		go func() { _, err := c.approve(ctx, device, decision); outcomes <- err }()
	}
	if a, b := <-outcomes, <-outcomes; (a == nil) == (b == nil) || device.sends.Load() != 1 {
		t.Fatal(a, b, device.sends.Load())
	}
	if again := call(approved, "draft_message", args).(object); again["state"] != "accepted" || again["result"] != "accepted-1" {
		t.Fatal(again)
	}
	device.fail = true
	args["request_id"] = "timeout"
	second := call(approved, "draft_message", args).(object)
	decision.ID = second["draft_id"].(string)
	for range 2 {
		if _, err = c.approve(ctx, device, decision); err == nil {
			t.Fatal("unexpected retry")
		}
	}
	if state, _, err := ws.DraftStatus(ctx, p, decision.ID); err != nil || state != "unknown" || device.sends.Load() != 2 {
		t.Fatal(state, err, fmt.Sprint(device.sends.Load()))
	}
	args["request_id"] = "shutdown"
	crash := call(approved, "draft_message", args).(object)
	crashID := crash["draft_id"].(string)
	if err = ws.Claim(ctx, crashID); err != nil {
		t.Fatal(err)
	}
	if err = ws.RecoverSending(ctx); err != nil {
		t.Fatal(err)
	}
	if status := call(approved, "draft_status", object{"draft_id": crashID}).(object); status["state"] != "unknown" {
		t.Fatal(status)
	}
	if err = ws.Claim(ctx, crashID); err == nil {
		t.Fatal("interrupted send was requeued")
	}
}
