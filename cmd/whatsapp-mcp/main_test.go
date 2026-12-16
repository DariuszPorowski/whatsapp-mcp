package main

import (
	"bytes"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCommandDispatch(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "not-created")
	t.Setenv("WHATSAPP_STORE_DIR", dir)
	var help bytes.Buffer
	if err := run(t.Context(), []string{"--help"}, &help); err != nil || !strings.Contains(help.String(), "export CHAT_JID") {
		t.Fatalf("help: %q, %v", help.String(), err)
	}
	for _, args := range [][]string{{"unknown"}, {"serve", "extra"}, {"bridge", "extra"}, {"export"}, {"export", "a", "b"}, {"-export", "12345"}} {
		if err := run(t.Context(), args, io.Discard); err == nil {
			t.Errorf("unexpectedly accepted %v", args)
		}
	}
	if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("help or an invalid command touched the store")
	}
}

func TestBusyBridgeDoesNotOpenDevice(t *testing.T) {
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	_, port, err := net.SplitHostPort(listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(t.TempDir(), "device")
	t.Setenv("WHATSAPP_STORE_DIR", dir)
	t.Setenv("WHATSAPP_BRIDGE_PORT", port)
	for _, name := range []string{"WHATSAPP_OUTBOX", "WHATSAPP_READ_ONLY", "WHATSAPP_ADMIN", "WHATSAPP_ALLOWED_CHATS"} {
		t.Setenv(name, "")
	}
	err = run(t.Context(), []string{"bridge", "-phone", "15550100001"}, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "port unavailable") {
		t.Fatalf("expected busy port, got %v", err)
	}
	if _, err = os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("second bridge opened a store")
	}
}
