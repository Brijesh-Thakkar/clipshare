package e2e

import (
	"fmt"
	"testing"
	"time"
)

// Found by the network-namespace harness on real hardware: a watcher that read the clipboard just BEFORE a
// remote item was applied reported that stale read as a new local copy, stamped newer than the remote item,
// and sent it back, so the machines ended up disagreeing (and the receiver skipped the pending fetch of the
// real item as "older"). The race window is the duration of one clipboard read; here B's fake xclip takes
// 300 ms to answer a read, so most applies land inside a read in progress. Over several rounds the stale read is
// certain to happen if the protection is missing, and the assertion is positive: both machines must CONVERGE on
// the new item (with the bug, A is overwritten by the stale one and they never agree).
func TestARemoteItemIsNotOverwrittenByAReadThatStartedBeforeItArrived(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping daemon process test in short mode")
	}
	dir := t.TempDir()
	bin := buildDaemon(t, dir)

	ta, ua := freeTCPPort(t), freeUDPPort(t)
	tb, ub := freeTCPPort(t), freeUDPPort(t)
	a := startLoopbackNode(t, bin, dir, "a", ta, ua, ub)
	b := startLoopbackNodeEnv(t, bin, dir, "b", tb, ub, ua, "FAKE_READ_DELAY=0.3")

	// Discovery and a first agreed value.
	for i := 0; i < 30 && !(a.clip() == b.clip() && a.clip() != ""); i++ {
		a.setClip(t, fmt.Sprintf("warm-up-%d", i))
		time.Sleep(time.Second)
	}
	if a.clip() != b.clip() || a.clip() == "" {
		t.Fatalf("the nodes never agreed on a first value: %q vs %q", a.clip(), b.clip())
	}

	for round := 0; round < 6; round++ {
		next := fmt.Sprintf("round-%d-the-item-that-must-win", round)
		a.setClip(t, next)
		eventually(t, "both machines to hold "+next, 20*time.Second, func() bool {
			return a.clip() == next && b.clip() == next
		})

		// The stale read finishes up to one read (300 ms) after the apply and is then sent back, so give B two full
		// poll cycles and require that the agreement still holds. This waits for a slow race to show itself; it is
		// an assertion about final state, and the mutant below proves it can fail.
		time.Sleep(900 * time.Millisecond)
		if a.clip() != next || b.clip() != next {
			t.Fatalf("round %d: the machines disagree after settling: A=%q B=%q, want both %q (a stale read overwrote the new item)",
				round, a.clip(), b.clip(), next)
		}
	}
}
