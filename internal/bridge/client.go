package bridge

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/DariuszPorowski/whatsapp-mcp/internal/config"
)

type Client struct {
	store, bridgeURL string
	profile          string
	http             *http.Client
}

func NewClient(cfg config.Config) *Client {
	return &Client{store: cfg.StoreDir, profile: cfg.Profile, bridgeURL: "http://" + cfg.BridgeAddr + "/api/",
		http: &http.Client{Timeout: 95 * time.Second, Transport: &http.Transport{
			DialContext: (&net.Dialer{Timeout: 4 * time.Second}).DialContext, IdleConnTimeout: 60 * time.Second,
		}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
}

func (a *Client) Close() { a.http.CloseIdleConnections() }

func (a *Client) Call(ctx context.Context, endpoint string, q Request) (Result, error) {
	token, err := os.ReadFile(filepath.Join(a.store, "bridge.token"))
	if err != nil {
		return nil, fmt.Errorf("cannot read bridge token; start the bridge and check WHATSAPP_STORE_DIR: %w", err)
	}
	method := http.MethodPost
	var body io.Reader
	if endpoint == "status" {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		method = http.MethodGet
	} else {
		data, err := json.Marshal(q)
		if err != nil {
			return nil, err
		}
		body = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, a.bridgeURL+endpoint, body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(token)))
	req.Header.Set("Content-Type", "application/json")
	if a.profile != "" {
		req.Header.Set("X-WhatsApp-Profile", a.profile)
	}
	resp, err := a.http.Do(req)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return nil, errors.New("bridge timeout; check message history before retrying an outgoing action")
		}
		return nil, fmt.Errorf("cannot reach bridge; check WHATSAPP_BRIDGE_PORT: %w", err)
	}
	defer resp.Body.Close()
	var data Result
	decoder := json.NewDecoder(io.LimitReader(resp.Body, 8<<20))
	if err = decoder.Decode(&data); err != nil {
		return nil, fmt.Errorf("invalid response from bridge (HTTP %d); check its port: %w", resp.StatusCode, err)
	}
	success, ok := data["success"].(bool)
	if !ok {
		return nil, errors.New("invalid bridge response: missing success flag")
	}
	if !success || resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("bridge HTTP %d: %v", resp.StatusCode, data["message"])
	}
	return data, nil
}
