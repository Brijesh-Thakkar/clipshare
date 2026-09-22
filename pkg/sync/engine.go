package sync

import (
	"context"
	"crypto/sha256"
	"errors"
	"sync"
	"time"

	"github.com/Brijesh-Thakkar/clipshare/pkg/clipboard"
)

// Engine coordinates local clipboard watching with remote clipboard updates.
//
// The engine owns:
//   - clipboard polling
//   - content hashing
//   - duplicate detection
//   - echo prevention
//
// It does not know anything about TCP, sockets, or xclip.
type Engine struct {
	board    clipboard.Clipboard
	interval time.Duration

	mu          sync.Mutex
	lastHash    [32]byte
	hasLastHash bool
}

// NewEngine creates a new clipboard synchronization engine.
//
// pollInterval controls how frequently the local clipboard is checked.
func NewEngine(
	board clipboard.Clipboard,
	pollInterval time.Duration,
) *Engine {
	return &Engine{
		board:    board,
		interval: pollInterval,
	}
}

// StartWatcher polls the local clipboard at e.interval until ctx is
// cancelled.
//
// When a new clipboard item is detected, onLocalChange is invoked.
// Duplicate content, including content written locally by OnRemoteItem,
// is ignored.
func (e *Engine) StartWatcher(
	ctx context.Context,
	onLocalChange func(item clipboard.Item),
) error {
	if e.board == nil {
		return errors.New("clipboard must not be nil")
	}

	if e.interval <= 0 {
		return errors.New("poll interval must be greater than zero")
	}

	if onLocalChange == nil {
		return errors.New("onLocalChange must not be nil")
	}

	ticker := time.NewTicker(e.interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return nil

		case <-ticker.C:
			item, err := e.board.Read(ctx, clipboard.FormatText)
			if err != nil {
				// Clipboard errors such as an empty clipboard are not
				// fatal to the watcher. The next tick can try again.
				if ctx.Err() != nil {
					return nil
				}

				continue
			}

			hash := sha256.Sum256(item.Data)

			if !e.shouldProcess(hash) {
				continue
			}

			onLocalChange(item)
		}
	}
}

// shouldProcess atomically checks whether a clipboard hash is new.
//
// The hash is recorded before the caller invokes its callback. This is
// important because the callback may synchronously transmit the item,
// and another goroutine may concurrently receive a remote clipboard item.
func (e *Engine) shouldProcess(hash [32]byte) bool {
	e.mu.Lock()
	defer e.mu.Unlock()

	if e.hasLastHash && e.lastHash == hash {
		return false
	}

	e.lastHash = hash
	e.hasLastHash = true

	return true
}

// OnRemoteItem receives a clipboard item from a remote network peer
// and applies it to the local clipboard without triggering a sync loop.
//
// The incoming hash is recorded BEFORE writing to the local clipboard.
// This prevents the clipboard watcher from treating the remote write
// as a new local change.
//
// If the clipboard write fails, the previous deduplication state is
// restored so that a failed remote write does not poison lastHash.
func (e *Engine) OnRemoteItem(
	ctx context.Context,
	item clipboard.Item,
) error {
	if e.board == nil {
		return errors.New("clipboard must not be nil")
	}

	hash := sha256.Sum256(item.Data)

	// Save the previous state before temporarily recording the remote hash.
	e.mu.Lock()

	previousHash := e.lastHash
	previousHasLastHash := e.hasLastHash

	// Record the remote hash before writing to the clipboard.
	//
	// This ordering is required for echo prevention.
	e.lastHash = hash
	e.hasLastHash = true

	e.mu.Unlock()

	if err := e.board.Write(ctx, item); err != nil {
		// Restore the previous deduplication state.
		//
		// This must happen under the same mutex used by shouldProcess
		// and OnRemoteItem so that lastHash remains race-free.
		e.mu.Lock()

		e.lastHash = previousHash
		e.hasLastHash = previousHasLastHash

		e.mu.Unlock()

		return err
	}

	return nil
}
