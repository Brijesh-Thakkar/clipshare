package main

import (
	"log"
	"net"
	"sync/atomic"
	"time"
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
