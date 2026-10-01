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

	// newTicker creates the polling tick source. It is time.NewTicker in
	// production; tests replace it with a manually driven channel so the
	// watcher can be stepped deterministically instead of with sleeps.
	newTicker func(time.Duration) (ticks <-chan time.Time, stop func())

	mu          sync.Mutex
	lastHash    [32]byte
	hasLastHash bool
}

func realTicker(d time.Duration) (<-chan time.Time, func()) {
	t := time.NewTicker(d)
	return t.C, t.Stop
}

// NewEngine creates a new clipboard synchronization engine.
//
// pollInterval controls how frequently the local clipboard is checked.
func NewEngine(
	board clipboard.Clipboard,
	pollInterval time.Duration,
) *Engine {
	return &Engine{
		board:     board,
		interval:  pollInterval,
		newTicker: realTicker,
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

	ticks, stopTicker := e.newTicker(e.interval)
	defer stopTicker()

	for {
		select {
		case <-ctx.Done():
			return nil

		case <-ticks:
			item, err := e.board.Read(ctx, clipboard.FormatText)
			if err != nil {
				// A temporary clipboard error should not terminate the
				// synchronization daemon. The next tick will retry.
				if ctx.Err() != nil {
					return nil
				}

				continue
			}

			hash := sha256.Sum256(item.Data)

			if !e.shouldProcess(hash) {
				continue
			}

			// Do not hold e.mu while invoking user/network code.
			onLocalChange(item)
		}
	}
}

// shouldProcess atomically checks whether a clipboard hash is new.
//
// The hash is recorded before the caller invokes its callback. This is
// important because the callback may transmit the item while another
// goroutine concurrently receives a remote clipboard item.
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
// The deduplication state is updated BEFORE the clipboard write so that
// the watcher cannot echo a successfully received remote clipboard item.
//
// The mutex remains held during the clipboard write. This makes the
// state transition atomic:
//
//	 previous state
//	      |
//	      v
//	 save previous state
//	      |
//	      v
//	 set remote hash
//	      |
//	      v
//	 write clipboard
//	     / \
//	    /   \
//	 error  success
//	   |       |
//	   v       v
//	restore   keep
//
// Holding the lock during Write also prevents a concurrent watcher from
// changing lastHash between the write and a possible rollback.
func (e *Engine) OnRemoteItem(
	ctx context.Context,
	item clipboard.Item,
) error {
	if e.board == nil {
		return errors.New("clipboard must not be nil")
	}

	hash := sha256.Sum256(item.Data)

	e.mu.Lock()
	defer e.mu.Unlock()

	previousHash := e.lastHash
	previousHasLastHash := e.hasLastHash

	// Record the remote hash before writing to the clipboard.
	//
	// This is what prevents the local watcher from echoing the remote
	// clipboard item back to the peer.
	e.lastHash = hash
	e.hasLastHash = true

	if err := e.board.Write(ctx, item); err != nil {
		// The OS clipboard was not successfully updated, so the remote
		// hash must not remain in the deduplication state.
		e.lastHash = previousHash
		e.hasLastHash = previousHasLastHash

		return err
	}

	return nil
}
