package main

import (
	"errors"
	"log"
	"log/slog"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Brijesh-Thakkar/clipshare/pkg/protocol"
)

// newRejectLogger returns a transport.Limits.OnReject callback that logs at
// most one line per interval, with a count of what was suppressed. A hostile
// peer must not be able to fill the journal by being refused repeatedly.
// Only the remote address and the reason are logged, never payload bytes.
func newRejectLogger(interval time.Duration) func(net.Addr, string) {
	var (
		lastNanos  atomic.Int64
		suppressed atomic.Int64
	)

	return func(remote net.Addr, reason string) {
		now := time.Now().UnixNano()
		last := lastNanos.Load()

		if now-last < int64(interval) || !lastNanos.CompareAndSwap(last, now) {
			suppressed.Add(1)
			return
		}

		log.Printf(
			"refused connection from %s: %s (%d similar suppressed)",
			remote, reason, suppressed.Swap(0),
		)
	}
}

// newFrameErrorLogger returns the transport.Limits.OnFrameError callback.
//
// Most framing errors are routine noise from scanners and broken clients, so they are
// logged at DEBUG only (and every one is still observable there). The exceptions are
// the ones a human can act on: a peer speaking an older or newer protocol, or the old
// pre-v3 frame format. Those are logged at WARN, throttled to one line per interval so
// a peer retrying on every clipboard change cannot flood the journal, and say exactly
// what to do. The address is unauthenticated (the frame is rejected before any crypto),
// so the message states what was observed, not who the peer "is".
func newFrameErrorLogger(interval time.Duration) func(net.Addr, error) {
	var (
		lastNanos  atomic.Int64
		suppressed atomic.Int64
	)

	return func(remote net.Addr, err error) {
		if !errors.Is(err, protocol.ErrLegacyFrame) && !errors.Is(err, protocol.ErrUnsupportedVersion) {
			slog.Debug("dropped invalid frame", "remote", remote.String(), "reason", err)
			return
		}

		now := time.Now().UnixNano()
		last := lastNanos.Load()
		if now-last < int64(interval) || !lastNanos.CompareAndSwap(last, now) {
			suppressed.Add(1)
			slog.Debug("dropped invalid frame", "remote", remote.String(), "reason", err)
			return
		}

		slog.Warn("dropped a message from an incompatible peer",
			"remote", remote.String(), "reason", err, "similar_suppressed", suppressed.Swap(0))
	}
}

// newIncompatibleBeaconLogger returns the discovery callback for an AUTHENTICATED
// beacon from a peer on another protocol version (so it required the password to
// produce, unlike the unauthenticated frame errors above). It logs at WARN, at most
// once per interval per host, saying exactly what to do.
func newIncompatibleBeaconLogger(interval time.Duration) func(host, reason string) {
	var (
		mu   sync.Mutex
		last = map[string]time.Time{}
	)

	return func(host, reason string) {
		mu.Lock()
		defer mu.Unlock()

		now := time.Now()
		if t, ok := last[host]; ok && now.Sub(t) < interval {
			return
		}
		if len(last) >= 64 { // bounded: forget everything rather than grow
			last = map[string]time.Time{}
		}
		last[host] = now

		slog.Warn("a peer on this network cannot sync with this node",
			"peer", host, "reason", reason, "action", "upgrade all ClipShare peers to the same version")
	}
}
