package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"os/signal"
	"runtime"
	"syscall"

	"golang.org/x/sync/errgroup"

	"github.com/DariuszPorowski/whatsapp-mcp/internal/bridge"
	"github.com/DariuszPorowski/whatsapp-mcp/internal/config"
	"github.com/DariuszPorowski/whatsapp-mcp/internal/desktop"
	"github.com/DariuszPorowski/whatsapp-mcp/internal/mcp"
	"github.com/DariuszPorowski/whatsapp-mcp/internal/store"
	"github.com/DariuszPorowski/whatsapp-mcp/internal/whatsapp"
)

const usage = `Usage: whatsapp-mcp [command]

  desktop               Run the bridge with desktop controls
  serve                 Run the MCP server (default: stdio)
  bridge [-phone NUMBER] Link a device and keep WhatsApp in sync
  export CHAT_JID       Write one chat to stdout as JSON Lines
  backup                Save a verified copy of the local message index
  restore FILE          Restore an index into an empty WHATSAPP_STORE_DIR
  --version             Print the build version

Run desktop or bridge once, then start an MCP client. Use WHATSAPP_STORE_DIR
to select the same store for all commands.`

func main() {
	log.SetFlags(0)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	args := os.Args[1:]
	if len(args) == 0 && desktop.GraphicalLaunch() {
		args = []string{"desktop"}
	}
	gui := len(args) > 0 && args[0] == "desktop"
	if gui {
		desktop.Prepare()
	}
	if err := run(ctx, args, os.Stdout); err != nil && !errors.Is(err, context.Canceled) && !errors.Is(err, flag.ErrHelp) {
		if gui {
			desktop.Alert(err)
		}
		log.Fatal(err)
	}
}

func run(ctx context.Context, args []string, out io.Writer) error {
	command := "serve"
	if len(args) > 0 {
		command, args = args[0], args[1:]
	}
	switch command {
	case "--version":
		_, err := fmt.Fprintln(out, "whatsapp-mcp", mcp.Version)
		return err
	case "help", "-h", "--help":
		_, err := fmt.Fprintln(out, usage)
		return err
	case "desktop", "bridge", "serve", "export", "backup", "restore":
	default:
		return fmt.Errorf("unknown command %q\n%s", command, usage)
	}
	flags := flag.NewFlagSet("whatsapp-mcp "+command, flag.ContinueOnError)
	flags.Usage = func() { fmt.Fprintln(flags.Output(), usage) }
	var phone string
	var login, install bool
	if command == "bridge" {
		flags.StringVar(&phone, "phone", "", "pair using the phone number with country code instead of QR")
	} else if command == "desktop" {
		flags.BoolVar(&login, "login", false, "start at sign-in without opening the panel when linked")
		if runtime.GOOS == "linux" {
			flags.BoolVar(&install, "install", false, "add WhatsApp MCP to your applications menu")
		}
		flags.Usage = func() { fmt.Fprintln(flags.Output(), usage); flags.PrintDefaults() }
	}
	if err := flags.Parse(args); err != nil {
		return err
	}
	if command == "export" || command == "restore" {
		if flags.NArg() != 1 || flags.Arg(0) == "" {
			return errors.New(usage)
		}
	} else if flags.NArg() != 0 {
		return fmt.Errorf("%s: unexpected argument %q", command, flags.Arg(0))
	}
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	if command == "bridge" {
		return runBridge(ctx, cfg, phone)
	}
	if command == "desktop" {
		return desktop.Run(ctx, cfg, login, install)
	}
	if command == "backup" {
		path, err := store.Backup(ctx, cfg.StoreDir)
		if err != nil {
			return err
		}
		_, err = fmt.Fprintln(out, path)
		return err
	}
	if command == "restore" {
		if os.Getenv("WHATSAPP_STORE_DIR") == "" {
			return errors.New("set WHATSAPP_STORE_DIR to an empty directory before restoring")
		}
		return store.Restore(ctx, flags.Arg(0), cfg.StoreDir)
	}
	index, err := store.OpenReader(cfg)
	if err != nil {
		return err
	}
	defer index.Close()
	if command == "export" {
		return index.Export(ctx, flags.Arg(0), out)
	}
	return mcp.Serve(ctx, cfg, index)
}

func runBridge(ctx context.Context, cfg config.Config, phone string) error {
	api, err := bridge.Listen(cfg)
	if err != nil {
		return err
	}
	defer api.Close()
	device, err := whatsapp.Open(ctx, cfg, api.Notify)
	if err != nil {
		return err
	}
	defer device.Close()
	group, ctx := errgroup.WithContext(ctx)
	group.Go(func() error { return api.Serve(ctx, device) })
	group.Go(func() error { return device.Run(ctx, phone) })
	return group.Wait()
}
