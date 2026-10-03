package sync

import (
	"context"
	"crypto/sha256"
	"errors"
	"log/slog"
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

	// useEvents lets the engine use the backend's change notifications (clipboard.Notifier)
	// instead of polling, when the backend offers them. Default true.
	useEvents bool

	// now is the clock (injectable for tests).
	now func() time.Time

	// newTicker creates the polling tick source. It is time.NewTicker in
	// production; tests replace it with a manually driven channel so the
	// watcher can be stepped deterministically instead of with sleeps.
	newTicker func(time.Duration) (ticks <-chan time.Time, stop func())

	mu          sync.Mutex
	lastHash    [32]byte
	hasLastHash bool

	// Event-mode state. Polling compares each read with lastHash; events must not, because the
	// whole point is that copying identical content again IS a new copy. Event mode therefore
	// suppresses only (a) the echo of an item this node just applied from a peer and (b) a repeat
	// of the item it just reported, for very short windows.
	remoteHash [32]byte
	remoteAt   time.Time
	reportHash [32]byte
	reportAt   time.Time
}

const (
	// echoWindow: an event whose content equals an item applied from a peer within this long is
	// that item echoing back (the backend filters its own writes too; this is the safety net
	// against a ping-pong loop between two nodes if that filter ever misses).
	echoWindow = 5 * time.Second

	// repeatWindow: the same content reported twice within this long is ONE copy (some
	// applications assert selection ownership twice for a single copy). Copies of identical
	// content further apart than this are distinct and both sent.
	repeatWindow = time.Second
)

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
		useEvents: true,
		now:       time.Now,
	}
}

// SetEvents enables or disables use of the backend's change notifications. When disabled (or the
// backend has none, or they fail) the engine polls. Call before StartWatcher.
func (e *Engine) SetEvents(enabled bool) { e.useEvents = enabled }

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

	if n, ok := e.board.(clipboard.Notifier); ok && e.useEvents {
		changes, err := n.Changes(ctx)
		if err != nil {
			slog.Warn("clipboard change events unavailable; polling instead", "err", err)
		} else {
			slog.Info("watching the clipboard for changes", "mode", "events")

			if done := e.watchEvents(ctx, changes, onLocalChange); done {
				return nil
			}

			slog.Warn("clipboard change events ended; polling instead")
		}
	}

	slog.Info("watching the clipboard for changes", "mode", "polling", "interval", e.interval.String())

	return e.poll(ctx, onLocalChange)
}

// watchEvents reports clipboard changes as they happen. It returns true if ctx ended, false if the
// event stream closed on its own (the caller then polls).
func (e *Engine) watchEvents(
	ctx context.Context,
	changes <-chan clipboard.Change,
	onLocalChange func(item clipboard.Item),
) (ctxDone bool) {
	// Whatever is on the clipboard when we start is processed once, as polling's first tick did.
	e.handleEvent(ctx, onLocalChange)

	for {
		select {
		case <-ctx.Done():
			return true

		case _, open := <-changes:
			if !open {
				return ctx.Err() != nil
			}

			e.handleEvent(ctx, onLocalChange)
		}
	}
}

// handleEvent reads the current clipboard after a change event and reports it, unless it is the
// echo of a remote item or an immediate repeat.
func (e *Engine) handleEvent(ctx context.Context, onLocalChange func(item clipboard.Item)) {
	item, err := e.readCurrent(ctx)
	if err != nil {
		return // empty, unsupported, or a transient error: wait for the next event
	}

	hash := hashItem(item)
	now := e.now()

	e.mu.Lock()
	suppress := (e.remoteAt != (time.Time{}) && e.remoteHash == hash && now.Sub(e.remoteAt) < echoWindow) ||
		(e.reportAt != (time.Time{}) && e.reportHash == hash && now.Sub(e.reportAt) < repeatWindow)
	if !suppress {
		e.reportHash, e.reportAt = hash, now
		// Keep polling's state consistent too, in case we fall back to it.
		e.lastHash, e.hasLastHash = hash, true
	}
	e.mu.Unlock()

	if suppress {
		slog.Debug("ignored a clipboard event: echo of a remote item or an immediate repeat", "bytes", len(item.Data))
		return
	}

	onLocalChange(item)
}

// poll checks the clipboard every interval. It is the fallback for backends without change events.
func (e *Engine) poll(ctx context.Context, onLocalChange func(item clipboard.Item)) error {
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
	previousRemoteHash, previousRemoteAt := e.remoteHash, e.remoteAt

	// Record the remote hash before writing to the clipboard.
	//
	// This is what prevents the local watcher from echoing the remote
	// clipboard item back to the peer.
	e.lastHash = hash
	e.hasLastHash = true
	e.remoteHash, e.remoteAt = hash, e.now()

	if err := e.board.Write(ctx, item); err != nil {
		// The OS clipboard was not successfully updated, so the remote
		// hash must not remain in the deduplication state.
		e.lastHash = previousHash
		e.hasLastHash = previousHasLastHash
		e.remoteHash, e.remoteAt = previousRemoteHash, previousRemoteAt

		return err
	}

	return nil
}
