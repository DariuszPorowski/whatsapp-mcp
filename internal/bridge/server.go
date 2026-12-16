package bridge

import (
	"context"
	"crypto/rand"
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
)

type Service interface {
	Ready() bool
	Status() Result
	Action(context.Context, string, Request) (Result, error)
}

type Server struct {
	cfg         config.Config
	listener    net.Listener
	token       string
	limiter     *rate.Limiter
	subscribers sync.Map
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
	token, err := privateToken(cfg.StoreDir)
	if err != nil {
		listener.Close()
		return nil, err
	}
	return &Server{cfg: cfg, listener: listener, token: token, limiter: rate.NewLimiter(rate.Every(2*time.Second), 10)}, nil
}

func privateToken(dir string) (string, error) {
	if err := os.MkdirAll(dir, 0700); err != nil {
		return "", err
	}
	if err := os.Chmod(dir, 0700); err != nil {
		return "", err
	}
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

func (b *Server) Close() error { return b.listener.Close() }

func (b *Server) Addr() string { return b.listener.Addr().String() }

func (b *Server) Serve(ctx context.Context, device Service) error {
	server := &http.Server{Handler: b.Handler(device), ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 15 * time.Second,
		WriteTimeout: 100 * time.Second, IdleTimeout: 60 * time.Second, BaseContext: func(net.Listener) context.Context { return ctx }}
	stop := context.AfterFunc(ctx, func() { b.Close() })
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
