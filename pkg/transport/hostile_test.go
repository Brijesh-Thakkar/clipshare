package transport

import (
	"context"
	"errors"
	"net"
	"runtime"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Brijesh-Thakkar/clipshare/pkg/protocol"
)

// startServer runs a server with the given limits and returns its address,
// a counter of delivered items, a counter of rejected connections and a
// stop function that asserts a clean shutdown.
func startServer(t *testing.T, l Limits) (addr string, delivered, rejected *atomic.Int32, stop func()) {
	t.Helper()
	addr, delivered, rejected, _, stop = startServerProbe(t, l)
	return addr, delivered, rejected, stop
}

// startServerProbe is startServer that also returns a counter of frame errors
// (admitted connections that did not yield a valid frame). Together with the
// rejected counter these are the POSITIVE events tests wait for, instead of
// sleeping and asserting that nothing happened.
func startServerProbe(t *testing.T, l Limits) (addr string, delivered, rejected, frameErrs *atomic.Int32, stop func()) {
	t.Helper()

	delivered, rejected, frameErrs = new(atomic.Int32), new(atomic.Int32), new(atomic.Int32)
	l.OnReject = func(net.Addr, string) { rejected.Add(1) }
	userHook := l.OnFrameError
	l.OnFrameError = func(a net.Addr, err error) {
		frameErrs.Add(1)
		if userHook != nil {
			userHook(a, err)
		}
	}

	s := NewServer("127.0.0.1:0")
	s.SetLimits(l)
	if err := s.Listen(); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- s.Serve(ctx, func(net.Addr, protocol.Message) { delivered.Add(1) })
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
	return s.Addr().String(), delivered, rejected, frameErrs, stop
}

func legitSend(t *testing.T, addr string) error {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	return Send(ctx, addr, testMessage("ok"))
}

// testMessage is a structurally valid clip message. The transport never looks at the
// body (it is opaque sealed bytes), so these tests do not need a cipher.
func testMessage(body string) protocol.Message {
	return protocol.Message{
		Header: protocol.Header{Version: protocol.Version, Type: protocol.TypeClip, Format: protocol.FormatText, Length: uint32(len(body))},
		Body:   []byte(body),
	}
}

// rawHeader returns the 16 header bytes for h WITHOUT validating them, so tests can
// send headers the parser must refuse.
func rawHeader(h protocol.Header) []byte { return h.Bytes() }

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

	// While the slots are occupied a legitimate frame cannot be delivered. Observe
	// the REFUSAL itself (the reject counter must rise for this very connection),
	// not merely that nothing arrived: absence after a sleep also happens when the
	// connection was never processed.
	rejectedBefore := rejected.Load()
	_ = legitSend(t, addr)
	waitFor(t, "the legitimate connection to be refused while the flood is held",
		func() bool { return rejected.Load() > rejectedBefore })
	if delivered.Load() != 0 {
		t.Fatal("a refused connection was delivered")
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
	_, _ = c.Write(rawHeader(protocol.Header{Version: protocol.Version, Type: protocol.TypeClip, Format: protocol.FormatText, Length: 1025}))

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

	// A well-formed header declaring a ~4 GiB body.
	_, _ = c.Write(rawHeader(protocol.Header{Version: protocol.Version, Type: protocol.TypeClip, Format: protocol.FormatText, Length: 0xFFFFFFFF}))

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
	addr, delivered, rejected, frameErrs, stop := startServerProbe(t, fastLimits())
	defer stop()

	legacy := []byte{0, 0, 0, 5, 1, 'h', 'e', 'l', 'l', 'o', 0, 0, 0, 0, 0, 0} // a pre-v3 frame
	inputs := [][]byte{
		{},               // connect and close
		{0x00},           // 1 byte of a header
		make([]byte, 16), // 16 zero bytes: bad magic
		rawHeader(protocol.Header{Version: protocol.Version, Type: protocol.TypeClip, Format: 0x77, Length: 4}),                             // unknown format
		append(rawHeader(protocol.Header{Version: protocol.Version, Type: protocol.TypeClip, Format: protocol.FormatText, Length: 9}), 'a'), // truncated body
		[]byte("GET / HTTP/1.1\r\nHost: x\r\n\r\n"), // wrong protocol entirely
		rawHeader(protocol.Header{Version: protocol.Version, Type: protocol.TypeClip, Format: protocol.FormatText, Length: 0xFFFFFFFF}), // huge length
		legacy, // old peer
		rawHeader(protocol.Header{Version: 9, Type: protocol.TypeClip, Format: protocol.FormatText, Length: 1}),                                                // newer version
		rawHeader(protocol.Header{Version: protocol.Version, Type: protocol.TypeClip, Format: protocol.FormatText, Flags: protocol.FlagCompressed, Length: 1}), // unsupported flag
	}
	for i, in := range inputs {
		c, err := net.Dial("tcp", addr)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = c.Write(in)
		c.Close() // disconnect mid-message

		// Barrier: do not send the next input until the server has REPORTED a
		// frame error for this one. So every input provably reached the parser and
		// was rejected there, and none was merely skipped or still in flight.
		want := int32(i + 1)
		waitFor(t, "the server to reject hostile input #"+strconv.Itoa(i),
			func() bool { return frameErrs.Load() == want })
	}

	if got := frameErrs.Load(); got != int32(len(inputs)) {
		t.Fatalf("frame errors = %d, want %d (one per hostile input)", got, len(inputs))
	}
	if rejected.Load() != 0 {
		t.Fatalf("%d hostile connections were refused at admission, so they never reached the parser", rejected.Load())
	}
	if delivered.Load() != 0 {
		t.Fatalf("malformed input delivered %d items", delivered.Load())
	}

	// The server is still alive and serves a legitimate peer, and a VALID frame
	// is not counted as an error.
	if err := legitSend(t, addr); err != nil {
		t.Fatalf("server died or wedged after hostile input: %v", err)
	}
	waitFor(t, "legit item delivered", func() bool { return delivered.Load() == 1 })
	if got := frameErrs.Load(); got != int32(len(inputs)) {
		t.Fatalf("a valid frame was counted as a frame error: %d", got)
	}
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

	// Each input has its own, specific refusal reason.
	want := []error{
		protocol.ErrTruncated,          // nothing sent
		protocol.ErrBadMagic,           // 16 zero bytes
		protocol.ErrUnknownFormat,      // format id 0x77
		protocol.ErrPayloadTooLarge,    // ~4 GiB declared
		protocol.ErrLegacyFrame,        // an old peer
		protocol.ErrUnsupportedVersion, // a newer peer
		protocol.ErrUnsupportedFlags,   // compressed flag
	}
	inputs := [][]byte{
		{},
		make([]byte, 16),
		rawHeader(protocol.Header{Version: protocol.Version, Type: protocol.TypeClip, Format: 0x77, Length: 4}),
		rawHeader(protocol.Header{Version: protocol.Version, Type: protocol.TypeClip, Format: protocol.FormatText, Length: 0xFFFFFFFF}),
		{0, 0, 0, 5, 1, 'h', 'e', 'l', 'l', 'o', 0, 0, 0, 0, 0, 0},
		rawHeader(protocol.Header{Version: 9, Type: protocol.TypeClip, Format: protocol.FormatText, Length: 1}),
		rawHeader(protocol.Header{Version: protocol.Version, Type: protocol.TypeClip, Format: protocol.FormatText, Flags: protocol.FlagCompressed, Length: 1}),
	}

	for i, in := range inputs {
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
	for i, w := range want {
		if !errors.Is(errs[i], w) {
			t.Fatalf("input #%d reported as %v, want %v", i, errs[i], w)
		}
	}
	if delivered.Load() != 0 {
		t.Fatal("an invalid frame was delivered")
	}

	// A VALID frame must not be reported as an error.
	if err := legitSend(t, addr); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "valid frame delivered", func() bool { return delivered.Load() == 1 })
	if len(errs) != len(want) {
		t.Fatalf("a valid frame raised an error callback: %d calls", len(errs))
	}
}
