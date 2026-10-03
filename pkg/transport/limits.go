package transport

import (
	"net"
	"sync"
	"time"

	"github.com/Brijesh-Thakkar/clipshare/pkg/protocol"
)

// Limits bounds what any set of (possibly hostile) LAN peers can make the
// server spend. Discovery is unauthenticated, so any host on the network can
// connect; every limit here applies BEFORE any cryptography is attempted.
type Limits struct {
	// MaxConns caps simultaneous connections across all peers.
	MaxConns int
	// MaxConnsPerIP caps simultaneous connections from one address, so a
	// single host cannot occupy every slot.
	MaxConnsPerIP int
	// RatePerIP and BurstPerIP form a token bucket on new connections per
	// source address.
	RatePerIP  float64
	BurstPerIP int
	// ReadTimeout is an absolute deadline for receiving one whole frame
	// (defeats slow-drip "slowloris" senders).
	ReadTimeout time.Duration
	// MaxPayload is the largest accepted message body in bytes (the 16-byte header is not counted).
	MaxPayload uint32
	// OnReject, if set, is called (from the accept loop) for every refused
	// connection. It must be fast and must not log unboundedly.
	OnReject func(remote net.Addr, reason string)
	// OnFrameError, if set, is called from the connection's goroutine whenever a
	// connection that WAS admitted fails to deliver a valid frame (truncated,
	// malformed, oversized, wrong protocol, disconnected early). It is how callers
	// and tests observe that hostile input was processed and rejected, rather than
	// inferring it from the absence of an effect. It must be fast; err never
	// contains frame content.
	OnFrameError func(remote net.Addr, err error)
}

// DefaultLimits are sized for a human copying at human speed: a legitimate
// peer opens one short connection per clipboard change.
func DefaultLimits() Limits {
	return Limits{
		MaxConns:      32,
		MaxConnsPerIP: 4,
		RatePerIP:     5,
		BurstPerIP:    20,
		ReadTimeout:   DefaultTimeout,
		MaxPayload:    protocol.MaxPayloadSize,
	}
}

const (
	maxTrackedIPs = 4096
	idleIPTTL     = time.Minute
)

type ipState struct {
	active int
	tokens float64
	last   time.Time
}

// connGuard enforces Limits. All methods are safe for concurrent use.
type connGuard struct {
	limits Limits
	now    func() time.Time

	mu    sync.Mutex
	total int
	ips   map[string]*ipState
}

func newConnGuard(l Limits, now func() time.Time) *connGuard {
	return &connGuard{limits: l, now: now, ips: make(map[string]*ipState)}
}

// admit decides whether a new connection from ip may proceed. On success it
// returns a release function that MUST be called when the connection ends.
func (g *connGuard) admit(ip string) (release func(), reason string) {
	now := g.now()

	g.mu.Lock()
	defer g.mu.Unlock()

	if g.total >= g.limits.MaxConns {
		return nil, "too many concurrent connections"
	}

	st, ok := g.ips[ip]
	if !ok {
		if len(g.ips) >= maxTrackedIPs {
			g.purgeLocked(now)
			if len(g.ips) >= maxTrackedIPs {
				return nil, "peer tracking table full"
			}
		}
		st = &ipState{tokens: float64(g.limits.BurstPerIP), last: now}
		g.ips[ip] = st
	}

	// Refill the bucket.
	if elapsed := now.Sub(st.last).Seconds(); elapsed > 0 {
		st.tokens += elapsed * g.limits.RatePerIP
		if max := float64(g.limits.BurstPerIP); st.tokens > max {
			st.tokens = max
		}
		st.last = now
	}

	if st.active >= g.limits.MaxConnsPerIP {
		return nil, "too many concurrent connections from this peer"
	}
	if st.tokens < 1 {
		return nil, "connection rate limit exceeded"
	}

	st.tokens--
	st.active++
	g.total++

	return func() {
		g.mu.Lock()
		defer g.mu.Unlock()
		st.active--
		g.total--
	}, ""
}

// purgeLocked drops idle entries whose bucket would be full again anyway.
func (g *connGuard) purgeLocked(now time.Time) {
	for ip, st := range g.ips {
		if st.active == 0 && now.Sub(st.last) > idleIPTTL {
			delete(g.ips, ip)
		}
	}
}
