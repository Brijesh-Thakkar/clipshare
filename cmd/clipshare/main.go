package main

import (
	"context"
	"errors"
	"flag"
	"log"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/Brijesh-Thakkar/clipshare/pkg/clipboard"
	syncengine "github.com/Brijesh-Thakkar/clipshare/pkg/sync"
	"github.com/Brijesh-Thakkar/clipshare/pkg/transport"
)

func main() {
	listenAddr := flag.String(
		"listen",
		"",
		"address to listen on (e.g. :9090 or 127.0.0.1:9090)",
	)

	peerAddr := flag.String(
		"peer",
		"",
		"optional remote peer address to sync with (e.g. 127.0.0.1:9091)",
	)

	pollInterval := flag.Duration(
		"interval",
		500*time.Millisecond,
		"clipboard polling interval",
	)

	flag.Parse()

	if *listenAddr == "" {
		log.Fatal("-listen flag is required")
	}

	if *pollInterval <= 0 {
		log.Fatal("-interval must be greater than zero")
	}

	// Create a context that is cancelled when the process receives
	// SIGINT (Ctrl+C) or SIGTERM.
	signalCtx, stop := signal.NotifyContext(
		context.Background(),
		os.Interrupt,
		syscall.SIGTERM,
	)
	defer stop()

	// Create our own cancellation function so that an unexpected
	// component failure can also shut down the entire application.
	ctx, cancel := context.WithCancel(signalCtx)
	defer cancel()

	// Initialize the native OS clipboard implementation.
	board := &clipboard.X11Clipboard{}

	// Initialize the synchronization engine.
	engine := syncengine.NewEngine(
		board,
		*pollInterval,
	)

	// Create and bind the TCP listener synchronously.
	//
	// Doing this before starting goroutines means configuration/binding
	// errors are reported immediately instead of appearing asynchronously.
	server := transport.NewServer(*listenAddr)

	if err := server.Listen(); err != nil {
		log.Fatalf("failed to start TCP server: %v", err)
	}

	log.Printf("clipshare listening on %s", server.Addr())

	if *peerAddr != "" {
		log.Printf("clipshare peer: %s", *peerAddr)
	} else {
		log.Printf("clipshare peer: disabled")
	}

	// Report errors from background components.
	errCh := make(chan error, 2)

	// Start the TCP server.
	go func() {
		err := server.Serve(ctx, func(item clipboard.Item) {
			log.Printf("Received clipboard item (%d bytes)", len(item.Data))

			if err := engine.OnRemoteItem(ctx, item); err != nil {
				log.Printf("failed to apply remote clipboard item: %v", err)
			}
		})

		errCh <- err
	}()

	// Start the local clipboard watcher.
	go func() {
		err := engine.StartWatcher(ctx, func(item clipboard.Item) {
			// A peer is optional. Without one, the CLI still acts as a
			// clipboard watcher and can receive incoming clipboard data.
			if *peerAddr == "" {
				return
			}

			start := time.Now()

			if err := transport.Send(ctx, *peerAddr, item); err != nil {
				// A peer may temporarily be unavailable. Log the failure
				// instead of terminating the clipboard watcher.
				if ctx.Err() == nil {
					log.Printf(
						"failed to send clipboard to %s: %v",
						*peerAddr,
						err,
					)
				}
			} else {
				log.Printf(
					"Sent clipboard item (%d bytes) in %v",
					len(item.Data),
					time.Since(start),
				)
			}
		})

		errCh <- err
	}()

	// Wait until either:
	//
	//   1. The user sends Ctrl+C/SIGTERM.
	//   2. A background component returns an unexpected error.
	select {
	case <-signalCtx.Done():
		log.Printf("shutdown signal received")

	case err := <-errCh:
		if err != nil && !errors.Is(err, context.Canceled) {
			log.Printf("background component failed: %v", err)
		}

		cancel()
	}

	// Make sure all components see cancellation.
	cancel()

	// Wait for the remaining component to shut down.
	//
	// Because both goroutines report exactly one result, the second
	// result gives us a bounded synchronization point for shutdown.
	select {
	case <-errCh:
	case <-time.After(2 * time.Second):
		log.Printf("timed out waiting for background components to stop")
	}

	log.Printf("clipshare stopped")
}
