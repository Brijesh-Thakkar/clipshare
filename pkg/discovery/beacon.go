package discovery

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"strconv"
	"sync"
	"time"

	"github.com/Brijesh-Thakkar/clipshare/pkg/protocol"
)

const (
	BeaconInterval = 3 * time.Second
	PeerTTL        = 10 * time.Second

	sweepInterval = time.Second
)

// Beacon is the UDP announcement. TS and MAC are set when the registry has
// an Authenticator; see signingInput.
type Beacon struct {
	ID   string `json:"id"`
	Addr string `json:"addr"`
	// Proto is the wire protocol version the sender speaks. It is covered by the MAC,
	// so a peer cannot be made to look compatible (or incompatible) by a third party.
	Proto int    `json:"proto,omitempty"`
	TS    int64  `json:"ts,omitempty"`  // unix seconds
	MAC   string `json:"mac,omitempty"` // hex HMAC over signingInput
}

const (
	// maxBeaconSize bounds what we will parse from an unauthenticated
	// datagram. Real beacons are well under 200 bytes.
	maxBeaconSize = 1024
	// maxFieldLen bounds each string field.
	maxFieldLen = 128
	// MaxPeers bounds registry memory. With authentication only password
	// holders can occupy slots.
	MaxPeers = 64
	// beaconSkew is the accepted difference between a beacon's timestamp
	// and our clock.
	beaconSkew = 60 * time.Second
)

// Authenticator signs and verifies beacons (implemented by
// crypto.BeaconAuth). A nil Authenticator disables beacon authentication.
type Authenticator interface {
	Sign(msg []byte) []byte
	Verify(msg, mac []byte) bool
}

var errBadBeacon = errors.New("malformed beacon")

// signingInput is the exact byte string that is MACed. Fields are
// length-prefixed so no two different beacons share an encoding.
func (b Beacon) signingInput() []byte {
	return []byte(fmt.Sprintf("clipshare-beacon-v3|%d:%s|%d:%s|%d|%d",
		len(b.ID), b.ID, len(b.Addr), b.Addr, b.TS, b.Proto))
}

// legacySigningInput is what a pre-v3 peer signed. It is used ONLY to recognise, with
// authentication, that a peer from before the protocol bump is on the network, so the
// operator can be told to upgrade it. A beacon that verifies this way is never registered.
func (b Beacon) legacySigningInput() []byte {
	return []byte(fmt.Sprintf("clipshare-beacon-v2|%d:%s|%d:%s|%d",
		len(b.ID), b.ID, len(b.Addr), b.Addr, b.TS))
}

func validField(s string) bool {
	if s == "" || len(s) > maxFieldLen {
		return false
	}
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			return false
		}
	}
	return true
}

// parseBeacon parses one unauthenticated datagram. It never panics and
// rejects oversized, malformed or control-character input.
func parseBeacon(data []byte) (Beacon, error) {
	var b Beacon
	if len(data) == 0 || len(data) > maxBeaconSize {
		return b, errBadBeacon
	}
	if err := json.Unmarshal(data, &b); err != nil {
		return Beacon{}, errBadBeacon
	}
	if !validField(b.ID) || !validField(b.Addr) || len(b.MAC) > 128 {
		return Beacon{}, errBadBeacon
	}
	return b, nil
}

type Peer struct {
	ID       string
	Addr     string
	LastSeen time.Time
}

type Registry struct {
	id            string
	tcpAddr       string
	listenAddr    string
	broadcastAddr string

	auth Authenticator
	// legacyAuth verifies the previous protocol version's beacons so an old peer can be
	// recognised and reported. It is never used to sign, and a beacon that verifies with it
	// is never registered.
	legacyAuth Authenticator
	now        func() time.Time

	// onNewPeer, if set, is called (never with mu held) when a peer address
	// appears that was not in the registry, including a restarted peer.
	onNewPeer func(Peer)

	// onIncompatible, if set, is called (never with mu held) for an authenticated
	// beacon from a peer speaking another protocol version. The beacon is not registered.
	onIncompatible func(host, reason string)

	// onUnusable, if set, is called (never with mu held) for a beacon that parses but cannot be used, for a reason the
	// operator can act on: its clock is outside the freshness window, or it fails authentication (a different
	// password). Without it these beacons vanished silently and two machines simply never found each other.
	onUnusable func(host string, kind UnusableKind, detail string)

	// onSendError, if set, is called when this node's own beacon cannot be sent (the destination does not resolve, the network is
	// unreachable ...). A node that cannot announce itself is invisible to every peer; without this it said nothing at all.
	onSendError func(dest string, err error)

	mu    sync.RWMutex
	conn  *net.UDPConn
	peers map[string]Peer

	closeOnce sync.Once
}

func NewRegistry(
	id string,
	tcpAddr string,
	listenAddr string,
	broadcastAddr string,
) *Registry {
	return &Registry{
		id:            id,
		tcpAddr:       tcpAddr,
		listenAddr:    listenAddr,
		broadcastAddr: broadcastAddr,
		peers:         make(map[string]Peer),
		now:           time.Now,
	}
}

// SetOnNewPeer registers a callback invoked when a peer address is first seen
// (or reappears after a restart or expiry). It runs on the discovery goroutine,
// outside the registry lock, so it must return quickly: signal a worker rather
// than doing network I/O. Call before Start.
func (r *Registry) SetOnNewPeer(f func(Peer)) {
	r.onNewPeer = f
}

// SetOnIncompatible registers a callback for authenticated beacons from peers on
// another protocol version. It runs on the discovery goroutine, so it must return
// quickly and must rate-limit its own logging (a peer beacons every few seconds).
// Call before Start.
func (r *Registry) SetOnIncompatible(f func(host, reason string)) {
	r.onIncompatible = f
}

// UnusableKind says why a well-formed beacon could not be used.
type UnusableKind int

const (
	// KindClockSkew: the beacon is AUTHENTIC (it needed the password) but its timestamp is outside the freshness
	// window: the peer's clock, or this one's, is off by more than BeaconSkew. Messages between them would be
	// refused for the same reason, so they cannot sync until a clock is fixed.
	KindClockSkew UnusableKind = iota + 1

	// KindBadAuth: the beacon is well-formed but does not verify. The usual cause is a different password on the
	// other machine; it can also be another program or a stranger, which is why the daemon throttles the report.
	KindBadAuth

	// KindPeerTableFull: an authentic peer was not added because MaxPeers peers are already known. It will not receive
	// this node's copies until another peer expires.
	KindPeerTableFull
)

// SetOnUnusable registers the callback for UnusableKind reports. Call before Start.
func (r *Registry) SetOnUnusable(f func(host string, kind UnusableKind, detail string)) {
	r.onUnusable = f
}

// SetOnSendError registers the callback for beacons that could not be sent. It runs on the beaconing goroutine every interval
// while the fault lasts, so the caller throttles. Call before Start.
func (r *Registry) SetOnSendError(f func(dest string, err error)) {
	r.onSendError = f
}

// SetLegacyAuthenticator lets the registry authenticate beacons from the previous protocol
// version, so it can tell the operator an older peer needs upgrading. Optional. Call before Start.
func (r *Registry) SetLegacyAuthenticator(a Authenticator) {
	r.legacyAuth = a
}

// SetAuthenticator makes the registry sign outgoing beacons and drop
// incoming ones that do not verify. Call before Start.
func (r *Registry) SetAuthenticator(a Authenticator) {
	r.auth = a
}

func (r *Registry) Start(ctx context.Context) error {
	if r.id == "" {
		return errors.New("discovery registry id is required")
	}

	if r.tcpAddr == "" {
		return errors.New("discovery TCP address is required")
	}

	if r.listenAddr == "" {
		return errors.New("discovery listen address is required")
	}

	if r.broadcastAddr == "" {
		return errors.New("discovery broadcast address is required")
	}

	listenAddr, err := net.ResolveUDPAddr("udp4", r.listenAddr)
	if err != nil {
		return err
	}

	conn, err := net.ListenUDP("udp4", listenAddr)
	if err != nil {
		return err
	}

	r.mu.Lock()
	r.conn = conn
	r.mu.Unlock()

	go r.broadcastLoop(ctx)
	go r.listenLoop(ctx)
	go r.sweepLoop(ctx)

	return nil
}

func (r *Registry) Close() error {
	var err error

	r.closeOnce.Do(func() {
		r.mu.Lock()
		conn := r.conn
		r.conn = nil
		r.mu.Unlock()

		if conn != nil {
			err = conn.Close()
		}
	})

	return err
}

func (r *Registry) Peers() []Peer {
	r.mu.RLock()
	defer r.mu.RUnlock()

	peers := make([]Peer, 0, len(r.peers))

	for _, peer := range r.peers {
		peers = append(peers, peer)
	}

	return peers
}

func (r *Registry) broadcastLoop(ctx context.Context) {
	ticker := time.NewTicker(BeaconInterval)
	defer ticker.Stop()

	// Announce immediately when discovery starts.
	r.sendBeacon(ctx)

	for {
		select {
		case <-ctx.Done():
			return

		case <-ticker.C:
			r.sendBeacon(ctx)
		}
	}
}

func (r *Registry) sendBeacon(ctx context.Context) {
	select {
	case <-ctx.Done():
		return
	default:
	}

	beacon := Beacon{
		ID:   r.id,
		Addr: r.tcpAddr,
	}

	beacon.Proto = int(protocol.Version)

	if r.auth != nil {
		beacon.TS = r.now().Unix()
		beacon.MAC = hex.EncodeToString(r.auth.Sign(beacon.signingInput()))
	}

	data, err := json.Marshal(beacon)
	if err != nil {
		return
	}

	destination, err := net.ResolveUDPAddr("udp4", r.broadcastAddr)
	if err != nil {
		r.reportSendError(r.broadcastAddr, err)
		return
	}

	r.mu.RLock()
	conn := r.conn
	r.mu.RUnlock()

	if conn == nil {
		return
	}

	if _, err := conn.WriteToUDP(data, destination); err != nil {
		r.reportSendError(r.broadcastAddr, err)
	}
}

func (r *Registry) reportSendError(dest string, err error) {
	if r.onSendError != nil {
		r.onSendError(dest, err)
	}
}

func (r *Registry) listenLoop(ctx context.Context) {
	// One byte larger than the limit so oversized datagrams are detectable
	// (a bigger datagram is truncated to len(buffer)).
	buffer := make([]byte, maxBeaconSize+1)

	for {
		r.mu.RLock()
		conn := r.conn
		r.mu.RUnlock()

		if conn == nil {
			return
		}

		_ = conn.SetReadDeadline(time.Now().Add(500 * time.Millisecond))

		n, src, err := conn.ReadFromUDP(buffer)
		if err != nil {
			if ctx.Err() != nil {
				return
			}

			if netErr, ok := err.(net.Error); ok && netErr.Timeout() {
				continue
			}

			return
		}

		beacon, err := parseBeacon(buffer[:n])
		if err != nil {
			continue
		}

		r.registerBeaconFrom(beacon, src)
	}
}

// registerBeaconFrom registers a beacon received from src.
//
// The advertised host is deliberately discarded: a node that listens on
// ":9090" advertises ":9090", which is meaningless (and dials itself) on
// the receiving machine. Only the port is taken from the beacon; the host
// is the UDP packet's source IP, which is where the peer is reachable.
func (r *Registry) registerBeaconFrom(beacon Beacon, src *net.UDPAddr) {
	if src == nil || src.IP == nil || src.IP.IsUnspecified() || src.IP.IsMulticast() {
		return
	}

	if r.auth != nil {
		switch v, why := r.check(beacon); v {
		case verdictReject:
			return
		case verdictIncompatible:
			if r.onIncompatible != nil {
				r.onIncompatible(src.IP.String(), why)
			}
			return
		case verdictStale:
			if r.onUnusable != nil {
				r.onUnusable(src.IP.String(), KindClockSkew, why)
			}
			return
		case verdictBadAuth:
			if r.onUnusable != nil {
				r.onUnusable(src.IP.String(), KindBadAuth, "")
			}
			return
		}
	}

	_, portStr, err := net.SplitHostPort(beacon.Addr)
	if err != nil {
		return
	}

	port, err := strconv.ParseUint(portStr, 10, 16)
	if err != nil || port == 0 {
		return
	}

	beacon.Addr = net.JoinHostPort(src.IP.String(), strconv.FormatUint(port, 10))

	r.registerBeacon(beacon)
}

type verdict int

const (
	verdictReject       verdict = iota // forged, stale, malformed: ignore silently
	verdictAccept                      // authentic and speaks our protocol version
	verdictIncompatible                // authentic, but speaks another protocol version
	verdictStale                       // authentic, but its timestamp is outside the freshness window
	verdictBadAuth                     // well-formed, but does not verify
)

// check authenticates an incoming beacon and says whether it may be registered.
//
// Residual risk: a beacon replayed within beaconSkew from another host is
// accepted, but it can only make us send (encrypted) data to that host's
// IP for one beacon interval; it cannot inject clipboard content.
//
// An AUTHENTIC beacon from a different protocol version is not registered
// (sending to it could only fail), but it is reported through onIncompatible so
// the operator learns that a peer needs upgrading. The report is trustworthy
// because it required the password to produce.
func (r *Registry) check(b Beacon) (verdict, string) {
	mac, err := hex.DecodeString(b.MAC)
	if err != nil || len(mac) == 0 {
		return verdictReject, ""
	}

	age := r.now().Sub(time.Unix(b.TS, 0))
	fresh := age <= beaconSkew && age >= -beaconSkew

	if r.auth.Verify(b.signingInput(), mac) {
		if !fresh {
			// age > 0: the beacon was stamped in the past, so the PEER's clock is behind ours (or the beacon is an old
			// capture replayed; the wording says so).
			return verdictStale, describeSkew(age)
		}
		switch {
		case b.Proto == int(protocol.Version):
			return verdictAccept, ""
		case b.Proto > int(protocol.Version):
			return verdictIncompatible, fmt.Sprintf("peer speaks a NEWER protocol (version %d, this build speaks %d)", b.Proto, protocol.Version)
		default:
			return verdictIncompatible, fmt.Sprintf("peer speaks an OLDER protocol (version %d, this build speaks %d)", b.Proto, protocol.Version)
		}
	}

	if fresh && r.legacyAuth != nil && r.legacyAuth.Verify(b.legacySigningInput(), mac) {
		return verdictIncompatible, fmt.Sprintf("peer speaks an OLDER protocol (before version 3; this build speaks %d)", protocol.Version)
	}

	return verdictBadAuth, ""
}

// describeSkew words a stale beacon's age for the operator. A genuine peer with a drifted clock and a replayed old
// beacon look the same from here, so the text names both.
func describeSkew(age time.Duration) string {
	dir, d := "behind", age
	if age < 0 {
		dir, d = "ahead of", -age
	}
	size := d.Round(time.Second).String()
	if d >= 2*time.Minute {
		size = fmt.Sprintf("%d minutes", int(d.Round(time.Minute)/time.Minute))
	}
	return fmt.Sprintf("its clock appears to be about %s %s this machine's (sync needs the clocks within %s of each other; "+
		"or this is an old beacon being replayed)", size, dir, beaconSkew)
}

func (r *Registry) registerBeacon(beacon Beacon) {
	if beacon.ID == "" || beacon.Addr == "" {
		return
	}

	// UDP broadcast may be delivered back to the sender.
	// The stable registry ID prevents self-discovery.
	if beacon.ID == r.id {
		return
	}

	peer, isNew, full := r.insertPeer(beacon)

	// Notify OUTSIDE the lock: the callback may call back into the registry.
	if full && r.onUnusable != nil {
		r.onUnusable(hostOf(beacon.Addr), KindPeerTableFull, fmt.Sprintf("%d peers are already known", MaxPeers))
	}

	if isNew && r.onNewPeer != nil {
		r.onNewPeer(peer)
	}
}

// insertPeer records the beacon and reports whether its address is new to the
// registry. When the table is full and the beacon would add a peer, nothing is
// stored and isNew is false.
func (r *Registry) insertPeer(beacon Beacon) (peer Peer, isNew, full bool) {
	now := time.Now()

	r.mu.Lock()
	defer r.mu.Unlock()

	// An address identifies a peer; the node id does not. The id is random per
	// process, so a peer that restarts reappears with a NEW id at the SAME
	// address. Drop any other entry for that address: otherwise the stale one
	// lingers until PeerTTL and the sender delivers every item twice to one
	// host (and a restart in a full table would be refused as a "new" peer).
	replaced := false
	for id, p := range r.peers {
		if p.Addr == beacon.Addr && id != beacon.ID {
			delete(r.peers, id)
			replaced = true
		}
	}

	existing, known := r.peers[beacon.ID]
	if !known && !replaced && len(r.peers) >= MaxPeers {
		return Peer{}, false, true
	}

	peer = Peer{ID: beacon.ID, Addr: beacon.Addr, LastSeen: now}
	r.peers[beacon.ID] = peer

	// New if we have not seen this id at this address; a changed address for a
	// known id counts too.
	isNew = replaced || !known || existing.Addr != beacon.Addr
	return peer, isNew, false
}

// hostOf returns the host part of an address, or the address itself.
func hostOf(addr string) string {
	if h, _, err := net.SplitHostPort(addr); err == nil {
		return h
	}
	return addr
}

func (r *Registry) sweepLoop(ctx context.Context) {
	ticker := time.NewTicker(sweepInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return

		case now := <-ticker.C:
			r.sweep(now)
		}
	}
}

func (r *Registry) sweep(now time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()

	for id, peer := range r.peers {
		if now.Sub(peer.LastSeen) > PeerTTL {
			delete(r.peers, id)
		}
	}
}
