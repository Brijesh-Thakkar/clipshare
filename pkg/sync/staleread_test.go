package sync

import (
	"context"
	"testing"
	"time"

	"github.com/Brijesh-Thakkar/clipshare/pkg/clipboard"
)

// gatedBoard pauses the FIRST Read after it has captured what the clipboard holds, so a test can let a remote
// item be applied while the watcher is holding an already-stale read.
type gatedBoard struct {
	fakeClipboard
	reading chan struct{} // closed when the gated Read has captured its (soon stale) content
	release chan struct{} // closed by the test to let that Read return
	used    bool
}

func newGatedBoard() *gatedBoard {
	return &gatedBoard{reading: make(chan struct{}), release: make(chan struct{})}
}

func (g *gatedBoard) Read(ctx context.Context, f clipboard.Format) (clipboard.Item, error) {
	item, err := g.fakeClipboard.Read(ctx, f)
	g.fakeClipboard.mu.Lock()
	first := !g.used
	g.used = true
	g.fakeClipboard.mu.Unlock()
	if first && err == nil {
		close(g.reading)
		<-g.release
	}
	return item, err
}

// The race seen on real network namespaces: the watcher reads the clipboard ("token"), a remote item is applied
// (clipboard now "big"), and only then does the watcher evaluate what it read. The stale "token" differs from
// the remote item's hash, so it was reported as a NEW local copy, stamped newer than the remote item, and sent
// to peers: it overwrote the item the user had just copied elsewhere, and the receiver's pending fetch of that
// item was then skipped as older.
func TestAReadThatRacedWithARemoteApplyIsNotReportedAsALocalCopy(t *testing.T) {
	board := newGatedBoard()

	e := NewEngine(board, time.Millisecond)
	e.SetEvents(false)
	e.SetIdentity([8]byte{1})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	tk, rec, _ := startWatcher(t, e, ctx)
	awaitStarted(t, e)
	_ = board.Write(context.Background(), txt("token")) // a copy made after startup

	tk.tick(t) // the watcher starts reading "token" and is held inside Read
	<-board.reading

	if res, err := e.ApplyRemote(ctx, txt("big remote item"), [8]byte{2}, Meta{CopiedAt: time.Now().Add(time.Second)}); err != nil || res != Applied {
		t.Fatalf("ApplyRemote = %v, %v", res, err)
	}

	close(board.release) // the watcher now evaluates its stale read
	tk.tick(t)           // barrier: delivered only after the stale read has been fully processed

	select {
	case got := <-rec:
		t.Fatalf("the stale read %q was reported as a local copy after a remote apply", got.Data)
	default:
	}
}

// gatedNotify is gatedBoard with change events, to exercise event mode.
type gatedNotify struct {
	*gatedBoard
	events chan clipboard.Change
}

func (g *gatedNotify) Changes(context.Context) (<-chan clipboard.Change, error) { return g.events, nil }

// The same race in event mode: the event handler's read overlaps a remote apply. It must read again (and then
// recognise the echo of the remote item) instead of reporting the stale content.
func TestAnEventReadThatRacedWithARemoteApplyIsNotReportedAsALocalCopy(t *testing.T) {
	g := &gatedNotify{gatedBoard: newGatedBoard(), events: make(chan clipboard.Change)}
	e, _ := eventEngine(g)
	e.SetEvents(true)
	e.SetIdentity([8]byte{1})

	// A copy of "token" is made after the watcher started; the read for its event is held inside Read.
	rec, stop := start(t, e)
	defer stop()
	awaitStarted(t, e)
	_ = g.Write(context.Background(), txt("token"))
	go func() { g.events <- clipboard.Change{Token: "token"} }()
	<-g.reading

	if res, err := e.ApplyRemote(context.Background(), txt("big remote item"), [8]byte{2}, Meta{CopiedAt: e.now().Add(time.Second)}); err != nil || res != Applied {
		t.Fatalf("ApplyRemote = %v, %v", res, err)
	}

	close(g.release)
	g.events <- clipboard.Change{Token: "barrier"} // accepted only after the first event was fully handled

	select {
	case got := <-rec:
		t.Fatalf("the stale read %q was reported as a local copy after a remote apply", got.Data)
	default:
	}
}
