package sync

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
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

	if format != clipboard.FormatText {
		return clipboard.Item{}, clipboard.ErrUnsupported
	}

	f.mu.Lock()
	defer f.mu.Unlock()

	if len(f.item.Data) == 0 {
		return clipboard.Item{}, clipboard.ErrEmpty
	}

	return clipboard.Item{
		Data:   append([]byte(nil), f.item.Data...),
		Format: f.item.Format,
	}, nil
}

func (f *fakeClipboard) Write(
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

	f.mu.Lock()
	defer f.mu.Unlock()

	f.item = clipboard.Item{
		Data:   append([]byte(nil), item.Data...),
		Format: item.Format,
	}

	return nil
}

func TestStartWatcherDetectsLocalChange(t *testing.T) {
	board := &fakeClipboard{}

	if err := board.Write(
		context.Background(),
		clipboard.Item{
			Data:   []byte("initial"),
			Format: clipboard.FormatText,
		},
	); err != nil {
		t.Fatalf("failed to initialize fake clipboard: %v", err)
	}

	engine := NewEngine(board, 10*time.Millisecond)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	received := make(chan clipboard.Item, 1)
	watcherErr := make(chan error, 1)

	go func() {
		err := engine.StartWatcher(ctx, func(item clipboard.Item) {
			received <- item
		})

		watcherErr <- err
	}()

	select {
	case got := <-received:
		if got.Format != clipboard.FormatText {
			t.Fatalf(
				"format mismatch: got %q, want %q",
				got.Format,
				clipboard.FormatText,
			)
		}

		if !bytes.Equal(got.Data, []byte("initial")) {
			t.Fatalf(
				"data mismatch: got %q, want %q",
				got.Data,
				[]byte("initial"),
			)
		}

	case <-time.After(1 * time.Second):
		t.Fatal("watcher did not detect local clipboard content")
	}

	cancel()

	select {
	case err := <-watcherErr:
		if err != nil {
			t.Fatalf(
				"StartWatcher() returned unexpected error: %v",
				err,
			)
		}

	case <-time.After(1 * time.Second):
		t.Fatal("StartWatcher() did not stop after context cancellation")
	}
}

func TestStartWatcherIgnoresDuplicateContent(t *testing.T) {
	board := &fakeClipboard{}

	initial := clipboard.Item{
		Data:   []byte("same-content"),
		Format: clipboard.FormatText,
	}

	if err := board.Write(context.Background(), initial); err != nil {
		t.Fatalf("failed to initialize fake clipboard: %v", err)
	}

	engine := NewEngine(board, 10*time.Millisecond)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	received := make(chan clipboard.Item, 2)
	watcherErr := make(chan error, 1)

	go func() {
		err := engine.StartWatcher(ctx, func(item clipboard.Item) {
			received <- item
		})

		watcherErr <- err
	}()

	// The first observation should be delivered.
	select {
	case got := <-received:
		if !bytes.Equal(got.Data, initial.Data) {
			t.Fatalf(
				"unexpected data: got %q, want %q",
				got.Data,
				initial.Data,
			)
		}

	case <-time.After(1 * time.Second):
		t.Fatal("watcher did not detect initial clipboard content")
	}

	// Give the watcher several opportunities to observe the same content.
	time.Sleep(50 * time.Millisecond)

	select {
	case got := <-received:
		t.Fatalf(
			"duplicate clipboard content triggered callback: %q",
			got.Data,
		)

	default:
		// Expected: duplicate content was suppressed.
	}

	cancel()

	select {
	case err := <-watcherErr:
		if err != nil {
			t.Fatalf(
				"StartWatcher() returned unexpected error: %v",
				err,
			)
		}

	case <-time.After(1 * time.Second):
		t.Fatal("StartWatcher() did not stop after context cancellation")
	}
}

func TestOnRemoteItemPreventsEcho(t *testing.T) {
	board := &fakeClipboard{}

	engine := NewEngine(board, 10*time.Millisecond)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	received := make(chan clipboard.Item, 1)
	watcherErr := make(chan error, 1)

	go func() {
		err := engine.StartWatcher(ctx, func(item clipboard.Item) {
			received <- item
		})

		watcherErr <- err
	}()

	remoteItem := clipboard.Item{
		Data:   []byte("remote-clipboard-content"),
		Format: clipboard.FormatText,
	}

	if err := engine.OnRemoteItem(ctx, remoteItem); err != nil {
		t.Fatalf("OnRemoteItem() failed: %v", err)
	}

	// OnRemoteItem records the remote hash before writing to the
	// clipboard. Therefore the watcher must suppress the same content.
	select {
	case got := <-received:
		t.Fatalf(
			"remote clipboard item caused an echo: got %q",
			got.Data,
		)

	case <-time.After(100 * time.Millisecond):
		// Expected: watcher observed the remote item but suppressed it.
	}

	// Verify that the remote item was actually written to the
	// local clipboard.
	got, err := board.Read(ctx, clipboard.FormatText)
	if err != nil {
		t.Fatalf("failed to read fake clipboard: %v", err)
	}

	if got.Format != remoteItem.Format {
		t.Fatalf(
			"format mismatch: got %q, want %q",
			got.Format,
			remoteItem.Format,
		)
	}

	if !bytes.Equal(got.Data, remoteItem.Data) {
		t.Fatalf(
			"data mismatch: got %q, want %q",
			got.Data,
			remoteItem.Data,
		)
	}

	cancel()

	select {
	case err := <-watcherErr:
		if err != nil {
			t.Fatalf(
				"StartWatcher() returned unexpected error: %v",
				err,
			)
		}

	case <-time.After(1 * time.Second):
		t.Fatal("StartWatcher() did not stop after context cancellation")
	}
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

	if !engine.shouldProcess(remoteHash) {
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

func (f *failingClipboard) Write(
	ctx context.Context,
	item clipboard.Item,
) error {
	return f.err
}
