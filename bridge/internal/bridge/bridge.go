package bridge

import (
	"cmp"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/mdp/qrterminal/v3"
	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/store/sqlstore"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"golang.org/x/time/rate"
	"rsc.io/qr"
)

type transport interface {
	IsConnected() bool
	IsLoggedIn() bool
	SendMessage(context.Context, types.JID, *waE2E.Message, ...whatsmeow.SendRequestExtra) (whatsmeow.SendResponse, error)
	Upload(context.Context, []byte, whatsmeow.MediaType) (whatsmeow.UploadResponse, error)
	DownloadToFile(context.Context, whatsmeow.DownloadableMessage, whatsmeow.File) error
}

type bridge struct {
	client             *whatsmeow.Client
	network            transport
	db                 *sql.DB
	dir, outbox, token string
	readOnly           bool
	admin              bool
	allowed            map[types.JID]bool
	limiter            *rate.Limiter
	retries            sync.Map
	subscribers        sync.Map
	lastSync           atomic.Int64
	caughtUp           atomic.Bool
}

func randomToken() string {
	var buf [32]byte
	rand.Read(buf[:])
	return hex.EncodeToString(buf[:])
}

func newBridge() (*bridge, error) {
	dir, err := filepath.Abs(cmp.Or(os.Getenv("WHATSAPP_STORE_DIR"), "store"))
	if err != nil {
		return nil, err
	}
	outbox, err := filepath.Abs(cmp.Or(os.Getenv("WHATSAPP_OUTBOX"), filepath.Join(dir, "outbox")))
	if err != nil {
		return nil, err
	}
	readOnly, err := strconv.ParseBool(cmp.Or(os.Getenv("WHATSAPP_READ_ONLY"), "false"))
	if err != nil {
		return nil, fmt.Errorf("WHATSAPP_READ_ONLY: %w", err)
	}
	b := &bridge{dir: dir, outbox: outbox, readOnly: readOnly, limiter: rate.NewLimiter(rate.Every(2*time.Second), 10)}
	b.admin, err = strconv.ParseBool(cmp.Or(os.Getenv("WHATSAPP_ADMIN"), "false"))
	if err != nil {
		return nil, fmt.Errorf("WHATSAPP_ADMIN: %w", err)
	}
	if list := os.Getenv("WHATSAPP_ALLOWED_CHATS"); list != "" {
		b.allowed = make(map[types.JID]bool)
		for _, v := range strings.Split(list, ",") {
			id, err := parseJID(v)
			if err != nil {
				return nil, fmt.Errorf("WHATSAPP_ALLOWED_CHATS: %w", err)
			}
			b.allowed[id] = true
		}
	}
	for _, path := range []string{dir, filepath.Join(dir, "downloads"), outbox} {
		if err = os.MkdirAll(path, 0700); err != nil {
			return nil, err
		}
	}
	if err = os.Chmod(dir, 0700); err != nil {
		return nil, err
	}
	if err = os.Chmod(filepath.Join(dir, "downloads"), 0700); err != nil {
		return nil, err
	}
	realOutbox, err := filepath.EvalSymlinks(outbox)
	if err != nil {
		return nil, err
	}
	realDir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return nil, err
	}
	if rel, err := filepath.Rel(realOutbox, realDir); err == nil && filepath.IsLocal(rel) {
		return nil, errors.New("outbox resolves to the private store or an ancestor")
	}
	b.outbox = realOutbox
	tokenPath := filepath.Join(dir, "bridge.token")
	data, err := os.ReadFile(tokenPath)
	if errors.Is(err, os.ErrNotExist) {
		data = []byte(randomToken())
		err = os.WriteFile(tokenPath, data, 0600)
	}
	if err != nil {
		return nil, err
	}
	if err = os.Chmod(tokenPath, 0600); err != nil {
		return nil, err
	}
	b.token = strings.TrimSpace(string(data))
	if len(b.token) < 32 {
		return nil, errors.New("invalid bridge.token; remove it and restart")
	}
	return b, nil
}

func Run(ctx context.Context, phone string) error {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	port, err := strconv.ParseUint(cmp.Or(os.Getenv("WHATSAPP_BRIDGE_PORT"), "8080"), 10, 16)
	if err != nil || port == 0 {
		return errors.New("WHATSAPP_BRIDGE_PORT must be 1..65535")
	}
	listener, err := net.Listen("tcp4", fmt.Sprintf("127.0.0.1:%d", port))
	if err != nil {
		return fmt.Errorf("bridge port unavailable (already running?): %w", err)
	}
	defer listener.Close()
	b, err := newBridge()
	if err != nil {
		return err
	}
	b.db, err = openDB(filepath.Join(b.dir, "messages.db"))
	if err != nil {
		return err
	}
	defer b.db.Close()
	if err = transaction(ctx, b.db, migrate); err != nil {
		return fmt.Errorf("migrate messages: %w", err)
	}
	session, err := openDB(filepath.Join(b.dir, "whatsapp.db"))
	if err != nil {
		return err
	}
	defer session.Close()
	container := sqlstore.NewWithDB(session, "sqlite3", nil)
	if err = container.Upgrade(ctx); err != nil {
		return fmt.Errorf("upgrade device store: %w", err)
	}
	device, err := container.GetFirstDevice(ctx)
	if err != nil {
		return err
	}
	b.client = whatsmeow.NewClient(device, nil)
	b.network = b.client
	defer b.client.Disconnect()
	b.client.AddEventHandler(func(evt any) {
		if d, ok := evt.(events.PermanentDisconnect); ok {
			cancel(fmt.Errorf("WhatsApp disconnected: %s; check Linked Devices and restart the bridge", d.PermanentDisconnectDescription()))
			return
		}
		if err := b.event(ctx, evt); err != nil && ctx.Err() == nil {
			log.Printf("Handling %T: %v", evt, err)
		}
	})
	server := &http.Server{Handler: b.handler(), ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 15 * time.Second,
		WriteTimeout: 100 * time.Second, IdleTimeout: 60 * time.Second, BaseContext: func(net.Listener) context.Context { return ctx }}
	go func() {
		if err := server.Serve(listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
			cancel(err)
		}
	}()
	defer func() {
		shutdown, stop := context.WithTimeout(context.Background(), 5*time.Second)
		defer stop()
		if err := server.Shutdown(shutdown); err != nil {
			log.Printf("Bridge shutdown: %v", err)
		}
	}()
	log.Printf("Local bridge on %s", listener.Addr())
	err = b.connect(ctx, phone)
	if err == nil {
		<-ctx.Done()
	}
	if cause := context.Cause(ctx); cause != nil {
		if errors.Is(cause, context.Canceled) {
			return nil
		}
		return cause
	}
	return err
}

func (b *bridge) connect(ctx context.Context, phone string) error {
	if b.client.Store.ID != nil {
		return b.client.ConnectContext(ctx)
	}
	codes, err := b.client.GetQRChannel(ctx)
	if err != nil {
		return err
	}
	if err = b.client.ConnectContext(ctx); err != nil {
		return err
	}
	qrPath := filepath.Join(b.dir, "qr.png")
	defer os.Remove(qrPath)
	requested := false
	for item := range codes {
		switch item.Event {
		case "code":
			if phone != "" {
				if requested {
					continue
				}
				code, err := b.client.PairPhone(ctx, phone, true, whatsmeow.PairClientChrome, "Chrome (Windows)")
				if err != nil {
					return err
				}
				fmt.Fprintln(os.Stderr, "Enter this code under Linked Devices:", code)
				requested = true
			} else {
				q, err := qr.Encode(item.Code, qr.L)
				if err != nil {
					return err
				}
				if err = os.WriteFile(qrPath, q.PNG(), 0600); err != nil {
					return err
				}
				fmt.Fprintln(os.Stderr, "Scan in WhatsApp > Linked Devices. Private QR also in", qrPath)
				qrterminal.GenerateHalfBlock(item.Code, qrterminal.L, os.Stderr)
			}
		case "success":
			return nil
		case "error":
			return fmt.Errorf("pairing failed: %w", item.Error)
		default:
			return fmt.Errorf("pairing stopped (%s); restart to request a new code", item.Event)
		}
	}
	return errors.New("pairing ended without authentication")
}

func (b *bridge) event(ctx context.Context, evt any) error {
	switch e := evt.(type) {
	case *events.Connected:
		log.Print("WhatsApp connected")
		go func() {
			ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
			defer cancel()
			groups, err := b.client.GetJoinedGroups(ctx)
			if err == nil {
				err = transaction(ctx, b.db, func(tx *sql.Tx) error {
					for _, group := range groups {
						if err := saveChat(tx, group.JID.String(), group.Name, time.Time{}); err != nil {
							return err
						}
					}
					return nil
				})
			}
			if err != nil && ctx.Err() == nil {
				log.Printf("Refresh group names: %v", err)
			}
		}()
		return b.syncContacts(ctx)
	case *events.Disconnected:
		b.caughtUp.Store(false)
		log.Print("WhatsApp disconnected; waiting for reconnect")
	case *events.OfflineSyncCompleted:
		b.caughtUp.Store(true)
	case *events.AppStateSyncComplete:
		return b.syncContacts(ctx)
	case *events.Contact:
		if e.FromFullSync {
			return nil
		}
		info, err := b.client.Store.Contacts.GetContact(ctx, e.JID)
		if err != nil {
			return err
		}
		return transaction(ctx, b.db, func(tx *sql.Tx) error { return b.contact(ctx, tx, e.JID, info) })
	case *events.GroupInfo:
		for kind, ids := range map[string][]types.JID{"join": e.Join, "leave": e.Leave} {
			for _, user := range ids {
				b.notify(e.JID, result{"type": kind, "participant": user.ToNonAD().String()})
			}
		}
		if e.Name != nil {
			return transaction(ctx, b.db, func(tx *sql.Tx) error { return saveChat(tx, e.JID.String(), e.Name.Name, time.Time{}) })
		}
	case *events.Message:
		if e.Message.GetEncReactionMessage() != nil {
			reaction, err := b.client.DecryptReaction(ctx, e)
			if err != nil {
				return err
			}
			copy := *e
			copy.Message = &waE2E.Message{ReactionMessage: reaction}
			e = &copy
		}
		return b.live(ctx, extract(e))
	case *events.HistorySync:
		return b.history(ctx, e)
	case *events.MediaRetry:
		id, err := b.resolve(ctx, e.ChatID, types.EmptyJID)
		if err != nil {
			return err
		}
		if ch, ok := b.retries.Load(retryKey{id.String(), e.MessageID}); ok {
			select {
			case ch.(chan *events.MediaRetry) <- e:
			default:
			}
		}
	case *events.Receipt:
		b.notify(e.Chat, result{"type": "receipt", "receipt": e.Type, "message_ids": e.MessageIDs})
		if e.Type == types.ReceiptTypeReadSelf || (e.Type == types.ReceiptTypeRead && e.IsFromMe) {
			jid, err := b.resolve(ctx, e.Chat, types.EmptyJID)
			if err != nil {
				return err
			}
			return b.markLocal(ctx, jid, e.MessageIDs)
		}
	case *events.MarkChatAsRead:
		if e.Action.GetRead() {
			jid, err := b.resolve(ctx, e.JID, types.EmptyJID)
			if err != nil {
				return err
			}
			until := e.Timestamp
			if ts := e.Action.GetMessageRange().GetLastMessageTimestamp(); ts > 0 {
				until = time.Unix(ts, 0)
			}
			_, err = b.db.ExecContext(ctx, "UPDATE messages SET is_read=1 WHERE chat_jid=? AND is_from_me=0 AND is_read=0 AND timestamp<=?", jid.String(), until.UTC().Format(timeLayout))
			return err
		}
	}
	return nil
}

func (b *bridge) markLocal(ctx context.Context, jid types.JID, ids []string) error {
	return transaction(ctx, b.db, func(tx *sql.Tx) error {
		for _, id := range ids {
			if _, err := tx.Exec("UPDATE messages SET is_read=1 WHERE chat_jid=? AND id=?", jid.String(), id); err != nil {
				return err
			}
		}
		return nil
	})
}
