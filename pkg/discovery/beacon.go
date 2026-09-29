package discovery

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"strconv"
	"sync"
	"time"
)

const (
	BeaconInterval = 3 * time.Second
	PeerTTL        = 10 * time.Second

	sweepInterval = time.Second
)

type Beacon struct {
	ID   string `json:"id"`
	Addr string `json:"addr"`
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
	}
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

	data, err := json.Marshal(beacon)
	if err != nil {
		return
	}

	destination, err := net.ResolveUDPAddr("udp4", r.broadcastAddr)
	if err != nil {
		return
	}

	r.mu.RLock()
	conn := r.conn
	r.mu.RUnlock()

	if conn == nil {
		return
	}

	_, _ = conn.WriteToUDP(data, destination)
}

func (r *Registry) listenLoop(ctx context.Context) {
	buffer := make([]byte, 64*1024)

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

		var beacon Beacon

		if err := json.Unmarshal(buffer[:n], &beacon); err != nil {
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
	if src == nil {
		return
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

func (r *Registry) registerBeacon(beacon Beacon) {
	if beacon.ID == "" || beacon.Addr == "" {
		return
	}

	// UDP broadcast may be delivered back to the sender.
	// The stable registry ID prevents self-discovery.
	if beacon.ID == r.id {
		return
	}

	now := time.Now()

	r.mu.Lock()
	defer r.mu.Unlock()

	r.peers[beacon.ID] = Peer{
		ID:       beacon.ID,
		Addr:     beacon.Addr,
		LastSeen: now,
	}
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
