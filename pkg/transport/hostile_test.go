package transport

import (
	"context"
	"encoding/binary"
	"errors"
	"net"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Brijesh-Thakkar/clipshare/pkg/clipboard"
	"github.com/Brijesh-Thakkar/clipshare/pkg/protocol"
)

// startServer runs a server with the given limits and returns its address,
// a counter of delivered items, a counter of rejected connections and a
// stop function that asserts a clean shutdown.
func startServer(t *testing.T, l Limits) (addr string, delivered, rejected *atomic.Int32, stop func()) {
	t.Helper()

	delivered, rejected = new(atomic.Int32), new(atomic.Int32)
	l.OnReject = func(net.Addr, string) { rejected.Add(1) }

	s := NewServer("127.0.0.1:0")
	s.SetLimits(l)
	if err := s.Listen(); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- s.Serve(ctx, func(clipboard.Item) { delivered.Add(1) })
	}()

	stop = func() {
		t.Helper()
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("Serve returned %v", err)
			}
		case <-time.After(3 * time.Second):
			t.Error("Serve did not return after cancel (leaked handler goroutine?)")
		}
	}
	return s.Addr().String(), delivered, rejected, stop
}

func legitSend(t *testing.T, addr string) error {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	return Send(ctx, addr, clipboard.Item{Data: []byte("ok"), Format: clipboard.FormatText})
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func fastLimits() Limits {
	l := DefaultLimits()
	l.ReadTimeout = 300 * time.Millisecond
	l.BurstPerIP = 1000
	l.RatePerIP = 1000
	return l
}

// A hostile peer opens connections and sends nothing. It must not be able to
// hold more than the configured number of slots, and the server must recover
// once the read deadline reaps the idle connections.
func TestIdleConnectionFloodIsCappedAndRecovers(t *testing.T) {
	l := fastLimits()
	l.MaxConns, l.MaxConnsPerIP = 4, 4
	addr, delivered, rejected, stop := startServer(t, l)
	defer stop()

	var held []net.Conn
	for i := 0; i < 20; i++ {
		c, err := net.Dial("tcp", addr)
		if err != nil {
			t.Fatal(err)
		}
		held = append(held, c)
	}
	defer func() {
		for _, c := range held {
			c.Close()
		}
	}()

	waitFor(t, "excess connections to be rejected", func() bool { return rejected.Load() >= 16 })

	// While the slots are occupied a legitimate frame cannot be delivered...
	_ = legitSend(t, addr)
	time.Sleep(50 * time.Millisecond)
	if delivered.Load() != 0 {
		t.Fatal("expected legit peer to be starved only while the flood is held")
	}

	// ...but the read deadline reaps the idle connections and service resumes.
	waitFor(t, "recovery after deadline", func() bool {
		return legitSend(t, addr) == nil && delivered.Load() >= 1
	})
}

func TestSlowDripSenderIsCutOffByDeadline(t *testing.T) {
	addr, delivered, _, stop := startServer(t, fastLimits())
	defer stop()

	c, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	// Valid header claiming 1 KiB, then one byte every 100 ms.
	var hdr [5]byte
	binary.BigEndian.PutUint32(hdr[:4], 1025)
	hdr[4] = protocol.TypeFormatText
	_, _ = c.Write(hdr[:])

	start := time.Now()
	closed := false
	for i := 0; i < 30 && !closed; i++ {
		time.Sleep(100 * time.Millisecond)
		if _, err := c.Write([]byte{'x'}); err != nil {
			closed = true
		}
	}
	if !closed {
		// Writes can succeed into the kernel buffer after close; confirm via read.
		_ = c.SetReadDeadline(time.Now().Add(time.Second))
		if _, err := c.Read(make([]byte, 1)); err == nil {
			t.Fatal("slow sender was not disconnected")
		}
	}
	if time.Since(start) > 2*time.Second {
		t.Fatalf("slow sender survived %v; deadline is 300ms", time.Since(start))
	}
	if delivered.Load() != 0 {
		t.Fatal("incomplete frame must never be delivered")
	}
}

func TestOversizedDeclaredLengthIsRejectedWithoutDelivery(t *testing.T) {
	addr, delivered, _, stop := startServer(t, fastLimits())
	defer stop()

	c, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	var hdr [5]byte
	binary.BigEndian.PutUint32(hdr[:4], 0xFFFFFFFF) // ~4 GiB
	hdr[4] = protocol.TypeFormatText
	_, _ = c.Write(hdr[:])

	_ = c.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, err := c.Read(make([]byte, 1)); err == nil {
		t.Fatal("server should close a connection that declares an oversized frame")
	}
	if delivered.Load() != 0 {
		t.Fatal("oversized frame delivered")
	}
	if err := legitSend(t, addr); err != nil {
		t.Fatalf("server must keep serving after hostile input: %v", err)
	}
}

func TestGarbageAndTruncatedInputNeverPanicOrDeliver(t *testing.T) {
	addr, delivered, _, stop := startServer(t, fastLimits())
	defer stop()

	inputs := [][]byte{
		{},                                // connect and close
		{0x00},                            // 1 byte of length
		{0, 0, 0, 0},                      // zero length
		{0, 0, 0, 5, 0x7f, 1, 2, 3, 4},    // unknown format
		{0, 0, 0, 9, 0x01, 'a'},           // truncated body
		[]byte("GET / HTTP/1.1\r\n\r\n"),  // wrong protocol entirely
		{0xff, 0xff, 0xff, 0xff, 1, 1, 1}, // huge length
	}
	for _, in := range inputs {
		c, err := net.Dial("tcp", addr)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = c.Write(in)
		c.Close() // disconnect mid-message
	}

	time.Sleep(100 * time.Millisecond)
	if delivered.Load() != 0 {
		t.Fatalf("malformed input delivered %d items", delivered.Load())
	}
	if err := legitSend(t, addr); err != nil {
		t.Fatalf("server died or wedged after hostile input: %v", err)
	}
	waitFor(t, "legit item delivered", func() bool { return delivered.Load() == 1 })
}

func TestRateLimitRejectsBurstThenRefills(t *testing.T) {
	clock := time.Unix(1_000_000, 0)
	g := newConnGuard(Limits{MaxConns: 100, MaxConnsPerIP: 100, RatePerIP: 2, BurstPerIP: 3}, func() time.Time { return clock })

	for i := 0; i < 3; i++ {
		rel, why := g.admit("10.0.0.9")
		if rel == nil {
			t.Fatalf("burst connection %d refused: %s", i, why)
		}
		rel()
	}
	if rel, _ := g.admit("10.0.0.9"); rel != nil {
		t.Fatal("4th immediate connection should be rate limited")
	}
	// Another peer is unaffected.
	if rel, why := g.admit("10.0.0.10"); rel == nil {
		t.Fatalf("unrelated peer refused: %s", why)
	}

	clock = clock.Add(time.Second) // refills 2 tokens
	for i := 0; i < 2; i++ {
		rel, why := g.admit("10.0.0.9")
		if rel == nil {
			t.Fatalf("refilled token %d refused: %s", i, why)
		}
		rel()
	}
	if rel, _ := g.admit("10.0.0.9"); rel != nil {
		t.Fatal("bucket should be empty again")
	}
}

func TestPerIPCapStopsOnePeerTakingEverySlot(t *testing.T) {
	g := newConnGuard(Limits{MaxConns: 8, MaxConnsPerIP: 2, RatePerIP: 100, BurstPerIP: 100}, time.Now)

	var rels []func()
	for i := 0; i < 2; i++ {
		rel, why := g.admit("10.0.0.9")
		if rel == nil {
			t.Fatal(why)
		}
		rels = append(rels, rel)
	}
	if rel, _ := g.admit("10.0.0.9"); rel != nil {
		t.Fatal("third concurrent connection from one IP must be refused")
	}
	if rel, why := g.admit("10.0.0.10"); rel == nil {
		t.Fatalf("other peers must still get slots: %s", why)
	}
	rels[0]()
	if rel, why := g.admit("10.0.0.9"); rel == nil {
		t.Fatalf("slot should be free after release: %s", why)
	}
}

func TestTrackingTableIsBounded(t *testing.T) {
	clock := time.Unix(1_000_000, 0)
	g := newConnGuard(Limits{MaxConns: 1 << 30, MaxConnsPerIP: 1, RatePerIP: 1, BurstPerIP: 1}, func() time.Time { return clock })

	for i := 0; i < maxTrackedIPs; i++ {
		rel, why := g.admit(net.IPv4(10, byte(i>>16), byte(i>>8), byte(i)).String())
		if rel == nil {
			t.Fatalf("%d: %s", i, why)
		}
		rel()
	}
	if rel, _ := g.admit("192.168.0.1"); rel != nil {
		t.Fatal("table should refuse new sources when full of recent ones")
	}
	clock = clock.Add(2 * idleIPTTL)
	if rel, why := g.admit("192.168.0.1"); rel == nil {
		t.Fatalf("idle entries should be purged: %s", why)
	}
}

func TestServeLeavesNoGoroutinesBehind(t *testing.T) {
	before := runtime.NumGoroutine()

	addr, _, _, stop := startServer(t, fastLimits())
	var held []net.Conn
	for i := 0; i < 3; i++ { // handlers blocked in Read
		c, err := net.Dial("tcp", addr)
		if err != nil {
			t.Fatal(err)
		}
		held = append(held, c)
	}
	time.Sleep(50 * time.Millisecond)
	stop() // must close the blocked handlers and wait for them
	for _, c := range held {
		c.Close()
	}

	waitFor(t, "goroutines to drain", func() bool { return runtime.NumGoroutine() <= before+1 })
}

// OnFrameError is the positive signal that hostile input was processed and
// rejected (rather than merely not noticed). Every invalid frame must produce
// exactly one call, with a descriptive error.
func TestOnFrameErrorFiresForEveryInvalidFrame(t *testing.T) {
	var (
		mu   sync.Mutex
		errs []error
	)
	l := fastLimits()
	l.OnFrameError = func(_ net.Addr, err error) {
		mu.Lock()
		errs = append(errs, err)
		mu.Unlock()
	}
	addr, delivered, _, stop := startServer(t, l)
	defer stop()

	count := func() int { mu.Lock(); defer mu.Unlock(); return len(errs) }

	var huge [5]byte
	binary.BigEndian.PutUint32(huge[:4], 0xFFFFFFFF)
	huge[4] = protocol.TypeFormatText

	for i, in := range [][]byte{{}, {0, 0, 0, 0}, {0, 0, 0, 5, 0x7f, 1, 2, 3, 4}, huge[:]} {
		c, err := net.Dial("tcp", addr)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = c.Write(in)
		c.Close()
		waitFor(t, "frame error to be reported", func() bool { return count() == i+1 })
	}

	mu.Lock()
	defer mu.Unlock()
	if !errors.Is(errs[3], protocol.ErrPayloadTooLarge) {
		t.Fatalf("oversized frame reported as %v, want ErrPayloadTooLarge", errs[3])
	}
	if !errors.Is(errs[2], protocol.ErrUnknownFormat) {
		t.Fatalf("unknown format reported as %v", errs[2])
	}
	if delivered.Load() != 0 {
		t.Fatal("an invalid frame was delivered")
	}

	// A VALID frame must not be reported as an error.
	if err := legitSend(t, addr); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "valid frame delivered", func() bool { return delivered.Load() == 1 })
	if len(errs) != 4 {
		t.Fatalf("a valid frame raised an error callback: %d calls", len(errs))
	}
}
