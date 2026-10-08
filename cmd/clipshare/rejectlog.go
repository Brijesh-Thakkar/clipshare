package main

import (
	"errors"
	"log"
	"log/slog"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Brijesh-Thakkar/clipshare/pkg/discovery"
	"github.com/Brijesh-Thakkar/clipshare/pkg/protocol"
	syncengine "github.com/Brijesh-Thakkar/clipshare/pkg/sync"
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

	var (
		bigLast       atomic.Int64
		bigSuppressed atomic.Int64
	)

	return func(remote net.Addr, err error) {
		if errors.Is(err, protocol.ErrPayloadTooLarge) {
			// A frame over this node's limit is dropped before it is read, so it cannot be authenticated; but a peer that
			// is configured with a larger max-payload-size sends exactly this, and from ITS side the copy was delivered.
			// Debug-level was a silent discard of a legitimate copy.
			now := time.Now().UnixNano()
			last := bigLast.Load()
			if now-last < int64(interval) || !bigLast.CompareAndSwap(last, now) {
				bigSuppressed.Add(1)
				return
			}
			slog.Warn("a message was dropped: it is larger than this node accepts",
				"remote", remote.String(), "reason", err, "similar_suppressed", bigSuppressed.Swap(0),
				"likely_cause", "the sending machine's max-payload-size is larger than this machine's",
				"action", "give every machine the same -max-payload-size")
			return
		}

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

// newUnusableBeaconLogger returns the discovery callback for beacons that parse but cannot be used: an authentic one
// whose clock is outside the freshness window, or one that fails authentication (usually a different password on the
// other machine). This daemon has no UI, so a log line is the only way the operator can learn why two machines never
// find each other. One line per host and kind per interval, bounded in memory, never containing anything but the
// source address and the reason.
func newUnusableBeaconLogger(interval time.Duration) func(host string, kind discovery.UnusableKind, detail string) {
	type key struct {
		host string
		kind discovery.UnusableKind
	}
	var (
		mu   sync.Mutex
		last = map[key]time.Time{}
	)

	return func(host string, kind discovery.UnusableKind, detail string) {
		mu.Lock()
		now := time.Now()
		k := key{host, kind}
		if t, ok := last[k]; ok && now.Sub(t) < interval {
			mu.Unlock()
			return
		}
		if len(last) >= 64 { // bounded: forget everything rather than grow
			last = map[key]time.Time{}
		}
		last[k] = now
		mu.Unlock()

		switch kind {
		case discovery.KindClockSkew:
			slog.Warn("a peer on this network cannot sync with this node: clock mismatch",
				"peer", host, "reason", detail, "action", "correct the clock on one of the machines (enable NTP)")
		case discovery.KindPeerTableFull:
			slog.Warn("a peer was not added: the peer table is full and its copies will not be sent to it",
				"peer", host, "detail", detail, "action", "stop unused ClipShare instances on this network")
		case discovery.KindBadAuth:
			slog.Warn("a discovery message from this network failed authentication and was ignored",
				"peer", host, "likely_cause", "the other machine uses a different password",
				"also_possible", "another program or a stranger is sending to the discovery port")
		}
	}
}

// logSkippedCopy reports a local copy that was not synced. Details are sizes, format names and error texts, never content.
func logSkippedCopy(maxPayload int64) func(syncengine.Skip) {
	return func(k syncengine.Skip) {
		switch k.Reason {
		case syncengine.SkipTooLarge:
			slog.Warn("a copy was not synced: it is larger than the size limit",
				"limit_bytes", maxPayload, "detail", k.Detail, "action", "raise -max-payload-size (at most 10481664) or copy less")
		case syncengine.SkipUnsupportedFormat:
			slog.Info("a copy was not synced: it is in a format ClipShare cannot carry",
				"offered", k.Detail, "supported", "text and image/png")
		case syncengine.SkipInvalidContent:
			slog.Warn("a copy was not synced: its content is not valid for its format", "detail", k.Detail)
		default:
			slog.Warn("a copy was not synced: the clipboard could not be read", "detail", k.Detail)
		}
	}
}

// newBeaconSendErrorLogger returns the discovery callback for a beacon that could not be sent. The fault repeats every 3 seconds while it lasts, so one WARN per
// distinct error text per interval; the line says what it means for the user (this machine is invisible to peers) and what to check.
func newBeaconSendErrorLogger(interval time.Duration) func(dest string, err error) {
	var (
		mu   sync.Mutex
		last = map[string]time.Time{}
	)

	return func(dest string, err error) {
		mu.Lock()
		now := time.Now()
		key := err.Error()
		if t, ok := last[key]; ok && now.Sub(t) < interval {
			mu.Unlock()
			return
		}
		if len(last) >= 16 { // bounded: forget everything rather than grow
			last = map[string]time.Time{}
		}
		last[key] = now
		mu.Unlock()

		slog.Warn("this machine cannot announce itself to peers: other machines will not find it",
			"broadcast", dest, "err", err,
			"check", "is the network up? is -bcast a valid broadcast address for this network (for example your subnet's x.y.z.255:9999)?")
	}
}
