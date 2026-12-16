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
	SendMediaRetryReceipt(context.Context, *types.MessageInfo, []byte) error
	SendPeerMessage(context.Context, *waE2E.Message) (whatsmeow.SendResponse, error)
	GetJoinedGroups(context.Context) ([]*types.GroupInfo, error)
	GetGroupInfo(context.Context, types.JID) (*types.GroupInfo, error)
	SendAppState(context.Context, appstate.PatchInfo) error
	DecryptPollVote(context.Context, *events.Message) (*waE2E.PollVoteMessage, error)
	DecryptSecretEncryptedMessage(context.Context, *events.Message) (*waE2E.Message, error)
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
	cacheMu     sync.Mutex
	ctx         context.Context
	cancel      context.CancelFunc
	recoveries  sync.WaitGroup
	lastSync    atomic.Int64
	syncMu      sync.RWMutex
	syncInfo    SyncInfo
}

type SyncInfo struct {
	Preview        *int      `json:"queued,omitempty"`
	Completed      *int      `json:"replayed,omitempty"`
	DisconnectedAt time.Time `json:"disconnectedAt,omitzero"`
	LastHistory    time.Time `json:"lastHistory,omitzero"`
}

func (b *Device) SyncInfo() SyncInfo {
	b.syncMu.RLock()
	s := b.syncInfo
	b.syncMu.RUnlock()
	if ts := b.lastSync.Load(); ts > 0 {
		s.LastHistory = time.Unix(ts, 0).UTC()
	}
	return s
}

var ErrReplaced = errors.New("another copy is running with this linked device; stop it before retrying")
var ErrUnlinked = errors.New("the phone unlinked this device; try again to link it")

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
	var ts int64
	if err = b.db.QueryRowContext(ctx, "SELECT coalesce(max(last_history),0) FROM sync_state").Scan(&ts); err != nil {
		b.db.Close()
		return nil, err
	}
	b.lastSync.Store(ts)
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
	b.ctx, b.cancel = context.WithCancel(ctx)
	return b, nil
}

func (b *Device) Close() error {
	if b.cancel != nil {
		b.cancel()
		b.recoveries.Wait()
	}
	if b.client != nil {
		b.client.Disconnect()
	}
	return errors.Join(b.session.Close(), b.db.Close())
}

func (b *Device) Ready() bool { return b.network.IsConnected() && b.network.IsLoggedIn() }

func (b *Device) Status() bridge.Result {
	s := b.SyncInfo()
	data := bridge.Result{"connected": b.network.IsConnected(), "logged_in": b.network.IsLoggedIn(), "offline_sync_complete": s.Completed != nil}
	if s.Preview != nil {
		data["offline_events_queued"] = *s.Preview
	}
	if s.Completed != nil {
		data["offline_events_replayed"] = *s.Completed
	}
	if !s.LastHistory.IsZero() {
		data["last_history_sync"] = s.LastHistory
	}
	if !s.DisconnectedAt.IsZero() {
		data["disconnected_since"] = s.DisconnectedAt
	}
	return data
}

func (b *Device) Run(ctx context.Context, phone string) error {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	handler := b.client.AddEventHandler(func(evt any) {
		switch evt.(type) {
		case *events.StreamReplaced:
			cancel(ErrReplaced)
			return
		case *events.LoggedOut:
			cancel(ErrUnlinked)
			return
		}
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
		b.syncMu.Lock()
		b.syncInfo = SyncInfo{}
		b.syncMu.Unlock()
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
		b.syncMu.Lock()
		if b.syncInfo.DisconnectedAt.IsZero() {
			b.syncInfo = SyncInfo{DisconnectedAt: time.Now().UTC()}
		}
		b.syncMu.Unlock()
		log.Print("WhatsApp disconnected; waiting for reconnect")
	case *events.OfflineSyncPreview:
		b.syncMu.Lock()
		b.syncInfo.Preview, b.syncInfo.Completed = new(e.Total), nil
		b.syncMu.Unlock()
	case *events.OfflineSyncCompleted:
		b.syncMu.Lock()
		b.syncInfo.Completed = new(e.Count)
		b.syncMu.Unlock()
	case *events.Mute:
		until := e.Action.GetMuteEndTimestamp()
		if !e.Action.GetMuted() {
			until = 0
		} else if until <= 0 {
			until = -1
		}
		return b.chatSetting(ctx, e.JID, e.Timestamp, nil, &until)
	case *events.Archive:
		return b.chatSetting(ctx, e.JID, e.Timestamp, new(e.Action.GetArchived()), nil)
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
		r, err := b.record(ctx, e)
		if err != nil {
			return err
		}
		return b.live(ctx, r)
	case *events.HistorySync:
		return b.history(ctx, e)
	case *events.MediaRetry:
		return b.mediaRetry(ctx, e)
	case *events.Receipt:
		b.notify(e.Chat, bridge.Result{"type": "receipt", "receipt": e.Type, "message_ids": e.MessageIDs})
		jid, err := b.storedChat(ctx, e.Chat)
		if err != nil {
			return err
		}
		if e.Type == types.ReceiptTypeReadSelf || e.Type == types.ReceiptTypePlayedSelf || (e.IsFromMe && (e.Type == types.ReceiptTypeRead || e.Type == types.ReceiptTypePlayed)) {
			return store.MarkRead(ctx, b.db, jid, e.MessageIDs)
		}
		if !e.IsFromMe {
			return store.Delivery(ctx, b.db, jid, e.MessageIDs, e.Type, e.Timestamp)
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
