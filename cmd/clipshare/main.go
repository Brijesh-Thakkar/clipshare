package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"log"
	"log/slog"
	"os"
	"os/exec"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"github.com/Brijesh-Thakkar/clipshare/pkg/clipboard"
	"github.com/Brijesh-Thakkar/clipshare/pkg/config"
	clipcrypto "github.com/Brijesh-Thakkar/clipshare/pkg/crypto"
	"github.com/Brijesh-Thakkar/clipshare/pkg/discovery"
	"github.com/Brijesh-Thakkar/clipshare/pkg/secret"
	syncengine "github.com/Brijesh-Thakkar/clipshare/pkg/sync"
	"github.com/Brijesh-Thakkar/clipshare/pkg/transport"
)

func main() {
	opts, err := parseOptions(os.Args[1:], os.Stderr)
	if err != nil {
		if isHelp(err) {
			os.Exit(0)
		}
		// Exit status 78 (see fatalConfig) tells a supervisor not to retry.
		// flag already printed its own message for parse errors.
		fatalConfig("clipshare: %v", err)
	}

	cfg := opts.cfg
	setupLogging(cfg.LogLevel, os.Stderr, underJournald(os.Getenv))

	if err := checkClipboardPrereqs(os.Getenv, exec.LookPath); err != nil {
		fatalConfig("%v", err)
	}

	pw, err := resolvePassword(opts.password, opts.passwordFile, secret.NewLoader(), os.Stderr)
	if err != nil {
		fatalConfig("%v", err)
	}

	// Derive keys ONCE. Argon2id is deliberately expensive (tens of ms,
	// 64 MiB) and must never run per message.
	cph, err := clipcrypto.NewCipher(pw)
	if err != nil {
		fatalf("failed to derive encryption key: %v", err)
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
		fatalf("failed to generate node ID: %v", err)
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
		cfg.PollInterval,
	)

	// Initialize and bind the TCP server FIRST.
	//
	// Discovery needs to advertise this address so that other peers
	// know where to send clipboard data.
	server := transport.NewServer(cfg.ListenAddr)

	limits := transport.DefaultLimits()
	limits.OnReject = newRejectLogger(5 * time.Second)
	// The receiver accepts frames up to the configured content size plus
	// room for the frame header and encryption envelope.
	limits.MaxPayload = uint32(cfg.MaxPayloadSize + config.WireHeadroom)
	server.SetLimits(limits)

	if err := server.Listen(); err != nil {
		fatalf("failed to start TCP server: %v", err)
	}

	log.Printf("clipshare listening on %s", server.Addr())

	// Initialize peer discovery SECOND.
	//
	// The beacon advertises the TCP server address, while the registry
	// itself listens for UDP discovery traffic on bcastListen.
	registry := discovery.NewRegistry(
		nodeID,
		server.Addr().String(),
		cfg.BcastListen,
		cfg.BcastAddr,
	)

	// Only holders of the password can announce themselves as peers.
	registry.SetAuthenticator(cph.BeaconAuth())

	if err := registry.Start(ctx); err != nil {
		fatalf("failed to start peer discovery: %v", err)
	}

	log.Printf(
		"clipshare discovery listening on %s",
		cfg.BcastListen,
	)

	log.Printf(
		"clipshare discovery broadcast: %s",
		cfg.BcastAddr,
	)

	// Report errors from background components.
	errCh := make(chan error, 2)

	// Start the TCP server.
	go func() {
		err := server.Serve(ctx, func(item clipboard.Item) {
			slog.Debug("received encrypted clipboard item", "bytes", len(item.Data))

			// Decrypt and authenticate the received payload before
			// passing it to the clipboard synchronization engine.
			decryptedData, _, err := cph.Decrypt(item.Data, string(item.Format))
			if err != nil {
				// The error is one of the crypto package's sentinel
				// errors (bad password/corrupt, unsupported version,
				// replay, stale timestamp); none contains payload bytes.
				slog.Warn("rejected incoming clipboard message", "reason", err)
				return
			}

			item.Data = decryptedData

			slog.Debug("decrypted clipboard item", "bytes", len(item.Data))

			if err := engine.OnRemoteItem(ctx, item); err != nil {
				slog.Warn("failed to apply remote clipboard item", "err", err)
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
			if int64(len(item.Data)) > cfg.MaxPayloadSize {
				slog.Warn(
					"clipboard item exceeds max-payload-size; not sending",
					"bytes", len(item.Data),
					"max", cfg.MaxPayloadSize,
				)
				return
			}

			encryptedData, err := cph.Encrypt(item.Data, senderID, string(item.Format))
			if err != nil {
				slog.Error("failed to encrypt clipboard item", "err", err)
				return
			}

			item.Data = encryptedData

			slog.Debug("sending encrypted clipboard item", "bytes", len(item.Data), "peers", len(peers))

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
							slog.Warn("failed to send clipboard", "peer", peer.Addr, "err", err)
						}

						return
					}

					slog.Debug("sent encrypted clipboard item", "bytes", len(item.Data), "peer", peer.Addr, "took", time.Since(start))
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
