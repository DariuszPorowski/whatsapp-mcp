package whatsapp

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waCommon"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/proto/waMmsRetry"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"

	"github.com/DariuszPorowski/whatsapp-mcp/internal/bridge"
	"github.com/DariuszPorowski/whatsapp-mcp/internal/config"
	"github.com/DariuszPorowski/whatsapp-mcp/internal/store"
)

func TestAcceptedSendWithIndexFailure(t *testing.T) {
	b, api, token := fixture(t, false)
	_, err := b.db.Exec(`CREATE TRIGGER failed_write BEFORE INSERT ON messages BEGIN SELECT RAISE(ABORT,'index failure'); END`)
	check(t, err)
	req := httptest.NewRequest("POST", "http://"+api.Addr()+"/api/send", strings.NewReader(`{"recipient":"15550100001","message":"hello"}`))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	api.Handler(b).ServeHTTP(w, req)
	var out bridge.Result
	check(t, json.Unmarshal(w.Body.Bytes(), &out))
	if w.Code != 200 || out["success"] != true || out["indexed"] != false || out["message_id"] != "sent-01" || out["warning"] == nil || out["timestamp"] == nil || b.network.(*testTransport).n.Load() != 1 {
		t.Fatal(w.Code, out)
	}
}

func TestAlbumEditsAndMentions(t *testing.T) {
	b, _, _ := fixture(t, false)
	ctx := t.Context()
	group, _ := parseJID("12345@g.us")
	author, _ := parseJID("15550100001")
	info := types.MessageInfo{ID: "album", Timestamp: time.Unix(100, 0), MessageSource: types.MessageSource{Chat: group, Sender: author, IsGroup: true}}
	feed := func(m *waE2E.Message) {
		t.Helper()
		check(t, b.event(ctx, (&events.Message{Info: info, RawMessage: m}).UnwrapRaw()))
	}
	body := &waE2E.ImageMessage{Caption: new("photo"), ContextInfo: &waE2E.ContextInfo{MentionedJID: []string{b.client.Store.GetJID().String()}}}
	feed(&waE2E.Message{AssociatedChildMessage: &waE2E.FutureProofMessage{Message: &waE2E.Message{ImageMessage: body}}})
	reader, err := store.OpenReader(config.Config{StoreDir: b.dir})
	check(t, err)
	defer reader.Close()
	hits, err := reader.Messages(ctx, store.MessageList{MentionedMe: true})
	check(t, err)
	if len(hits) != 1 || hits[0]["content"] != "photo" || hits[0]["media_type"] != "image" {
		t.Fatal(hits)
	}
	info.ID = "private"
	feed(&waE2E.Message{AssociatedChildMessage: &waE2E.FutureProofMessage{Message: &waE2E.Message{ViewOnceMessageV2: &waE2E.FutureProofMessage{Message: &waE2E.Message{ImageMessage: body}}}}})
	private, err := store.LoadRecord(ctx, b.db, group, "private")
	check(t, err)
	if private.Kind != "view_once" || private.Type != "" || private.Content == "photo" {
		t.Fatal(private)
	}
	doc := func(caption string) *waE2E.Message {
		return &waE2E.Message{DocumentWithCaptionMessage: &waE2E.FutureProofMessage{Message: &waE2E.Message{DocumentMessage: &waE2E.DocumentMessage{Caption: &caption, FileName: new("file.pdf")}}}}
	}
	edit := func(ts int64, text string) {
		t.Helper()
		feed(&waE2E.Message{ProtocolMessage: &waE2E.ProtocolMessage{Type: waE2E.ProtocolMessage_MESSAGE_EDIT.Enum(), Key: &waCommon.MessageKey{ID: new("doc")}, EditedMessage: doc(text), TimestampMS: &ts}})
	}
	info.ID = "change"
	edit(200000, "newer")
	info.ID = "doc"
	feed(doc("original"))
	edit(190000, "older")
	info.Sender = b.client.Store.GetJID()
	edit(210000, "wrong author")
	info.Sender = author
	r, err := store.LoadRecord(ctx, b.db, group, "doc")
	check(t, err)
	if r.Content != "newer" || r.Type != "document" || r.Filename != "file.pdf" || r.Info.Timestamp.Unix() != 100 {
		t.Fatal(r)
	}
	edit(220000, "")
	r, err = store.LoadRecord(ctx, b.db, group, "doc")
	check(t, err)
	if r.Content != "" || r.Type != "document" {
		t.Fatal(r)
	}
	info.ID = "encrypted-edit"
	info.Timestamp = time.Unix(240, 0)
	b.network.(*testTransport).inner = doc("latest")
	feed(&waE2E.Message{SecretEncryptedMessage: &waE2E.SecretEncryptedMessage{SecretEncType: waE2E.SecretEncryptedMessage_MESSAGE_EDIT.Enum(), TargetMessageKey: &waCommon.MessageKey{ID: new("doc")}}})
	hits, err = reader.Messages(ctx, store.MessageList{Query: "latest"})
	check(t, err)
	if len(hits) != 1 || hits[0]["id"] != "doc" {
		t.Fatal(hits)
	}
}

func TestObservedActivity(t *testing.T) {
	b, _, _ := fixture(t, false)
	ctx := t.Context()
	group, _ := parseJID("12345@g.us")
	contact, _ := parseJID("15550100001")
	other, _ := parseJID("15550100002")
	makeMessage := func(sender types.JID, id string, at int64, msg *waE2E.Message) {
		t.Helper()
		check(t, b.event(ctx, &events.Message{Info: types.MessageInfo{ID: id, Timestamp: time.Unix(at, 0), MessageSource: types.MessageSource{Chat: group, Sender: sender, IsGroup: true}}, Message: msg}))
	}
	makeMessage(contact, "poll", 100, b.client.BuildPollCreation("Lunch?", []string{"Yes", "No"}, 1))
	key := &waCommon.MessageKey{ID: new("poll")}
	vote := func(sender types.JID, ts int64, choices ...string) {
		t.Helper()
		b.network.(*testTransport).vote = &waE2E.PollVoteMessage{SelectedOptions: whatsmeow.HashPollOptions(choices)}
		makeMessage(sender, fmt.Sprint(ts), ts, &waE2E.Message{PollUpdateMessage: &waE2E.PollUpdateMessage{PollCreationMessageKey: key}})
	}
	vote(contact, 102, "No")
	vote(contact, 101, "Yes")
	b.network.(*testTransport).vote = nil
	makeMessage(other, "unknown", 103, &waE2E.Message{PollUpdateMessage: &waE2E.PollUpdateMessage{PollCreationMessageKey: key}})
	react := func(ts int64, text string) {
		makeMessage(other, "rx"+fmt.Sprint(ts), ts, &waE2E.Message{ReactionMessage: &waE2E.ReactionMessage{Key: key, Text: &text}})
	}
	react(104, "A")
	react(105, "B")
	reader, err := store.OpenReader(config.Config{StoreDir: b.dir})
	check(t, err)
	defer reader.Close()
	stats := func() (map[string]any, map[string]int) {
		t.Helper()
		out, err := reader.MessageContext(ctx, store.ContextInput{Chat: group.String(), ID: "poll"})
		check(t, err)
		return out["poll_results"].(map[string]any), out["reactions"].(map[string]int)
	}
	poll, reactions := stats()
	if poll["known_voters"] != 1 || poll["unknown_votes"] != 1 || poll["counts"].(map[string]int)["No"] != 1 || reactions["B"] != 1 || len(reactions) != 1 {
		t.Fatal(poll, reactions)
	}
	react(106, "")
	vote(contact, 107)
	poll, reactions = stats()
	if poll["known_voters"] != 0 || poll["unknown_votes"] != 1 || len(reactions) != 0 {
		t.Fatal(poll, reactions)
	}
	for _, chat := range []types.JID{contact, group} {
		_, err = b.sent(chat, &waE2E.Message{Conversation: new("test")}, whatsmeow.SendResponse{ID: "same", Timestamp: time.Unix(200, 0)})
		check(t, err)
		for _, kind := range []types.ReceiptType{types.ReceiptTypeDelivered, types.ReceiptTypeRead, types.ReceiptTypePlayed} {
			check(t, b.event(ctx, &events.Receipt{MessageSource: types.MessageSource{Chat: chat, Sender: other}, Type: kind, MessageIDs: []string{"same"}, Timestamp: time.Unix(300, 0)}))
		}
		out, err := reader.MessageContext(ctx, store.ContextInput{Chat: chat.String(), ID: "same"})
		check(t, err)
		for _, k := range []string{"delivered_at", "read_at", "played_at"} {
			if (out["message"].(map[string]any)[k] != nil) != (chat == contact) {
				t.Fatal(chat, k, out)
			}
		}
	}
}

func TestRecoveryAndRevocation(t *testing.T) {
	b, _, _ := fixture(t, false)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	chat, _ := parseJID("15550100001")
	r := &store.Record{Info: types.MessageInfo{ID: "clip", Timestamp: time.Unix(200, 0), MessageSource: types.MessageSource{Chat: chat, Sender: chat}}, Kind: "audio"}
	hash := sha256.Sum256([]byte("test PDF"))
	r.Type, r.Filename, r.Hash, r.Key, r.EncHash, r.DirectPath, r.Length, r.Voice = "audio", "clip.ogg", hash[:], make([]byte, 32), make([]byte, 32), "/expired", 8, true
	check(t, b.live(ctx, r))
	f := b.network.(*testTransport)
	f.retries = make(chan string, 2)
	if _, err := b.download(ctx, r, true); err == nil || !strings.Contains(err.Error(), "skipped") || len(f.retries) != 0 {
		t.Fatal("fast mode contacted phone", err)
	}
	waiter, stop := context.WithCancel(ctx)
	result := make(chan error, 1)
	go func() { result <- b.refreshMedia(waiter, r) }()
	select {
	case <-f.retries:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	stop()
	if err := <-result; !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	other, stopOther := context.WithCancel(ctx)
	stopOther()
	if err := b.refreshMedia(other, r); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if err := b.event(ctx, &events.MediaRetry{ChatID: chat, MessageID: "clip", Error: &events.MediaRetryError{Code: 2}}); !errors.Is(err, whatsmeow.ErrMediaNotAvailableOnPhone) {
		t.Fatal(err)
	}
	b.recoveries.Wait()
	if len(f.retries) != 0 {
		t.Fatal("duplicate recovery receipt")
	}
	reply := &waMmsRetry.MediaRetryNotification{Result: waMmsRetry.MediaRetryNotification_SUCCESS.Enum(), DirectPath: new("/file?signed=true")}
	copy := *r
	check(t, persistRetry(ctx, b.db, &copy, time.Now(), reply, nil))
	check(t, b.live(ctx, r))
	current, err := store.LoadRecord(ctx, b.db, chat, r.Info.ID)
	check(t, err)
	if current.DirectPath != reply.GetDirectPath() {
		t.Fatal("replay undid recovery")
	}
	file, err := b.download(ctx, current, false)
	check(t, err)
	key := store.TranscriptKey{Chat: chat.String(), ID: r.Info.ID, Hash: r.Hash, Model: "model", Language: "auto"}
	check(t, key.Save(ctx, b.dir, "en", "voice"))
	export := filepath.Join(b.outbox, "keep.ogg")
	check(t, os.WriteFile(export, []byte("keep"), 0600))
	check(t, b.live(ctx, &store.Record{Info: r.Info, Kind: "deleted", Content: "[Deleted]"}))
	if _, err = os.Stat(file); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("revoked file left behind", err)
	}
	if data, err := os.ReadFile(export); err != nil || !bytes.Equal(data, []byte("keep")) {
		t.Fatal("outbox changed")
	}
	if err = persistRetry(ctx, b.db, current, time.Now(), reply, nil); err == nil {
		t.Fatal("revived revoked attachment")
	}
	var n int
	check(t, b.db.QueryRow("SELECT count(*) FROM transcripts").Scan(&n))
	if n != 0 {
		t.Fatal("revoked transcript left behind")
	}
}
