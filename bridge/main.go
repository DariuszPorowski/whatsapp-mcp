package main

import (
	"context"
	"flag"
	"log"
	"os"
	"os/signal"
	"syscall"

	"whatsapp-client/internal/bridge"
)

func main() {
	phone := flag.String("phone", "", "pair by phone number with country code instead of QR")
	flag.Parse()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := bridge.Run(ctx, *phone); err != nil {
		log.Fatal(err)
	}
}
