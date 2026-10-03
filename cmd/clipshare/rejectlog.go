package main

import (
	"errors"
	"log"
	"log/slog"
	"net"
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
