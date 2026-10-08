package sync

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/Brijesh-Thakkar/clipshare/pkg/clipboard"
)

// fakeClipboard is an in-memory implementation of clipboard.Clipboard.
//
// The mutex is necessary because the watcher and test goroutines can
// access the clipboard concurrently.
type fakeClipboard struct {
	mu   sync.Mutex
	item clipboard.Item
}

var _ clipboard.Clipboard = (*fakeClipboard)(nil)

func (f *fakeClipboard) Read(
	ctx context.Context,
	format clipboard.Format,
) (clipboard.Item, error) {
	if err := ctx.Err(); err != nil {
		return clipboard.Item{}, err
	}

	f.mu.Lock()
	defer f.mu.Unlock()

	if len(f.item.Data) == 0 {
		return clipboard.Item{}, clipboard.ErrEmpty
	}

	if format != f.item.Format {
		return clipboard.Item{}, clipboard.ErrUnsupported
	}

	return clipboard.Item{
		Data:   append([]byte(nil), f.item.Data...),
		Format: f.item.Format,
	}, nil
}

func (f *fakeClipboard) Formats(context.Context) ([]clipboard.Format, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.item.Data) == 0 {
		return nil, clipboard.ErrEmpty
	}
	return []clipboard.Format{f.item.Format}, nil
}

func (f *fakeClipboard) Write(
	ctx context.Context,
	item clipboard.Item,
) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	if !item.Format.Supported() {
		return clipboard.ErrUnsupported
	}

	if len(item.Data) == 0 {
		return clipboard.ErrEmpty
	}

	f.mu.Lock()
	defer f.mu.Unlock()

	f.item = clipboard.Item{
		Data:   append([]byte(nil), item.Data...),
		Format: item.Format,
	}

	return nil
}

// manualTicker replaces the engine's ticker so tests drive the watcher
// deterministically instead of with sleeps.
//
// The channel is UNBUFFERED. tick() therefore returns only once the watcher
// has received the tick, and the watcher receives its next tick only after it
// has finished processing the previous one (read, hash, callback). So when
// tick() returns, every EARLIER tick is guaranteed to have been fully
// processed; calling tick() once more acts as a barrier.
type manualTicker struct{ ch chan time.Time }

func newManualTicker() *manualTicker { return &manualTicker{ch: make(chan time.Time)} }

func (m *manualTicker) factory(time.Duration) (<-chan time.Time, func()) {
	return m.ch, func() {}
}

// tick delivers one poll tick. The watchdog only turns a hang into a clear
// failure; it is not used for synchronization.
func (m *manualTicker) tick(t *testing.T) {
	t.Helper()
	select {
	case m.ch <- time.Time{}:
	case <-time.After(10 * time.Second):
		t.Fatal("watcher is not consuming ticks (stuck or exited)")
	}
}

// startWatcher runs engine.StartWatcher in a goroutine driven by a manual
// ticker. Items passed to the callback arrive on received (buffered so the
// callback never blocks the watcher); the watcher's return value arrives on
// done.
func startWatcher(t *testing.T, engine *Engine, ctx context.Context) (tk *manualTicker, received <-chan clipboard.Item, done <-chan error) {
	t.Helper()

	tk = newManualTicker()
	engine.newTicker = tk.factory

	rec := make(chan clipboard.Item, 16)
	d := make(chan error, 1)

	go func() {
		d <- engine.StartWatcher(ctx, func(item clipboard.Item, _ Meta) { rec <- item })
	}()

	return tk, rec, d
}

// awaitStarted returns once the watcher has recorded what the clipboard held at startup. Whatever appears after this is a copy made
// after the daemon started, which is what the engine syncs; whatever was there before is not.
func awaitStarted(t *testing.T, e *Engine) {
	t.Helper()
	select {
	case <-e.started:
	case <-time.After(10 * time.Second):
		t.Fatal("the watcher never finished starting")
	}
}

// stopWatcher cancels the watcher and requires a clean, prompt exit.
func stopWatcher(t *testing.T, cancel context.CancelFunc, done <-chan error) {
	t.Helper()
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("StartWatcher() returned unexpected error: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("StartWatcher() did not stop after context cancellation")
	}
}

// mustReceive returns the next delivered item (watchdog only).
func mustReceive(t *testing.T, ch <-chan clipboard.Item, what string) clipboard.Item {
	t.Helper()
	select {
	case it := <-ch:
		return it
	case <-time.After(10 * time.Second):
		t.Fatalf("timed out waiting for: %s", what)
		return clipboard.Item{}
	}
}

// blockingClipboard's Read signals that it has been entered and then blocks
// until its context is cancelled. It lets a test cancel the watcher at the
// exact moment it is inside Read.
type blockingClipboard struct{ entered chan struct{} }

func (b *blockingClipboard) Read(ctx context.Context, _ clipboard.Format) (clipboard.Item, error) {
	b.entered <- struct{}{}
	<-ctx.Done()
	return clipboard.Item{}, ctx.Err()
}

func (b *blockingClipboard) Formats(context.Context) ([]clipboard.Format, error) {
	return []clipboard.Format{clipboard.FormatText}, nil
}

func (b *blockingClipboard) Write(context.Context, clipboard.Item) error { return nil }

// flakyClipboard fails the first n reads with a transient error, then behaves
// like a normal clipboard holding item.
type flakyClipboard struct {
	mu       sync.Mutex
	failures int
	item     clipboard.Item
}

func (f *flakyClipboard) Read(context.Context, clipboard.Format) (clipboard.Item, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failures > 0 {
		f.failures--
		return clipboard.Item{}, errors.New("transient clipboard error")
	}
	return f.item, nil
}

func (f *flakyClipboard) Formats(context.Context) ([]clipboard.Format, error) {
	return []clipboard.Format{clipboard.FormatText}, nil
}

func (f *flakyClipboard) Write(context.Context, clipboard.Item) error { return nil }

func TestStartWatcherDetectsLocalChange(t *testing.T) {
	board := &fakeClipboard{}

	engine := NewEngine(board, 10*time.Millisecond)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	tk, received, done := startWatcher(t, engine, ctx)
	awaitStarted(t, engine)

	if err := board.Write(
		ctx,
		clipboard.Item{Data: []byte("initial"), Format: clipboard.FormatText},
	); err != nil {
		t.Fatalf("failed to initialize fake clipboard: %v", err)
	}

	tk.tick(t)
	got := mustReceive(t, received, "first clipboard content")

	if got.Format != clipboard.FormatText {
		t.Fatalf("format mismatch: got %q, want %q", got.Format, clipboard.FormatText)
	}
	if !bytes.Equal(got.Data, []byte("initial")) {
		t.Fatalf("data mismatch: got %q, want %q", got.Data, []byte("initial"))
	}

	// A later local change is detected on a later tick.
	if err := board.Write(ctx, clipboard.Item{Data: []byte("second"), Format: clipboard.FormatText}); err != nil {
		t.Fatal(err)
	}
	tk.tick(t)
	if got := mustReceive(t, received, "changed clipboard content"); !bytes.Equal(got.Data, []byte("second")) {
		t.Fatalf("data mismatch: got %q, want %q", got.Data, "second")
	}

	stopWatcher(t, cancel, done)
}

// What the clipboard held when the daemon started is NOT a copy: it may be hours old. Polling must not report it on its first
// tick or any later one, and must still report the next real copy.
func TestPollingDoesNotReportWhatTheClipboardHeldAtStartup(t *testing.T) {
	board := &fakeClipboard{}
	if err := board.Write(context.Background(), text("copied this morning")); err != nil {
		t.Fatal(err)
	}
	engine := NewEngine(board, 10*time.Millisecond)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	tk, received, done := startWatcher(t, engine, ctx)
	awaitStarted(t, engine)

	for i := 0; i < 3; i++ {
		tk.tick(t) // each returns only once the previous tick was fully processed
	}
	if n := len(received); n != 0 {
		t.Fatalf("the clipboard's startup content was reported %d time(s)", n)
	}

	_ = board.Write(ctx, text("copied just now"))
	tk.tick(t)
	if got := mustReceive(t, received, "a copy made after startup"); string(got.Data) != "copied just now" {
		t.Fatalf("got %q", got.Data)
	}

	stopWatcher(t, cancel, done)
}

func TestStartWatcherIgnoresDuplicateContent(t *testing.T) {
	board := &fakeClipboard{}
	engine := NewEngine(board, 10*time.Millisecond)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	tk, received, done := startWatcher(t, engine, ctx)
	awaitStarted(t, engine)

	initial := clipboard.Item{Data: []byte("same-content"), Format: clipboard.FormatText}
	if err := board.Write(ctx, initial); err != nil {
		t.Fatalf("failed to initialize fake clipboard: %v", err)
	}

	// The first observation is delivered.
	tk.tick(t)
	if got := mustReceive(t, received, "first clipboard content"); !bytes.Equal(got.Data, initial.Data) {
		t.Fatalf("unexpected data: got %q, want %q", got.Data, initial.Data)
	}

	// Give the watcher several more opportunities to observe the SAME content.
	// Each tick() returns only after the previous tick was fully processed, so
	// the final tick() is a barrier: nothing is still in flight after it.
	for i := 0; i < 4; i++ {
		tk.tick(t)
	}

	if n := len(received); n != 0 {
		t.Fatalf("duplicate clipboard content triggered %d callback(s)", n)
	}

	stopWatcher(t, cancel, done)
}

func TestOnRemoteItemPreventsEcho(t *testing.T) {
	board := &fakeClipboard{}

	engine := NewEngine(board, 10*time.Millisecond)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	tk, received, done := startWatcher(t, engine, ctx)

	remoteItem := clipboard.Item{Data: []byte("remote-clipboard-content"), Format: clipboard.FormatText}

	if err := engine.OnRemoteItem(ctx, remoteItem); err != nil {
		t.Fatalf("OnRemoteItem() failed: %v", err)
	}

	// OnRemoteItem records the remote hash before writing to the clipboard, so
	// the watcher must observe the written item and suppress it. Two ticks:
	// the second returns only after the first was completely processed, so the
	// watcher has PROVABLY looked at the clipboard (a fixed sleep would pass
	// vacuously on a slow machine).
	tk.tick(t)
	tk.tick(t)

	if n := len(received); n != 0 {
		got := <-received
		t.Fatalf("remote clipboard item caused an echo: got %q", got.Data)
	}

	// Verify that the remote item was actually written to the local clipboard.
	got, err := board.Read(ctx, clipboard.FormatText)
	if err != nil {
		t.Fatalf("failed to read fake clipboard: %v", err)
	}
	if got.Format != remoteItem.Format {
		t.Fatalf("format mismatch: got %q, want %q", got.Format, remoteItem.Format)
	}
	if !bytes.Equal(got.Data, remoteItem.Data) {
		t.Fatalf("data mismatch: got %q, want %q", got.Data, remoteItem.Data)
	}

	// A genuinely new local copy afterwards is still delivered.
	if err := board.Write(ctx, clipboard.Item{Data: []byte("local-after"), Format: clipboard.FormatText}); err != nil {
		t.Fatal(err)
	}
	tk.tick(t)
	if got := mustReceive(t, received, "local copy after a remote item"); !bytes.Equal(got.Data, []byte("local-after")) {
		t.Fatalf("got %q", got.Data)
	}

	stopWatcher(t, cancel, done)
}

func TestOnRemoteItemRollsBackHashOnWriteError(t *testing.T) {
	board := &failingClipboard{
		err: errors.New("clipboard write failed"),
	}

	engine := NewEngine(board, 10*time.Millisecond)

	previousItem := clipboard.Item{
		Data:   []byte("previous-content"),
		Format: clipboard.FormatText,
	}

	previousHash := sha256Hash(previousItem.Data)

	// Establish a previous valid deduplication state.
	engine.mu.Lock()
	engine.lastHash = previousHash
	engine.hasLastHash = true
	engine.mu.Unlock()

	remoteItem := clipboard.Item{
		Data:   []byte("remote-content"),
		Format: clipboard.FormatText,
	}

	err := engine.OnRemoteItem(
		context.Background(),
		remoteItem,
	)

	if err == nil {
		t.Fatal("expected OnRemoteItem() to return clipboard error")
	}

	if !errors.Is(err, board.err) {
		t.Fatalf(
			"expected clipboard error %v, got %v",
			board.err,
			err,
		)
	}

	// The failed write must not replace the previous deduplication state.
	engine.mu.Lock()
	gotHash := engine.lastHash
	gotHasLastHash := engine.hasLastHash
	engine.mu.Unlock()

	if gotHash != previousHash {
		t.Fatalf(
			"lastHash was not restored after failed write: got %x, want %x",
			gotHash,
			previousHash,
		)
	}

	if gotHasLastHash != true {
		t.Fatal("hasLastHash was not restored after failed write")
	}

	// Verify that the failed remote item is still considered new.
	remoteHash := sha256Hash(remoteItem.Data)

	if !engine.shouldProcess(remoteHash, engine.generation()) {
		t.Fatal(
			"failed remote write poisoned deduplication state; " +
				"remote item was incorrectly treated as duplicate",
		)
	}
}

func TestOnRemoteItemPropagatesClipboardError(t *testing.T) {
	board := &failingClipboard{
		err: errors.New("clipboard write failed"),
	}

	engine := NewEngine(board, 10*time.Millisecond)

	item := clipboard.Item{
		Data:   []byte("remote-content"),
		Format: clipboard.FormatText,
	}

	err := engine.OnRemoteItem(
		context.Background(),
		item,
	)

	if err == nil {
		t.Fatal("expected OnRemoteItem() to return clipboard error")
	}

	if !errors.Is(err, board.err) {
		t.Fatalf(
			"expected clipboard error %v, got %v",
			board.err,
			err,
		)
	}
}

// sha256Hash is a small test helper used to establish and inspect
// deterministic engine state.
func sha256Hash(data []byte) [32]byte {
	return sha256.Sum256(data)
}

// failingClipboard is used to verify error propagation from Write.
type failingClipboard struct {
	err error
}

var _ clipboard.Clipboard = (*failingClipboard)(nil)

func (f *failingClipboard) Read(
	ctx context.Context,
	format clipboard.Format,
) (clipboard.Item, error) {
	return clipboard.Item{}, f.err
}

func (f *failingClipboard) Formats(context.Context) ([]clipboard.Format, error) {
	return []clipboard.Format{clipboard.FormatText}, nil
}

func (f *failingClipboard) Write(
	ctx context.Context,
	item clipboard.Item,
) error {
	return f.err
}

// TestStartWatcherStopsWhenCancelledInsideRead forces the branch that coverage
// used to show only intermittently: the context is cancelled while the watcher
// is INSIDE Read, so Read returns the context error and the watcher must exit
// cleanly instead of treating it as a transient clipboard failure. The test
// holds the watcher inside Read, so the ordering is guaranteed, not lucky.
func TestStartWatcherStopsWhenCancelledInsideRead(t *testing.T) {
	board := &blockingClipboard{entered: make(chan struct{}, 1)}
	engine := NewEngine(board, time.Hour)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	_, _, done := startWatcher(t, engine, ctx)

	<-board.entered // the watcher is now blocked inside Read (the one that records what the clipboard held at startup)

	stopWatcher(t, cancel, done)
}

// A transient clipboard error must not stop the daemon: the next tick retries
// and the item is then delivered.
func TestStartWatcherSurvivesTransientReadErrors(t *testing.T) {
	board := &flakyClipboard{
		failures: 3, // the startup read takes the first
		item:     clipboard.Item{Data: []byte("recovered"), Format: clipboard.FormatText},
	}
	engine := NewEngine(board, time.Hour)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	tk, received, done := startWatcher(t, engine, ctx)
	awaitStarted(t, engine)

	tk.tick(t) // fails
	tk.tick(t) // fails
	if n := len(received); n != 0 {
		t.Fatal("delivered an item while the clipboard was failing")
	}

	tk.tick(t) // succeeds
	if got := mustReceive(t, received, "item after transient errors"); !bytes.Equal(got.Data, []byte("recovered")) {
		t.Fatalf("got %q", got.Data)
	}

	stopWatcher(t, cancel, done)
}

func TestStartWatcherRejectsBadConfiguration(t *testing.T) {
	ctx := context.Background()
	cb := func(clipboard.Item, Meta) {}

	if err := NewEngine(nil, time.Second).StartWatcher(ctx, cb); err == nil {
		t.Error("nil clipboard accepted")
	}
	if err := NewEngine(&fakeClipboard{}, 0).StartWatcher(ctx, cb); err == nil {
		t.Error("zero interval accepted")
	}
	if err := NewEngine(&fakeClipboard{}, time.Second).StartWatcher(ctx, nil); err == nil {
		t.Error("nil callback accepted")
	}
}

// The engine moves bytes labelled with a format; it does not care which. An image is delivered
// as an image, and identical bytes under a different format are a different item.
func TestEngineIsFormatAgnostic(t *testing.T) {
	board := &fakeClipboard{}
	engine := NewEngine(board, time.Hour)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	tk, received, done := startWatcher(t, engine, ctx)
	awaitStarted(t, engine)

	png := clipboard.Item{Data: []byte("\x89PNG-bytes"), Format: clipboard.FormatPNG}
	if err := board.Write(ctx, png); err != nil {
		t.Fatal(err)
	}
	tk.tick(t)
	if got := mustReceive(t, received, "png item"); got.Format != clipboard.FormatPNG || !bytes.Equal(got.Data, png.Data) {
		t.Fatalf("got %+v", got)
	}

	// Same bytes, different format: a NEW item, not a duplicate.
	if err := board.Write(ctx, clipboard.Item{Data: png.Data, Format: clipboard.FormatText}); err != nil {
		t.Fatal(err)
	}
	tk.tick(t)
	if got := mustReceive(t, received, "same bytes as text"); got.Format != clipboard.FormatText {
		t.Fatalf("got %+v", got)
	}

	stopWatcher(t, cancel, done)
}

// Identity of an item is its format and its exact bytes, binary or not, and computing it must not
// copy the payload (large images are hashed on every poll tick in the fallback mode).
func TestItemIdentityIsExactBinaryContentAndDoesNotCopyThePayload(t *testing.T) {
	a := clipboard.Item{Data: []byte{0x00, 0xff, 0x00, 0x89, 'P', 'N', 'G'}, Format: clipboard.FormatPNG}
	same := clipboard.Item{Data: append([]byte(nil), a.Data...), Format: clipboard.FormatPNG}

	if hashItem(a) != hashItem(same) {
		t.Fatal("identical bytes and format hashed differently")
	}

	flipped := clipboard.Item{Data: append([]byte(nil), a.Data...), Format: clipboard.FormatPNG}
	flipped.Data[3] ^= 1
	if hashItem(a) == hashItem(flipped) {
		t.Fatal("a single flipped bit was not noticed")
	}

	// NUL bytes must not truncate or confuse the hash input (format || 0x00 || data).
	withNul := clipboard.Item{Data: []byte("x\x00y"), Format: clipboard.FormatText}
	without := clipboard.Item{Data: []byte("xy"), Format: clipboard.FormatText}
	if hashItem(withNul) == hashItem(without) {
		t.Fatal("NUL byte ignored")
	}

	big := clipboard.Item{Data: make([]byte, 8<<20), Format: clipboard.FormatPNG}

	// Bytes allocated, not allocation COUNT: copying the payload is one huge allocation.
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	_ = hashItem(big)
	runtime.ReadMemStats(&after)
	if got := after.TotalAlloc - before.TotalAlloc; got > 64<<10 {
		t.Fatalf("hashing an 8 MiB item allocated %d bytes; it must not copy the payload", got)
	}
}
