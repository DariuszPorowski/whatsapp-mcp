package whatsapp

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/mdp/qrterminal/v3"
	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/appstate"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/store/sqlstore"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"rsc.io/qr"

	"github.com/DariuszPorowski/whatsapp-mcp/internal/bridge"
	"github.com/DariuszPorowski/whatsapp-mcp/internal/config"
	"github.com/DariuszPorowski/whatsapp-mcp/internal/media"
	"github.com/DariuszPorowski/whatsapp-mcp/internal/store"
)

type transport interface {
	IsConnected() bool
	IsLoggedIn() bool
	SendMessage(context.Context, types.JID, *waE2E.Message, ...whatsmeow.SendRequestExtra) (whatsmeow.SendResponse, error)
	Upload(context.Context, []byte, whatsmeow.MediaType) (whatsmeow.UploadResponse, error)
	DownloadToFile(context.Context, whatsmeow.DownloadableMessage, whatsmeow.File) error
}

type Device struct {
	client      *whatsmeow.Client
	network     transport
	db, session *sql.DB
	dir, outbox string
	allowed     map[string]bool
	notify      func(types.JID, bridge.Result)
	// PairingCode replaces terminal and file output for interactive desktop pairing.
	// A nil image clears the last code when pairing ends.
	PairingCode func([]byte)
	retries     sync.Map
	lastSync    atomic.Int64
	caughtUp    atomic.Bool
}

func Open(ctx context.Context, cfg config.Config, notify func(types.JID, bridge.Result)) (*Device, error) {
	outbox, err := media.PrepareDirs(cfg.StoreDir, cfg.Outbox)
	if err != nil {
		return nil, err
	}
	b := &Device{dir: cfg.StoreDir, outbox: outbox, allowed: cfg.Allowed, notify: notify}
	b.db, err = store.OpenDB(filepath.Join(b.dir, "messages.db"))
	if err != nil {
		return nil, err
	}
	if err = store.Transaction(ctx, b.db, store.Initialize); err != nil {
		b.db.Close()
		return nil, fmt.Errorf("initialize message index: %w", err)
	}
	b.session, err = store.OpenDB(filepath.Join(b.dir, "whatsapp.db"))
	if err != nil {
		b.db.Close()
		return nil, err
	}
	container := sqlstore.NewWithDB(b.session, "sqlite3", nil)
	if err = container.Upgrade(ctx); err != nil {
		b.Close()
		return nil, fmt.Errorf("upgrade device store: %w", err)
	}
	device, err := container.GetFirstDevice(ctx)
	if err != nil {
		b.Close()
		return nil, err
	}
	b.client = whatsmeow.NewClient(device, nil)
	b.network = b.client
	return b, nil
}

func (b *Device) Close() error {
	if b.client != nil {
		b.client.Disconnect()
	}
	return errors.Join(b.session.Close(), b.db.Close())
}

func (b *Device) Ready() bool { return b.network.IsConnected() && b.network.IsLoggedIn() }

func (b *Device) Status() bridge.Result {
	data := bridge.Result{"connected": b.network.IsConnected(), "logged_in": b.network.IsLoggedIn(), "offline_sync_complete": b.caughtUp.Load()}
	if ts := b.lastSync.Load(); ts > 0 {
		data["last_history_sync"] = time.Unix(ts, 0).UTC()
	}
	return data
}

func (b *Device) Run(ctx context.Context, phone string) error {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	handler := b.client.AddEventHandler(func(evt any) {
		if d, ok := evt.(events.PermanentDisconnect); ok {
			cancel(fmt.Errorf("WhatsApp disconnected: %s; check Linked Devices and restart the bridge", d.PermanentDisconnectDescription()))
			return
		}
		if err := b.event(ctx, evt); err != nil && ctx.Err() == nil {
			log.Printf("Handling %T: %v", evt, err)
		}
	})
	defer b.client.RemoveEventHandler(handler)
	if err := b.connect(ctx, phone); err != nil && ctx.Err() == nil {
		return err
	}
	<-ctx.Done()
	return context.Cause(ctx)
}

func (b *Device) connect(ctx context.Context, phone string) error {
	if b.client.Store.ID != nil {
		// A desktop login can precede the network coming online.
		b.client.InitialAutoReconnect = b.PairingCode != nil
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
	if b.PairingCode != nil {
		defer b.PairingCode(nil)
	} else {
		defer os.Remove(qrPath)
	}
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
				if b.PairingCode != nil {
					b.PairingCode(q.PNG())
					continue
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

func (b *Device) event(ctx context.Context, evt any) error {
	switch e := evt.(type) {
	case *events.Connected:
		log.Print("WhatsApp connected")
		go func() {
			ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
			defer cancel()
			groups, err := b.client.GetJoinedGroups(ctx)
			if err == nil {
				err = store.Transaction(ctx, b.db, func(tx *sql.Tx) error {
					for _, group := range groups {
						if err := store.SaveChat(tx, group.JID.String(), group.Name, time.Time{}); err != nil {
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
		if e.Name == appstate.WAPatchCriticalUnblockLow {
			return b.syncContacts(ctx)
		}
	case *events.Contact:
		if e.FromFullSync {
			return nil
		}
		info, err := b.client.Store.Contacts.GetContact(ctx, e.JID)
		if err != nil {
			return err
		}
		return store.Transaction(ctx, b.db, func(tx *sql.Tx) error { return b.contact(ctx, tx, e.JID, info) })
	case *events.GroupInfo:
		for kind, ids := range map[string][]types.JID{"join": e.Join, "leave": e.Leave} {
			for _, user := range ids {
				b.notify(e.JID, bridge.Result{"type": kind, "participant": user.ToNonAD().String()})
			}
		}
		if e.Name != nil {
			return store.Transaction(ctx, b.db, func(tx *sql.Tx) error { return store.SaveChat(tx, e.JID.String(), e.Name.Name, time.Time{}) })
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
		b.notify(e.Chat, bridge.Result{"type": "receipt", "receipt": e.Type, "message_ids": e.MessageIDs})
		if e.Type == types.ReceiptTypeReadSelf || (e.Type == types.ReceiptTypeRead && e.IsFromMe) {
			jid, err := b.resolve(ctx, e.Chat, types.EmptyJID)
			if err != nil {
				return err
			}
			return store.MarkRead(ctx, b.db, jid, e.MessageIDs)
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
			return store.MarkReadThrough(ctx, b.db, jid, until)
		}
	}
	return nil
}
