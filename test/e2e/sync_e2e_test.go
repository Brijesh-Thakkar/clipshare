package e2e

import (
	"context"
	"net"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/Brijesh-Thakkar/clipshare/pkg/clipboard"
	clipcrypto "github.com/Brijesh-Thakkar/clipshare/pkg/crypto"
	"github.com/Brijesh-Thakkar/clipshare/pkg/discovery"
	"github.com/Brijesh-Thakkar/clipshare/pkg/protocol"
	syncengine "github.com/Brijesh-Thakkar/clipshare/pkg/sync"
	"github.com/Brijesh-Thakkar/clipshare/pkg/transport"
	"github.com/Brijesh-Thakkar/clipshare/pkg/wire"
)

type mockClipboard struct {
	mu   sync.RWMutex
	item clipboard.Item
}

var _ clipboard.Clipboard = (*mockClipboard)(nil)

func newMockClipboard() *mockClipboard {
	return &mockClipboard{}
}

func (m *mockClipboard) Read(
	ctx context.Context,
	format clipboard.Format,
) (clipboard.Item, error) {
	if err := ctx.Err(); err != nil {
		return clipboard.Item{}, err
	}

	if format != clipboard.FormatText {
		return clipboard.Item{}, clipboard.ErrUnsupported
	}

	m.mu.RLock()
	defer m.mu.RUnlock()

	if len(m.item.Data) == 0 {
		return clipboard.Item{}, clipboard.ErrEmpty
	}

	data := append([]byte(nil), m.item.Data...)

	return clipboard.Item{
		Data:   data,
		Format: m.item.Format,
	}, nil
}

func (m *mockClipboard) Formats(context.Context) ([]clipboard.Format, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if len(m.item.Data) == 0 {
		return nil, clipboard.ErrEmpty
	}
	return []clipboard.Format{m.item.Format}, nil
}

func (m *mockClipboard) Write(
	ctx context.Context,
	item clipboard.Item,
) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	if item.Format != clipboard.FormatText {
		return clipboard.ErrUnsupported
	}

	if len(item.Data) == 0 {
		return clipboard.ErrEmpty
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	m.item = clipboard.Item{
		Data:   append([]byte(nil), item.Data...),
		Format: item.Format,
	}

	return nil
}

func (m *mockClipboard) Set(data []byte) {
	m.mu.Lock()
	defer m.mu.Unlock()

	m.item = clipboard.Item{
		Data:   append([]byte(nil), data...),
		Format: clipboard.FormatText,
	}
}

func (m *mockClipboard) Get() clipboard.Item {
	m.mu.RLock()
	defer m.mu.RUnlock()

	return clipboard.Item{
		Data:   append([]byte(nil), m.item.Data...),
		Format: m.item.Format,
	}
}

type testNode struct {
	id        string
	cipher    *clipcrypto.Cipher
	clipboard *mockClipboard
	engine    *syncengine.Engine
	server    *transport.Server
	registry  *discovery.Registry
	ctx       context.Context
	cancel    context.CancelFunc
	wg        sync.WaitGroup
	tcpAddr   string
	udpAddr   string
	bcastAddr string
}

func newTestNode(t *testing.T, id, password, udpListenAddr, bcastTargetAddr string) *testNode {
	t.Helper()

	board := newMockClipboard()

	cph, err := clipcrypto.NewCipherWithParams(
		password,
		clipcrypto.Params{Time: 1, MemoryKiB: 64, Threads: 1},
	)
	if err != nil {
		t.Fatalf("node %s: cipher: %v", id, err)
	}

	server := transport.NewServer("127.0.0.1:0")

	if err := server.Listen(); err != nil {
		t.Fatalf("node %s: failed to listen on TCP: %v", id, err)
	}

	tcpAddr := server.Addr().String()

	ctx, cancel := context.WithCancel(context.Background())

	registry := discovery.NewRegistry(
		id,
		tcpAddr,
		udpListenAddr,
		bcastTargetAddr,
	)

	registry.SetAuthenticator(cph.BeaconAuth())

	engine := syncengine.NewEngine(
		board,
		50*time.Millisecond,
	)

	return &testNode{
		id:        id,
		cipher:    cph,
		clipboard: board,
		engine:    engine,
		server:    server,
		registry:  registry,
		ctx:       ctx,
		cancel:    cancel,
		tcpAddr:   tcpAddr,
		udpAddr:   udpListenAddr,
		bcastAddr: bcastTargetAddr,
	}
}

func (n *testNode) start(t *testing.T) {
	t.Helper()

	if err := n.registry.Start(n.ctx); err != nil {
		n.cancel()
		t.Fatalf("node %s: failed to start discovery: %v", n.id, err)
	}

	n.wg.Add(1)
	go func() {
		defer n.wg.Done()

		_ = n.server.Serve(n.ctx, func(_ net.Addr, msg protocol.Message) {
			item, _, _, err := wire.OpenItem(n.cipher, msg)
			if err != nil {
				return
			}

			_ = n.engine.OnRemoteItem(n.ctx, item)
		})
	}()

	n.wg.Add(1)
	go func() {
		defer n.wg.Done()

		_ = n.engine.StartWatcher(n.ctx, func(item clipboard.Item, meta syncengine.Meta) {
			msg, err := wire.SealItem(n.cipher, clipcrypto.SenderID{}, item, wire.CopyMeta{CopiedAt: meta.CopiedAt, Seq: meta.Seq})
			if err != nil {
				return
			}

			for _, peer := range n.registry.Peers() {
				sendCtx, cancel := context.WithTimeout(n.ctx, 2*time.Second)
				_ = transport.Send(sendCtx, peer.Addr, msg)
				cancel()
			}
		})
	}()
}

func (n *testNode) stop() {
	n.cancel()
	_ = n.registry.Close()
	n.wg.Wait()
}

func reserveUDPAddr(t *testing.T) string {
	t.Helper()

	addr, err := net.ResolveUDPAddr("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("failed to resolve UDP address: %v", err)
	}

	conn, err := net.ListenUDP("udp4", addr)
	if err != nil {
		t.Fatalf("failed to reserve UDP port: %v", err)
	}

	port := conn.LocalAddr().(*net.UDPAddr).Port

	if err := conn.Close(); err != nil {
		t.Fatalf("failed to release UDP port: %v", err)
	}

	return net.JoinHostPort("127.0.0.1", strconv.Itoa(port))
}

func waitFor(t *testing.T, timeout time.Duration, condition func() bool) {
	t.Helper()

	deadline := time.Now().Add(timeout)

	for time.Now().Before(deadline) {
		if condition() {
			return
		}

		time.Sleep(20 * time.Millisecond)
	}

	t.Fatal("condition was not satisfied before timeout")
}

func TestE2E_TwoNodeSync(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}

	password := "test-password"

	udpAddrA := reserveUDPAddr(t)
	udpAddrB := reserveUDPAddr(t)

	// Node A listens on udpAddrA and sends discovery beacons to Node B's listen address (udpAddrB).
	nodeA := newTestNode(t, "node-a", password, udpAddrA, udpAddrB)
	// Node B listens on udpAddrB and sends discovery beacons to Node A's listen address (udpAddrA).
	nodeB := newTestNode(t, "node-b", password, udpAddrB, udpAddrA)

	t.Cleanup(func() {
		nodeA.stop()
		nodeB.stop()
	})

	nodeA.start(t)
	nodeB.start(t)

	t.Logf("node A TCP address: %s", nodeA.tcpAddr)
	t.Logf("node B TCP address: %s", nodeB.tcpAddr)
	t.Logf("node A UDP listen: %s, broadcast target: %s", nodeA.udpAddr, nodeA.bcastAddr)
	t.Logf("node B UDP listen: %s, broadcast target: %s", nodeB.udpAddr, nodeB.bcastAddr)

	waitFor(t, 5*time.Second, func() bool {
		peersA := nodeA.registry.Peers()
		peersB := nodeB.registry.Peers()

		return len(peersA) > 0 && len(peersB) > 0
	})

	t.Log("both nodes discovered each other")

	message := []byte("HELLO_CLIPSHARE_E2E")

	nodeA.clipboard.Set(message)

	waitFor(t, 2*time.Second, func() bool {
		item := nodeB.clipboard.Get()

		return string(item.Data) == string(message) &&
			item.Format == clipboard.FormatText
	})

	received := nodeB.clipboard.Get()

	if string(received.Data) != string(message) {
		t.Fatalf(
			"node B clipboard mismatch: got %q, want %q",
			string(received.Data),
			string(message),
		)
	}

	if received.Format != clipboard.FormatText {
		t.Fatalf(
			"node B clipboard format mismatch: got %q, want %q",
			received.Format,
			clipboard.FormatText,
		)
	}

	t.Logf(
		"node B successfully received clipboard data: %q",
		string(received.Data),
	)
}
