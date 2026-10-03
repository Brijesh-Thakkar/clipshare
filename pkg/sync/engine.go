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

	// prefer lists the formats to sync, best first. The engine reads the first one the
	// clipboard currently offers. It never looks inside the content or branches on what a
	// format means: it moves bytes labelled with a format.
	prefer []clipboard.Format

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
		prefer:    []clipboard.Format{clipboard.FormatPNG, clipboard.FormatText},
	}
}

// SetPreference sets which formats are synchronised and in what order of preference. It must be
// called before StartWatcher. Formats this build cannot carry are ignored.
func (e *Engine) SetPreference(formats ...clipboard.Format) {
	e.prefer = append([]clipboard.Format(nil), formats...)
}

// readCurrent reads the clipboard in the most preferred format it offers. It asks the backend
// WHICH formats are present first (cheap), so it never attempts a read for something that is not
// there, and returns clipboard.ErrEmpty when nothing we sync is available.
func (e *Engine) readCurrent(ctx context.Context) (clipboard.Item, error) {
	available, err := e.board.Formats(ctx)
	if err != nil {
		return clipboard.Item{}, err
	}

	for _, want := range e.prefer {
		if !want.Supported() {
			continue
		}

		for _, have := range available {
			if have == want {
				return e.board.Read(ctx, want)
			}
		}
	}

	return clipboard.Item{}, clipboard.ErrEmpty
}

// hashItem identifies an item by format AND content, so identical bytes labelled with two
// different formats are different items. Hashing is incremental: no copy of the payload is made.
func hashItem(item clipboard.Item) [32]byte {
	h := sha256.New()
	h.Write([]byte(item.Format))
	h.Write([]byte{0})
	h.Write(item.Data)

	var sum [32]byte
	copy(sum[:], h.Sum(nil))

	return sum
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
			item, err := e.readCurrent(ctx)
			if err != nil {
				// A temporary clipboard error should not terminate the
				// synchronization daemon. The next tick will retry.
				if ctx.Err() != nil {
					return nil
				}

				continue
			}

			hash := hashItem(item)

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

	hash := hashItem(item)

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
