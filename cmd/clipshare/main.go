package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"runtime/debug"
	"syscall"
	"time"

	"github.com/Brijesh-Thakkar/clipshare/pkg/clipboard"
	"github.com/Brijesh-Thakkar/clipshare/pkg/clipboard/x11"
	"github.com/Brijesh-Thakkar/clipshare/pkg/config"
	clipcrypto "github.com/Brijesh-Thakkar/clipshare/pkg/crypto"
	"github.com/Brijesh-Thakkar/clipshare/pkg/discovery"
	"github.com/Brijesh-Thakkar/clipshare/pkg/protocol"
	"github.com/Brijesh-Thakkar/clipshare/pkg/sdnotify"
	"github.com/Brijesh-Thakkar/clipshare/pkg/secret"
	syncengine "github.com/Brijesh-Thakkar/clipshare/pkg/sync"
	"github.com/Brijesh-Thakkar/clipshare/pkg/transport"
	"github.com/Brijesh-Thakkar/clipshare/pkg/wire"
)

func main() {
	opts, err := parseOptions(os.Args[1:], os.Stderr)
	if err != nil {
		if isHelp(err) {
			os.Exit(0)
		}
		if errors.Is(err, errShowVersion) {
			fmt.Println(versionString())
			os.Exit(0)
		}
		// Exit status 78 (see fatalConfig) tells a supervisor not to retry.
		// flag already printed its own message for parse errors.
		fatalConfig("clipshare: %v", err)
	}

	cfg := opts.cfg
	setupLogging(cfg.LogLevel, os.Stderr, underJournald(os.Getenv))

	// Read (and remove from the environment) $NOTIFY_SOCKET before anything
	// spawns a child process; a no-op unless started by systemd Type=notify.
	notifier := sdnotify.New()

	if err := checkClipboardPrereqs(os.Getenv, exec.LookPath); err != nil {
		fatalConfig("%v", err)
	}

	pw, err := resolvePassword(opts.passwordFile, secret.NewLoader())
	if err != nil {
		fatalConfig("%v", err)
	}

	// Derive keys ONCE. Argon2id is deliberately expensive (tens of ms,
	// 64 MiB) and must never run per message.
	cph, err := clipcrypto.NewCipher(pw)
	if err != nil {
		fatalf("failed to derive encryption key: %v", err)
	}

	// The derivation just used a 64 MiB table that is garbage now, but the Go runtime would keep those pages resident for the life of the
	// process (an idle daemon measured 73 MiB instead of 9). Hand them back once. The startup peak is unchanged: the table must exist
	// while the key is derived. See docs/MEASUREMENTS.md section 7.
	debug.FreeOSMemory()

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
	// MaxBytes bounds what one clipboard read will accept, so an enormous selection is refused
	// rather than buffered.
	board := &x11.Clipboard{MaxBytes: cfg.MaxPayloadSize}

	// Initialize the synchronization engine.
	engine := syncengine.NewEngine(
		board,
		cfg.PollInterval,
	)

	// "auto": use the windowing system's change events when the backend offers them (idle cost
	// ~0, and re-copying identical content is seen); the engine falls back to polling by itself if
	// they are unavailable. "xclip": always poll.
	engine.SetEvents(cfg.ClipboardBackend == config.BackendAuto)

	// Local copies are stamped with this node's label, so a tie in copy time is broken the same way
	// on every machine.
	engine.SetIdentity(senderID)

	// A copy that cannot be synced is reported, not discarded in silence: this daemon has no UI, so a log line is
	// the only way the user can learn that their copy was not shared (and why).
	engine.SetOnSkip(logSkippedCopy(cfg.MaxPayloadSize))

	// Initialize and bind the TCP server FIRST.
	//
	// Discovery needs to advertise this address so that other peers
	// know where to send clipboard data.
	server := transport.NewServer(cfg.ListenAddr)

	limits := transport.DefaultLimits()
	limits.OnReject = newRejectLogger(5 * time.Second)
	// Every invalid frame is reported (debug), and an incompatible-version peer is
	// reported at WARN with what to do. The error describes the framing problem,
	// never the content.
	limits.OnFrameError = newFrameErrorLogger(30 * time.Second)

	// The receiver accepts message bodies up to the configured content size plus room
	// for the sealed-body overhead (sender, timestamp, nonce, tag).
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
	registry.SetLegacyAuthenticator(cph.LegacyBeaconAuth()) // recognise (never accept) pre-v3 peers

	// Debounced pull: large items are announced and fetched on request (see pull.go). The sealed copy
	// of an announced item is kept for two minutes at most, one item at a time.
	pulls := &pullService{
		cph:        cph,
		self:       senderID,
		threshold:  cfg.PullThreshold,
		maxContent: cfg.MaxPayloadSize,
		port:       uint16(server.Addr().(*net.TCPAddr).Port),
		snaps:      syncengine.NewSnapshots(2 * time.Minute),
		serving:    make(chan struct{}, maxConcurrentFetchServes),
		request:    transport.Request,
	}
	pulls.puller = syncengine.NewPuller(syncengine.PullConfig{
		Settle: cfg.PullSettle,
		Fetch:  pulls.fetch,
		Newer: func(from [8]byte, m syncengine.Meta) bool {
			return engine.Newer(from, m)
		},
		Apply: func(ctx context.Context, item clipboard.Item, from [8]byte, m syncengine.Meta) (syncengine.Result, error) {
			return engine.ApplyRemote(ctx, item, from, m)
		},
		OnEvent: logPullEvent,
	})
	defer pulls.puller.Stop()

	// A copy made before any peer is known is held and delivered when one
	// appears, instead of being silently dropped.
	dispatcher := syncengine.NewDispatcher(
		func() []string {
			peers := registry.Peers()
			addrs := make([]string, 0, len(peers))
			for _, p := range peers {
				addrs = append(addrs, p.Addr)
			}
			return addrs
		},
		// Inline for small items, a ref for large ones; the copy time is when the user copied, even if the
		// item was held before sending.
		newSender(pulls.seal, newDeliver(cph)),
		syncengine.DefaultHoldTTL,
	)
	registry.SetOnNewPeer(func(p discovery.Peer) {
		slog.Debug("a peer appeared", "peer", p.Addr)
		dispatcher.PeerAppeared()
	})
	registry.SetOnIncompatible(newIncompatibleBeaconLogger(time.Minute))
	registry.SetOnUnusable(newUnusableBeaconLogger(5 * time.Minute))
	registry.SetOnSendError(newBeaconSendErrorLogger(5 * time.Minute))
	go dispatcher.Run(ctx)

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
		err := server.ServeReply(ctx, func(remote net.Addr, msg protocol.Message, reply transport.Replier) {
			slog.Debug("received message",
				"remote", remote.String(), "type", msg.Header.Type.String(),
				"format", uint16(msg.Header.Format), "bytes", len(msg.Body))

			// ref, fetch and data belong to debounced pull.
			if pulls.handle(ctx, remote, msg, reply) {
				return
			}

			if msg.Header.Type != protocol.TypeClip {
				slog.Warn("rejected incoming clipboard message",
					"remote", remote.String(), "reason", "message type not supported by this build: "+msg.Header.Type.String())
				return
			}

			// Authenticate header and body together before anything is applied.
			item, from, copied, err := wire.OpenItem(cph, msg)
			if err != nil {
				// The error is one of the crypto/wire sentinel errors (bad
				// password/corrupt, replay, stale timestamp, unsupported format);
				// none contains payload bytes.
				slog.Warn("rejected incoming clipboard message", "remote", remote.String(), "reason", err)
				// Tell the sender, if the refusal came after authentication: from its side the send succeeded.
				if a, ok := rejectionAck(err); ok {
					sendAck(cph, senderID, reply, a)
				}
				return
			}

			// A node never applies a message that carries its own sender label: that is its own message come
			// back (the old "dials itself" bug, a reflection, a loop), not a copy made by a peer.
			if from == senderID {
				slog.Warn("rejected incoming clipboard message", "remote", remote.String(), "reason", selfDeliveryReason)
				sendAck(cph, senderID, reply, wire.Ack{Status: wire.AckRejected, Code: wire.CodeSelf, Detail: selfDeliveryReason})
				return
			}

			slog.Debug("decrypted clipboard item", "bytes", len(item.Data))

			result, err := engine.ApplyRemote(ctx, item, from, syncengine.Meta{CopiedAt: copied.CopiedAt, Seq: copied.Seq})
			if err != nil {
				slog.Warn("failed to apply remote clipboard item", "err", err)
				sendAck(cph, senderID, reply, wire.Ack{Status: wire.AckRejected, Code: wire.CodeOther, Detail: "the receiver could not write its clipboard: " + err.Error()})
				return
			}

			if result == syncengine.Applied {
				sendAck(cph, senderID, reply, wire.Ack{Status: wire.AckApplied})
			}

			if result == syncengine.Superseded {
				sendAck(cph, senderID, reply, wire.Ack{Status: wire.AckSuperseded, Detail: "the receiver already holds a newer copy"})
				// Two machines copied at about the same time (or an old item arrived late): the newest
				// copy won, deterministically, on every machine. Metadata only.
				slog.Info("kept a newer copy; ignored an older remote item",
					"remote", remote.String(), "remote_copied_at", copied.CopiedAt.Format(time.RFC3339Nano), "bytes", len(item.Data))
			}
		})

		errCh <- err
	}()

	// Start the local clipboard watcher.
	go func() {
		err := engine.StartWatcher(ctx, func(item clipboard.Item, meta syncengine.Meta) {
			if int64(len(item.Data)) > cfg.MaxPayloadSize {
				slog.Warn(
					"clipboard item exceeds max-payload-size; not sending",
					"bytes", len(item.Data),
					"max", cfg.MaxPayloadSize,
				)
				return
			}

			// Sends now if any peer is reachable; otherwise holds the item
			// (bounded, latest only) and sends it when a peer appears.
			dispatcher.OnLocalChange(ctx, item, meta)
		})

		errCh <- err
	}()

	// Everything is now listening and running: tell systemd (Type=notify) that
	// startup is complete. Not sent earlier, so a failed start never claims
	// readiness, and `systemctl start` returns only once we are really serving.
	notify := func(what string, err error) {
		if err != nil {
			slog.Warn("could not notify systemd", "what", what, "err", err)
		}
	}
	notify("status", notifier.Status("listening on "+server.Addr().String()))
	notify("ready", notifier.Ready())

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

	notify("stopping", notifier.Stopping())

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
