package sync

import (
	"context"
	"math/rand"
	"testing"
	"time"

	"github.com/Brijesh-Thakkar/clipshare/pkg/clipboard"
)

// node is a simulated machine: an engine on a fake clipboard with an identity.
type node struct {
	board *fakeClipboard
	e     *Engine
	id    [8]byte
}

func newNode(id byte, clk *testClock) *node {
	b := &fakeClipboard{}
	e := NewEngine(b, time.Hour)
	e.now = clk.Now
	n := &node{board: b, e: e, id: [8]byte{id}}
	e.SetIdentity(n.id)
	return n
}

func (n *node) content(t *testing.T) string {
	t.Helper()
	got, err := n.board.Read(context.Background(), clipboard.FormatText)
	if err != nil {
		return ""
	}
	return string(got.Data)
}

// userCopies models the user copying on this node at the clock's current time: the clipboard changes
// and the engine detects it.
func (n *node) userCopies(s string) (clipboard.Item, Meta) {
	it := text(s)
	_ = n.board.Write(context.Background(), it)
	return it, n.e.noteLocalCopy()
}

func apply(t *testing.T, n *node, it clipboard.Item, from [8]byte, m Meta) Result {
	t.Helper()
	res, err := n.e.ApplyRemote(context.Background(), it, from, m)
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func TestAnOlderRemoteItemLosesToANewerLocalCopy(t *testing.T) {
	clk := &testClock{t: time.Unix(1_800_000_000, 0)}
	n := newNode(1, clk)

	n.userCopies("local, copied now")

	older := Meta{CopiedAt: clk.Now().Add(-5 * time.Second)}
	if res := apply(t, n, text("remote, older"), [8]byte{2}, older); res != Superseded {
		t.Fatalf("result = %v, want superseded", res)
	}
	if got := n.content(t); got != "local, copied now" {
		t.Fatalf("an older remote item overwrote the clipboard: %q", got)
	}
}

func TestANewerRemoteItemBeatsAnOlderLocalCopy(t *testing.T) {
	clk := &testClock{t: time.Unix(1_800_000_000, 0)}
	n := newNode(1, clk)
	n.userCopies("local, copied now")

	newer := Meta{CopiedAt: clk.Now().Add(5 * time.Second)}
	if res := apply(t, n, text("remote, newer"), [8]byte{2}, newer); res != Applied {
		t.Fatalf("result = %v, want applied", res)
	}
	if got := n.content(t); got != "remote, newer" {
		t.Fatalf("got %q", got)
	}
}

// Items can arrive out of order (a held item is flushed late). The newest copy must still win.
func TestOutOfOrderRemoteItemsDoNotRegress(t *testing.T) {
	clk := &testClock{t: time.Unix(1_800_000_000, 0)}
	n := newNode(1, clk)
	base := clk.Now()

	if res := apply(t, n, text("second copy"), [8]byte{2}, Meta{CopiedAt: base.Add(2 * time.Second)}); res != Applied {
		t.Fatal(res)
	}
	if res := apply(t, n, text("first copy"), [8]byte{2}, Meta{CopiedAt: base.Add(1 * time.Second)}); res != Superseded {
		t.Fatalf("the older item arriving late was applied (result %v)", res)
	}
	if got := n.content(t); got != "second copy" {
		t.Fatalf("got %q", got)
	}
}

// Within one millisecond the node label decides, then the counter. Deterministic, never "whoever arrived last".
func TestTiesAreBrokenBySenderThenCounter(t *testing.T) {
	clk := &testClock{t: time.Unix(1_800_000_000, 0)}
	at := clk.Now()

	cases := []struct {
		name         string
		self         byte
		from         byte
		selfSeq, seq uint64
		want         Result
	}{
		{"higher sender label wins", 1, 2, 0, 0, Applied},
		{"lower sender label loses", 2, 1, 0, 0, Superseded},
		{"same sender, higher counter wins", 5, 5, 1, 9, Applied},
		{"same sender, lower counter loses", 5, 5, 9, 1, Superseded},
		{"identical stamp is not newer", 5, 5, 3, 3, Superseded},
	}
	for _, tc := range cases {
		n := newNode(tc.self, clk)
		n.e.cur, n.e.hasCur = newStamp(n.id, Meta{CopiedAt: at, Seq: tc.selfSeq}), true
		_ = n.board.Write(context.Background(), text("local"))

		if res := apply(t, n, text("remote"), [8]byte{tc.from}, Meta{CopiedAt: at, Seq: tc.seq}); res != tc.want {
			t.Errorf("%s: result = %v, want %v", tc.name, res, tc.want)
		}
	}
}

// THE PROPERTY: two machines copy at about the same time; they exchange items in either order and both
// end with the SAME clipboard, the one with the newest stamp.
func TestSimultaneousCopiesConvergeOnBothMachines(t *testing.T) {
	rng := rand.New(rand.NewSource(7))
	base := time.Unix(1_800_000_000, 0)

	for i := 0; i < 500; i++ {
		clkA, clkB := &testClock{t: base}, &testClock{t: base}
		a, b := newNode(byte(1+rng.Intn(3)), clkA), newNode(byte(1+rng.Intn(3)), clkB)

		// Copy times within a few milliseconds of each other, sometimes identical.
		clkA.Advance(time.Duration(rng.Intn(4)) * time.Millisecond)
		clkB.Advance(time.Duration(rng.Intn(4)) * time.Millisecond)

		itemA, metaA := a.userCopies("from A")
		itemB, metaB := b.userCopies("from B")

		// The two deliveries happen in a random order, possibly with one node processing both
		// its own and its peer's item before the other does anything.
		if rng.Intn(2) == 0 {
			apply(t, b, itemA, a.id, metaA)
			apply(t, a, itemB, b.id, metaB)
		} else {
			apply(t, a, itemB, b.id, metaB)
			apply(t, b, itemA, a.id, metaA)
		}

		wantWinner := "from A"
		if newStamp(b.id, metaB).after(newStamp(a.id, metaA)) {
			wantWinner = "from B"
		}
		// If the two stamps are exactly equal (same label, time and counter) neither is newer; both
		// machines keep their own and that is the one irreducible case, excluded by distinct labels below.
		if a.id == b.id && metaA == metaB {
			continue
		}

		if ca, cb := a.content(t), b.content(t); ca != cb || ca != wantWinner {
			t.Fatalf("iteration %d: A=%q B=%q, both should be %q (stamps A=%+v/%d B=%+v/%d)",
				i, ca, cb, wantWinner, metaA, a.id[0], metaB, b.id[0])
		}
	}
}

// A failed clipboard write must not claim the copy: the same item can be applied again.
func TestAFailedWriteDoesNotAdvanceTheNewestCopy(t *testing.T) {
	clk := &testClock{t: time.Unix(1_800_000_000, 0)}
	board := &failingClipboard{err: context.DeadlineExceeded}
	e := NewEngine(board, time.Hour)
	e.now = clk.Now

	m := Meta{CopiedAt: clk.Now()}
	if _, err := e.ApplyRemote(context.Background(), text("x"), [8]byte{2}, m); err == nil {
		t.Fatal("expected the write error")
	}
	if e.hasCur {
		t.Fatal("a failed write recorded the item as the newest copy")
	}
}

// The convenience entry point used before conflict resolution existed still applies unconditionally.
func TestOnRemoteItemStillAlwaysApplies(t *testing.T) {
	clk := &testClock{t: time.Unix(1_800_000_000, 0)}
	n := newNode(1, clk)
	n.userCopies("local")

	clk.Advance(time.Second)
	if err := n.e.OnRemoteItem(context.Background(), text("remote")); err != nil {
		t.Fatal(err)
	}
	if got := n.content(t); got != "remote" {
		t.Fatalf("got %q", got)
	}
}

// Local copies are stamped when DETECTED with an increasing counter, and the stamp is what is handed to the
// callback.
func TestLocalCopiesCarryAnIncreasingStamp(t *testing.T) {
	board := newNotifyClipboard()
	e, clk := eventEngine(board)
	e.SetIdentity([8]byte{9})

	received := make(chan Meta, 8)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = e.StartWatcher(ctx, func(_ clipboard.Item, m Meta) { received <- m }) }()

	_ = board.Write(ctx, text("one"))
	board.fire(t, "1")
	m1 := <-received

	clk.Advance(5 * time.Second)
	_ = board.Write(ctx, text("two"))
	board.fire(t, "2")
	m2 := <-received

	if !m2.CopiedAt.After(m1.CopiedAt) || m2.Seq != m1.Seq+1 {
		t.Fatalf("stamps not increasing: %+v then %+v", m1, m2)
	}
}
