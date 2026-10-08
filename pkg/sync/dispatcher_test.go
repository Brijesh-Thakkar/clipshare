package sync

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/Brijesh-Thakkar/clipshare/pkg/clipboard"
)

// fakeNet is a controllable peer set plus a recording sender.
type fakeNet struct {
	mu        sync.Mutex
	peers     []string
	delivered int // what send reports; -1 means "len(peers)"
	sent      []sendRecord
	onSend    func()
	rejected  int    // peers that refuse the copy (delivered is then 0)
	reason    string // what they say
}

type sendRecord struct {
	peers []string
	data  string
}

func (f *fakeNet) setPeers(p ...string) { f.mu.Lock(); f.peers = p; f.mu.Unlock() }
func (f *fakeNet) setDelivered(n int)   { f.mu.Lock(); f.delivered, f.rejected = n, 0; f.mu.Unlock() }
func (f *fakeNet) setRejecting(n int, why string) {
	f.mu.Lock()
	f.delivered, f.rejected, f.reason = 0, n, why
	f.mu.Unlock()
}

func (f *fakeNet) peerList() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.peers...)
}

func (f *fakeNet) send(_ context.Context, peers []string, item clipboard.Item, meta Meta) SendResult {
	f.mu.Lock()
	f.sent = append(f.sent, sendRecord{append([]string(nil), peers...), string(item.Data)})
	n := f.delivered
	if n < 0 {
		n = len(peers)
	}
	hook := f.onSend
	rej, why := f.rejected, f.reason
	f.mu.Unlock()
	if hook != nil {
		hook()
	}
	return SendResult{Delivered: n, Rejected: rej, Reason: why}
}

func (f *fakeNet) payloads() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, s := range f.sent {
		out = append(out, s.data)
	}
	return out
}

func txt(s string) clipboard.Item {
	return clipboard.Item{Data: []byte(s), Format: clipboard.FormatText}
}

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) now() time.Time          { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *clock) advance(d time.Duration) { c.mu.Lock(); c.t = c.t.Add(d); c.mu.Unlock() }

func newTestDispatcher(f *fakeNet, c *clock) *Dispatcher {
	f.delivered = -1
	d := NewDispatcher(f.peerList, f.send, 30*time.Second)
	d.now = c.now
	return d
}

func eq(t *testing.T, got, want []string) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("got %q, want %q", got, want)
	}
	for i := range got {
		if got[i] != want[i] {
			t.Fatalf("got %q, want %q", got, want)
		}
	}
}

// The reported bug: copy BEFORE discovery, peer appears afterwards.
func TestEarlyCopyIsDeliveredWhenAPeerAppears(t *testing.T) {
	f, c := &fakeNet{}, &clock{t: time.Unix(1e9, 0)}
	d := newTestDispatcher(f, c)
	ctx := context.Background()

	d.OnLocalChange(ctx, txt("early"), Meta{})
	eq(t, f.payloads(), nil) // nobody to send to yet

	c.advance(2 * time.Second)
	f.setPeers("10.0.0.2:9090")
	if !d.Flush(ctx) {
		t.Fatal("held item was not delivered once a peer appeared")
	}
	eq(t, f.payloads(), []string{"early"})

	// Delivered once only: another peer event must not resend it.
	if d.Flush(ctx) {
		t.Fatal("item was delivered twice")
	}
	eq(t, f.payloads(), []string{"early"})
}

// Several copies before discovery: this is a slot, not a queue. Only the most
// recent copy is meaningful; older ones must never be delivered.
func TestOnlyTheLatestEarlyCopyIsKept(t *testing.T) {
	f, c := &fakeNet{}, &clock{t: time.Unix(1e9, 0)}
	d := newTestDispatcher(f, c)
	ctx := context.Background()

	for _, s := range []string{"one", "two", "three"} {
		d.OnLocalChange(ctx, txt(s), Meta{})
	}
	f.setPeers("10.0.0.2:9090")
	d.Flush(ctx)

	eq(t, f.payloads(), []string{"three"})
}

// If nobody ever appears the item must not be kept forever.
func TestHeldItemExpiresAfterTheTTL(t *testing.T) {
	f, c := &fakeNet{}, &clock{t: time.Unix(1e9, 0)}
	d := newTestDispatcher(f, c)
	ctx := context.Background()

	d.OnLocalChange(ctx, txt("stale"), Meta{})
	c.advance(30*time.Second + time.Second)

	f.setPeers("10.0.0.2:9090")
	if d.Flush(ctx) {
		t.Fatal("an expired item was delivered")
	}
	eq(t, f.payloads(), nil)

	if d.hasHeld() {
		t.Fatal("expired item is still held in memory")
	}
}

func TestItemJustInsideTheTTLIsStillDelivered(t *testing.T) {
	f, c := &fakeNet{}, &clock{t: time.Unix(1e9, 0)}
	d := newTestDispatcher(f, c)
	ctx := context.Background()

	d.OnLocalChange(ctx, txt("fresh"), Meta{})
	c.advance(30 * time.Second)
	f.setPeers("10.0.0.2:9090")
	d.Flush(ctx)
	eq(t, f.payloads(), []string{"fresh"})
}

func TestWithPeersPresentItemsGoOutImmediatelyAndNothingIsHeld(t *testing.T) {
	f, c := &fakeNet{}, &clock{t: time.Unix(1e9, 0)}
	d := newTestDispatcher(f, c)
	f.setPeers("10.0.0.2:9090", "10.0.0.3:9090")

	d.OnLocalChange(context.Background(), txt("now"), Meta{})

	eq(t, f.payloads(), []string{"now"})
	if got := f.sent[0].peers; len(got) != 2 {
		t.Fatalf("sent to %v, want both peers", got)
	}
	if d.hasHeld() {
		t.Fatal("a delivered item was also held")
	}
}

// A peer that is listed but unreachable (delivered == 0) must not swallow the
// copy: it is held and sent when a working peer appears.
func TestItemIsHeldWhenNoPeerCouldBeReached(t *testing.T) {
	f, c := &fakeNet{}, &clock{t: time.Unix(1e9, 0)}
	d := newTestDispatcher(f, c)
	ctx := context.Background()

	f.setPeers("10.0.0.2:9090")
	f.setDelivered(0) // peer is in the table but down
	d.OnLocalChange(ctx, txt("unreachable-first"), Meta{})
	eq(t, f.payloads(), []string{"unreachable-first"}) // it was attempted
	if !d.hasHeld() {
		t.Fatal("item not held after a delivery to nobody")
	}

	f.setDelivered(-1)
	f.setPeers("10.0.0.3:9090")
	d.Flush(ctx)
	eq(t, f.payloads(), []string{"unreachable-first", "unreachable-first"})
	if d.hasHeld() {
		t.Fatal("item still held after a successful delivery")
	}
}

// A newer copy supersedes a held one: the old item must never be delivered.
func TestNewerCopySupersedesTheHeldItem(t *testing.T) {
	f, c := &fakeNet{}, &clock{t: time.Unix(1e9, 0)}
	d := newTestDispatcher(f, c)
	ctx := context.Background()

	d.OnLocalChange(ctx, txt("old"), Meta{}) // held, no peers
	f.setPeers("10.0.0.2:9090")
	d.OnLocalChange(ctx, txt("new"), Meta{}) // peers exist: sent now, supersedes "old"
	d.Flush(ctx)

	eq(t, f.payloads(), []string{"new"})
}

// The held copy must not alias the caller's buffer.
func TestHeldItemIsACopy(t *testing.T) {
	f, c := &fakeNet{}, &clock{t: time.Unix(1e9, 0)}
	d := newTestDispatcher(f, c)

	buf := []byte("original")
	d.OnLocalChange(context.Background(), clipboard.Item{Data: buf, Format: clipboard.FormatText}, Meta{})
	copy(buf, "MUTATED!")

	f.setPeers("10.0.0.2:9090")
	d.Flush(context.Background())
	eq(t, f.payloads(), []string{"original"})
}

// Sends are serialized. Without that, a flush of an OLD held item could race
// with a NEWER copy and land at the peer after it, leaving the peer holding the
// older clipboard. Run under -race.
func TestFlushNeverDeliversAnOlderItemAfterANewerOne(t *testing.T) {
	for i := 0; i < 200; i++ {
		f, c := &fakeNet{}, &clock{t: time.Unix(1e9, 0)}
		d := newTestDispatcher(f, c)
		ctx := context.Background()

		d.OnLocalChange(ctx, txt("old"), Meta{}) // held
		f.setPeers("10.0.0.2:9090")

		var wg sync.WaitGroup
		wg.Add(2)
		go func() { defer wg.Done(); d.Flush(ctx) }()
		go func() { defer wg.Done(); d.OnLocalChange(ctx, txt("new"), Meta{}) }()
		wg.Wait()

		got := f.payloads()
		// The only forbidden order is new followed by old.
		seenNew := false
		for _, s := range got {
			if s == "new" {
				seenNew = true
			}
			if s == "old" && seenNew {
				t.Fatalf("iteration %d: old item delivered after the new one: %q", i, got)
			}
		}
		if len(got) == 0 || got[len(got)-1] != "new" {
			t.Fatalf("iteration %d: the newest item was not last: %q", i, got)
		}
	}
}

// Run delivers when told a peer appeared, off the caller's goroutine, and
// exits on cancellation without leaking.
func TestRunFlushesOnPeerAppearedAndStopsOnCancel(t *testing.T) {
	f, c := &fakeNet{}, &clock{t: time.Unix(1e9, 0)}
	d := newTestDispatcher(f, c)

	delivered := make(chan struct{}, 1)
	f.onSend = func() { delivered <- struct{}{} }

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { d.Run(ctx); close(done) }()

	d.OnLocalChange(ctx, txt("held"), Meta{})
	f.setPeers("10.0.0.2:9090")
	d.PeerAppeared() // must not block, even called many times
	d.PeerAppeared()
	d.PeerAppeared()

	select {
	case <-delivered:
	case <-time.After(10 * time.Second):
		t.Fatal("Run did not deliver after PeerAppeared")
	}

	cancel()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("Run did not stop after cancellation")
	}
	eq(t, f.payloads(), []string{"held"})
}
