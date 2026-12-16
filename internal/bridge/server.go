package bridge

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"golang.org/x/time/rate"

	"github.com/DariuszPorowski/whatsapp-mcp/internal/config"
	"github.com/DariuszPorowski/whatsapp-mcp/internal/store"
)

type Service interface {
	Ready() bool
	Status() Result
	Action(context.Context, string, Request) (Result, error)
}

type Server struct {
	cfg         config.Config
	listener    net.Listener
	lock        *os.File
	token       string
	limiter     *rate.Limiter
	subscribers sync.Map
	events      *sql.DB
	Workspace   *store.Workspace
	panel       http.Handler
	openPanel   func() error
}

// EnableDesktop is called before Serve, only by the graphical launcher.
func (b *Server) EnableDesktop(panel http.Handler, open func() error) {
	b.panel, b.openPanel = panel, open
}

// Reserve the port before opening a session, so a second launch cannot disturb it.
func Listen(cfg config.Config) (*Server, error) {
	listener, err := net.Listen("tcp4", cfg.BridgeAddr)
	if err != nil {
		return nil, fmt.Errorf("bridge port unavailable (already running?): %w", err)
	}
	lock, err := lockStore(cfg.StoreDir)
	if err != nil {
		listener.Close()
		return nil, err
	}
	token, err := privateToken(cfg.StoreDir)
	if err != nil {
		lock.Close()
		listener.Close()
		return nil, err
	}
	b := &Server{cfg: cfg, listener: listener, lock: lock, token: token, limiter: rate.NewLimiter(rate.Every(2*time.Second), 10)}
	b.Workspace, err = store.OpenWorkspace(cfg.StoreDir)
	if err != nil {
		b.Close()
		return nil, err
	}
	if cfg.EventReplay {
		b.events, err = store.OpenDB(filepath.Join(cfg.StoreDir, "events.db"))
		if err == nil {
			_, err = b.events.Exec(`CREATE TABLE IF NOT EXISTS events(seq INTEGER PRIMARY KEY AUTOINCREMENT, chat TEXT NOT NULL, data BLOB NOT NULL);
				CREATE TRIGGER IF NOT EXISTS trim_events AFTER INSERT ON events BEGIN
					DELETE FROM events WHERE seq<=new.seq-512;
				END;`)
		}
		if err != nil {
			b.Close()
			return nil, fmt.Errorf("open event replay log: %w", err)
		}
	}
	return b, nil
}

func lockStore(dir string) (*os.File, error) {
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	if err := os.Chmod(dir, 0700); err != nil {
		return nil, err
	}
	// Keep the inode in place. Closing the handle (including on crash) releases the lock.
	f, err := os.OpenFile(filepath.Join(dir, "bridge.lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	if err = lockFile(f); err != nil {
		f.Close()
		return nil, fmt.Errorf("cannot lock device store; another copy may be running. Use a separate WHATSAPP_STORE_DIR and WHATSAPP_BRIDGE_PORT for each account: %w", err)
	}
	return f, nil
}

func privateToken(dir string) (string, error) {
	path := filepath.Join(dir, "bridge.token")
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		data = []byte(rand.Text() + rand.Text())
		err = os.WriteFile(path, data, 0600)
	}
	if err != nil {
		return "", err
	}
	if err = os.Chmod(path, 0600); err != nil {
		return "", err
	}
	token := strings.TrimSpace(string(data))
	if len(token) < 32 {
		return "", errors.New("invalid bridge.token; remove it and restart")
	}
	return token, nil
}

func (b *Server) Close() error {
	err := b.listener.Close()
	if errors.Is(err, net.ErrClosed) {
		err = nil
	}
	if b.events != nil {
		err = errors.Join(err, b.events.Close())
	}
	if b.Workspace != nil {
		err = errors.Join(err, b.Workspace.Close())
	}
	return errors.Join(err, b.lock.Close())
}

func (b *Server) SendApproved(ctx context.Context, device Service, q Request) (Result, error) {
	if b.cfg.ReadOnly || q.ApprovedSequence == nil {
		return nil, errors.New("approved sending unavailable")
	}
	if !device.Ready() {
		return nil, errors.New("WhatsApp disconnected")
	}
	if !b.limiter.Allow() {
		return nil, errors.New("too many outgoing actions")
	}
	return device.Action(ctx, "send", q)
}

func (b *Server) Addr() string { return b.listener.Addr().String() }

func (b *Server) Serve(ctx context.Context, device Service) error {
	server := &http.Server{Handler: b.Handler(device), ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 15 * time.Second,
		WriteTimeout: 100 * time.Second, IdleTimeout: 60 * time.Second, BaseContext: func(net.Listener) context.Context { return ctx }}
	stop := context.AfterFunc(ctx, func() { b.listener.Close() })
	defer stop()
	log.Printf("Local bridge on %s", b.Addr())
	err := server.Serve(b.listener)
	shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if shutdownErr := server.Shutdown(shutdown); shutdownErr != nil {
		return shutdownErr
	}
	if ctx.Err() != nil && errors.Is(err, net.ErrClosed) {
		return ctx.Err()
	}
	return err
}
