package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"flag"
	"log"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"github.com/Brijesh-Thakkar/clipshare/pkg/clipboard"
	clipcrypto "github.com/Brijesh-Thakkar/clipshare/pkg/crypto"
	"github.com/Brijesh-Thakkar/clipshare/pkg/discovery"
	"github.com/Brijesh-Thakkar/clipshare/pkg/secret"
	syncengine "github.com/Brijesh-Thakkar/clipshare/pkg/sync"
	"github.com/Brijesh-Thakkar/clipshare/pkg/transport"
)

func main() {
	listenAddr := flag.String(
		"listen",
		"",
		"address to listen on (e.g. :9090 or 127.0.0.1:9090)",
	)

	bcastAddr := flag.String(
		"bcast",
		"255.255.255.255:9999",
		"UDP broadcast address for peer discovery",
	)

	bcastListen := flag.String(
		"bcast-listen",
		":9999",
		"UDP address to listen on for peer discovery",
	)

	password := flag.String(
		"password",
		"",
		"DEPRECATED, insecure (visible in ps and shell history): use -password-file",
	)

	passwordFile := flag.String(
		"password-file",
		"",
		"file containing the pre-shared password (must be mode 0600 and owned by you); \"-\" reads stdin",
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

	pw, err := resolvePassword(*password, *passwordFile, secret.NewLoader(), os.Stderr)
	if err != nil {
		log.Fatal(err)
	}

	// Derive keys ONCE. Argon2id is deliberately expensive (tens of ms,
	// 64 MiB) and must never run per message.
	cph, err := clipcrypto.NewCipher(pw)
	if err != nil {
		log.Fatalf("failed to derive encryption key: %v", err)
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

	// Generate a unique node ID for this ClipShare instance.
	//
	// The ID is used by the discovery registry to identify and ignore
	// our own UDP broadcast beacons.
	nodeIDBytes := make([]byte, 8)

	if _, err := rand.Read(nodeIDBytes); err != nil {
		log.Fatalf("failed to generate node ID: %v", err)
	}

	nodeID := hex.EncodeToString(nodeIDBytes)

	var senderID clipcrypto.SenderID
	copy(senderID[:], nodeIDBytes)

	log.Printf("clipshare node ID: %s", nodeID)

	// Initialize the native OS clipboard implementation.
	board := &clipboard.X11Clipboard{}

	// Initialize the synchronization engine.
	engine := syncengine.NewEngine(
		board,
		*pollInterval,
	)

	// Initialize and bind the TCP server FIRST.
	//
	// Discovery needs to advertise this address so that other peers
	// know where to send clipboard data.
	server := transport.NewServer(*listenAddr)

	limits := transport.DefaultLimits()
	limits.OnReject = newRejectLogger(5 * time.Second)
	server.SetLimits(limits)

	if err := server.Listen(); err != nil {
		log.Fatalf("failed to start TCP server: %v", err)
	}

	log.Printf("clipshare listening on %s", server.Addr())

	// Initialize peer discovery SECOND.
	//
	// The beacon advertises the TCP server address, while the registry
	// itself listens for UDP discovery traffic on bcastListen.
	registry := discovery.NewRegistry(
		nodeID,
		*listenAddr,
		*bcastListen,
		*bcastAddr,
	)

	// Only holders of the password can announce themselves as peers.
	registry.SetAuthenticator(cph.BeaconAuth())

	if err := registry.Start(ctx); err != nil {
		log.Fatalf("failed to start peer discovery: %v", err)
	}

	log.Printf(
		"clipshare discovery listening on %s",
		*bcastListen,
	)

	log.Printf(
		"clipshare discovery broadcast: %s",
		*bcastAddr,
	)

	// Report errors from background components.
	errCh := make(chan error, 2)

	// Start the TCP server.
	go func() {
		err := server.Serve(ctx, func(item clipboard.Item) {
			log.Printf(
				"Received encrypted clipboard item (%d bytes)",
				len(item.Data),
			)

			// Decrypt and authenticate the received payload before
			// passing it to the clipboard synchronization engine.
			decryptedData, _, err := cph.Decrypt(item.Data, string(item.Format))
			if err != nil {
				// The error is one of the crypto package's sentinel
				// errors (bad password/corrupt, unsupported version,
				// replay, stale timestamp); none contains payload bytes.
				log.Printf(
					"rejected incoming clipboard message: %v",
					err,
				)
				return
			}

			item.Data = decryptedData

			log.Printf(
				"Decrypted clipboard item (%d bytes)",
				len(item.Data),
			)

			if err := engine.OnRemoteItem(ctx, item); err != nil {
				log.Printf(
					"failed to apply remote clipboard item: %v",
					err,
				)
			}
		})

		errCh <- err
	}()

	// Start the local clipboard watcher.
	go func() {
		err := engine.StartWatcher(ctx, func(item clipboard.Item) {
			peers := registry.Peers()

			if len(peers) == 0 {
				return
			}

			// Encrypt the clipboard payload exactly once before the
			// fan-out begins. Every peer receives the same authenticated
			// ciphertext.
			encryptedData, err := cph.Encrypt(item.Data, senderID, string(item.Format))
			if err != nil {
				log.Printf(
					"failed to encrypt clipboard item: %v",
					err,
				)
				return
			}

			item.Data = encryptedData

			log.Printf(
				"Sending encrypted clipboard item (%d bytes) to %d peer(s)",
				len(item.Data),
				len(peers),
			)

			var wg sync.WaitGroup

			for _, peer := range peers {
				peer := peer

				wg.Add(1)

				go func() {
					defer wg.Done()

					start := time.Now()

					if err := transport.Send(
						ctx,
						peer.Addr,
						item,
					); err != nil {
						// A peer may temporarily be unavailable.
						// Log the failure instead of terminating the
						// clipboard watcher.
						if ctx.Err() == nil {
							log.Printf(
								"failed to send clipboard to %s: %v",
								peer.Addr,
								err,
							)
						}

						return
					}

					log.Printf(
						"Sent encrypted clipboard item (%d bytes) to %s in %v",
						len(item.Data),
						peer.Addr,
						time.Since(start),
					)
				}()
			}

			wg.Wait()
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
			log.Printf(
				"background component failed: %v",
				err,
			)
		}

		cancel()
	}

	// Make sure all components see cancellation.
	cancel()

	// Stop peer discovery.
	if err := registry.Close(); err != nil {
		log.Printf(
			"failed to close peer discovery: %v",
			err,
		)
	}

	// Wait for the remaining component to shut down.
	//
	// Because both goroutines report exactly one result, the second
	// result gives us a bounded synchronization point for shutdown.
	select {
	case <-errCh:
	case <-time.After(2 * time.Second):
		log.Printf(
			"timed out waiting for background components to stop",
		)
	}

	log.Printf("clipshare stopped")
}
