// Package desktop hosts a linked device for the signed-in desktop user. It
// never starts an MCP session or requires a GUI for the other commands.
package desktop

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log"
	"net"
	"sync"
	"time"

	"github.com/DariuszPorowski/whatsapp-mcp/internal/bridge"
	"github.com/DariuszPorowski/whatsapp-mcp/internal/config"
	"github.com/DariuszPorowski/whatsapp-mcp/internal/store"
	"github.com/DariuszPorowski/whatsapp-mcp/internal/whatsapp"
)

type controller struct {
	cfg        config.Config
	api        *bridge.Server
	index      *store.Reader
	quit       context.CancelFunc
	retry      chan struct{}
	key        string
	startup    loginItem
	startupErr error
	startupMu  sync.Mutex
	reviewMu   sync.Mutex
	reviewID   string
	review     store.Review
	installMu  sync.Mutex

	mu            sync.RWMutex
	actions       sync.WaitGroup
	device        *whatsapp.Device
	qr            []byte
	failure       string
	failureStatus string
	linked        bool
}

func Run(ctx context.Context, cfg config.Config, login, install bool) error {
	if err := prepareSession(install); err != nil {
		return err
	}
	api, err := bridge.Listen(cfg)
	if err != nil {
		if _, ok := errors.AsType[*net.OpError](err); !ok {
			return err
		}
		// Reopening the launcher must never start a second linked device.
		client := bridge.NewClient(cfg)
		defer client.Close()
		probe, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		if _, openErr := client.Call(probe, "open-desktop", bridge.Request{}); openErr != nil {
			return fmt.Errorf("%w. If the terminal bridge is running, stop it before opening desktop mode", err)
		}
		return nil
	}
	defer api.Close()
	if err = api.Workspace.RecoverSending(ctx); err != nil {
		return err
	}
	index, err := store.OpenReader(cfg)
	if err != nil {
		return err
	}
	defer index.Close()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	c := &controller{cfg: cfg, api: api, index: index, quit: cancel, retry: make(chan struct{}, 1), key: rand.Text() + rand.Text()}
	c.startup, c.startupErr = currentLoginItem()
	api.EnableDesktop(c.panel(), func() error { return c.open("") })
	stopped := make(chan error, 1)
	go func() {
		err := api.Serve(ctx, c)
		cancel()
		stopped <- err
	}()
	done := make(chan struct{})
	go func() {
		defer close(done)
		c.connect(ctx, login)
	}()
	err = c.runUI(ctx, login)
	cancel()
	serverErr := <-stopped
	<-done
	if err != nil {
		return err
	}
	if !errors.Is(serverErr, context.Canceled) {
		return serverErr
	}
	return nil
}

func (c *controller) connect(ctx context.Context, login bool) {
	for ctx.Err() == nil {
		d, err := whatsapp.Open(ctx, c.cfg, c.api.Notify)
		if err == nil {
			d.PairingCode = func(png []byte) {
				c.mu.Lock()
				c.qr = png
				c.mu.Unlock()
				if login && len(png) > 0 {
					login = false
					c.show("")
				}
			}
			c.mu.Lock()
			c.device = d
			c.mu.Unlock()
			err = d.Run(ctx, "")
		}
		c.mu.Lock()
		c.device = nil
		c.qr = nil
		if err != nil && ctx.Err() == nil {
			c.failure = err.Error()
			switch {
			case errors.Is(err, whatsapp.ErrReplaced):
				c.failureStatus = "Another copy is running"
			case errors.Is(err, whatsapp.ErrUnlinked):
				c.failureStatus = "Link your phone"
			default:
				c.failureStatus = "Needs attention"
			}
		}
		c.mu.Unlock()
		if d != nil {
			// Unpublish first, then drain requests without blocking the tray.
			c.actions.Wait()
			if closeErr := d.Close(); closeErr != nil {
				log.Printf("Close device: %v", closeErr)
			}
		}
		if ctx.Err() != nil {
			return
		}
		if login {
			login = false
			c.show("")
		}
		select {
		case <-ctx.Done():
			return
		case <-c.retry:
			c.mu.Lock()
			c.failure = ""
			c.failureStatus = ""
			c.linked = false
			c.mu.Unlock()
		}
	}
}

func (c *controller) Ready() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.device != nil && c.device.Ready()
}

func (c *controller) Status() bridge.Result {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.device != nil {
		return c.device.Status()
	}
	result := bridge.Result{"connected": false, "logged_in": false, "offline_sync_complete": false}
	if c.failureStatus != "" {
		result["connection_state"] = c.failureStatus
	}
	return result
}

func (c *controller) Action(ctx context.Context, op string, q bridge.Request) (bridge.Result, error) {
	c.mu.RLock()
	d := c.device
	if d == nil || !d.Ready() {
		c.mu.RUnlock()
		return nil, errors.New("WhatsApp disconnected")
	}
	c.actions.Add(1)
	c.mu.RUnlock()
	defer c.actions.Done()
	return d.Action(ctx, op, q)
}

type state struct {
	Status           string            `json:"status"`
	QR               []byte            `json:"qr,omitempty"`
	Failure          string            `json:"failure,omitempty"`
	Login            loginState        `json:"login"`
	LoginError       string            `json:"loginError,omitempty"`
	HistoryAvailable *bool             `json:"historyAvailable,omitempty"`
	HistoryError     string            `json:"historyError,omitempty"`
	ReadOnly         bool              `json:"readOnly"`
	Sync             whatsapp.SyncInfo `json:"sync"`
	Due              int               `json:"due"`
	Drafts           int               `json:"drafts"`
}

func (c *controller) snapshot() state {
	c.mu.Lock()
	defer c.mu.Unlock()
	s := state{Status: "Connecting", ReadOnly: c.cfg.ReadOnly}
	if c.device != nil {
		s.Sync = c.device.SyncInfo()
	}
	switch {
	case c.failure != "":
		s.Status, s.Failure = "Needs attention", c.failure
		if c.failureStatus != "" {
			s.Status = c.failureStatus
		}
	case len(c.qr) > 0:
		s.Status, s.QR = "Link your phone", c.qr
	case c.device != nil && c.device.Ready():
		c.linked = true
		s.Status = "Connected"
	case c.linked || !s.Sync.DisconnectedAt.IsZero():
		s.Status = "Reconnecting"
	}
	return s
}

func (c *controller) retryPairing() error {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.failure == "" {
		return errors.New("the bridge is already running")
	}
	select {
	case c.retry <- struct{}{}:
		return nil
	default:
		return errors.New("already retrying")
	}
}

func (c *controller) open(query string) error {
	return openBrowser("http://" + c.api.Addr() + "/desktop/" + query + "#" + c.key)
}

func (c *controller) show(query string) {
	if err := c.open(query); err != nil {
		Alert(err)
	}
}
