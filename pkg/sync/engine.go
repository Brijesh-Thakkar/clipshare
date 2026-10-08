package sync

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"log/slog"
	"strings"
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
// Meta says when, and in what order, a clipboard item was copied on the node that copied it.
type Meta struct {
	// CopiedAt is when the user copied the item (the node's wall clock, millisecond resolution).
	CopiedAt time.Time
	// Seq counts that node's local copies since it started.
	Seq uint64
}

// stamp totally orders copies across nodes: the later CopiedAt wins; equal times are broken by the
// copying node's label, then by Seq. Every node applies the same rule to the same pair, so all of them
// pick the same winner and converge, whatever order the items arrive in.
type stamp struct {
	at     int64 // unix milliseconds
	sender [8]byte
	seq    uint64
}

func newStamp(sender [8]byte, m Meta) stamp {
	return stamp{at: m.CopiedAt.UnixMilli(), sender: sender, seq: m.Seq}
}

// after reports whether a is a strictly newer copy than b.
func (a stamp) after(b stamp) bool {
	if a.at != b.at {
		return a.at > b.at
	}
	if c := bytes.Compare(a.sender[:], b.sender[:]); c != 0 {
		return c > 0
	}
	return a.seq > b.seq
}

// SkipReason classifies a local copy that was NOT synced.
type SkipReason int

const (
	// SkipTooLarge: the copied item is larger than the size limit.
	SkipTooLarge SkipReason = iota + 1
	// SkipUnsupportedFormat: the clipboard holds data, but none in a format this build can carry.
	SkipUnsupportedFormat
	// SkipInvalidContent: the content does not match its declared format (for example an absurd image).
	SkipInvalidContent
	// SkipReadFailed: the clipboard could not be read (the backend is unavailable, or the owner stalled).
	SkipReadFailed
)

func (r SkipReason) String() string {
	switch r {
	case SkipTooLarge:
		return "too-large"
	case SkipUnsupportedFormat:
		return "unsupported-format"
	case SkipInvalidContent:
		return "invalid-content"
	case SkipReadFailed:
		return "read-failed"
	}
	return "unknown"
}

// Skip describes a copy that was not synced and why. Detail holds sizes, format names or an error text, never content.
type Skip struct {
	Reason SkipReason
	Detail string
}

// Result says what ApplyRemote did.
type Result int

const (
	// Applied: the remote item was written to the clipboard.
	Applied Result = iota
	// Superseded: this node already holds a newer copy (local or remote), so the item was ignored.
	Superseded
)

func (r Result) String() string {
	if r == Applied {
		return "applied"
	}
	return "superseded"
}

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

	// self labels this node's local copies (see stamp); zero unless SetIdentity is called.
	self [8]byte
	seq  uint64

	// onSkip, if set, is told about every local copy that is not synced (see Skip). This daemon has no UI, so the caller
	// logs it: silently discarding a copy is a bug whether or not the code works as designed.
	onSkip func(Skip)

	// lastSkip is the last reported skip while polling, so the same unsyncable item is reported once rather than on every
	// tick; it is cleared by any read that succeeds or finds the clipboard empty. Events do not use it: each event is a
	// user action and is reported.
	lastSkip string

	// applyGen counts remote items applied (or attempted) by ApplyRemote. A watcher notes it BEFORE it reads
	// the clipboard and discards the read if it changed: that read may have been taken before the remote item was
	// written, and would otherwise be mistaken for a newer local copy and sent back over the item just received.
	applyGen uint64

	// cur is the stamp of the newest copy this node knows about, local or applied from a peer.
	// A remote item older than cur is ignored (simultaneous copies resolve deterministically).
	cur    stamp
	hasCur bool

	// newTicker creates the polling tick source. It is time.NewTicker in
	// production; tests replace it with a manually driven channel so the
	// watcher can be stepped deterministically instead of with sleeps.
	newTicker func(time.Duration) (ticks <-chan time.Time, stop func())

	// started is closed once the watcher has recorded what the clipboard held at startup (see recordStartupContent): from then on,
	// anything that appears on the clipboard is a copy made after the daemon started. Tests wait on it instead of sleeping.
	started     chan struct{}
	startedOnce sync.Once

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
		started:   make(chan struct{}),
	}
}

// SetIdentity sets the label stamped on this node's local copies. It is the tie-breaker when two
// nodes copy within the same millisecond, so it should be the same label the node sends as its sender
// id. Call before StartWatcher.
func (e *Engine) SetIdentity(id [8]byte) { e.self = id }

// SetEvents enables or disables use of the backend's change notifications. When disabled (or the
// backend has none, or they fail) the engine polls. Call before StartWatcher.
func (e *Engine) SetEvents(enabled bool) { e.useEvents = enabled }

// SetOnSkip registers the callback for copies that are not synced. Call before StartWatcher.
func (e *Engine) SetOnSkip(f func(Skip)) { e.onSkip = f }

// noteReadError classifies a failed read and reports it if it is a copy the user would expect to be synced. polling
// says whether to remember the report so that the next identical tick stays quiet.
func (e *Engine) noteReadError(ctx context.Context, err error, polling bool) {
	var (
		skip Skip
		nsf  *clipboard.NoSupportedFormatError
	)

	switch {
	case ctx.Err() != nil:
		return // shutdown, not a fault
	case errors.Is(err, clipboard.ErrEmpty), errors.Is(err, clipboard.ErrUnsupported):
		e.lastSkip = "" // nothing there (or nothing we asked for): normal
		return
	case errors.Is(err, clipboard.ErrTooLarge):
		skip = Skip{SkipTooLarge, err.Error()}
	case errors.As(err, &nsf):
		skip = Skip{SkipUnsupportedFormat, strings.Join(nsf.Offered, ", ")}
	case errors.Is(err, clipboard.ErrInvalid):
		skip = Skip{SkipInvalidContent, err.Error()}
	default:
		skip = Skip{SkipReadFailed, err.Error()}
	}

	if e.onSkip == nil {
		return
	}

	if polling {
		key := skip.Reason.String() + "|" + skip.Detail
		if key == e.lastSkip {
			return
		}
		e.lastSkip = key
	}

	e.onSkip(skip)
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
	onLocalChange func(item clipboard.Item, meta Meta),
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

	fellBack := false // events ran and ended: the startup content was recorded then, and a copy made since is a real one

	if n, ok := e.board.(clipboard.Notifier); ok && e.useEvents {
		changes, err := n.Changes(ctx)
		if err != nil {
			slog.Warn("clipboard change events unavailable; polling instead", "err", err)
		} else {
			slog.Info("watching the clipboard for changes", "mode", "events")
			e.recordStartupContent(ctx) // after subscribing: a copy made from here on is an event

			if done := e.watchEvents(ctx, changes, onLocalChange); done {
				return nil
			}

			slog.Warn("clipboard change events ended; polling instead")

			fellBack = true
		}
	}

	slog.Info("watching the clipboard for changes", "mode", "polling", "interval", e.interval.String())

	if !fellBack {
		e.recordStartupContent(ctx)
	}

	return e.poll(ctx, onLocalChange)
}

// recordStartupContent notes what the clipboard already holds when the watcher starts, WITHOUT reporting it. Only copies made after
// the daemon started are synced: the content may be hours old (a password copied this morning) and the user did not ask for it to
// travel. Polling compares against this hash, so it does not report the item on its first tick; event mode needs no state, since it
// reports only on an event. Nothing is read, and nothing logged, if the clipboard is empty or unreadable. The content is never logged.
func (e *Engine) recordStartupContent(ctx context.Context) {
	defer e.startedOnce.Do(func() { close(e.started) })

	item, err := e.readCurrent(ctx)
	if err != nil {
		return
	}

	e.mu.Lock()
	e.lastHash, e.hasLastHash = hashItem(item), true
	e.mu.Unlock()

	slog.Info("the clipboard already held something when the daemon started; it is not synced, only copies made from now on are",
		"format", string(item.Format), "bytes", len(item.Data))
}

// watchEvents reports clipboard changes as they happen. It returns true if ctx ended, false if the
// event stream closed on its own (the caller then polls).
func (e *Engine) watchEvents(
	ctx context.Context,
	changes <-chan clipboard.Change,
	onLocalChange func(item clipboard.Item, meta Meta),
) (ctxDone bool) {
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
func (e *Engine) handleEvent(ctx context.Context, onLocalChange func(item clipboard.Item, meta Meta)) {
	var (
		item clipboard.Item
		hash [32]byte
		now  time.Time
	)

	// A read that raced with a remote apply is stale: read again (a few times) rather than report it.
	for attempt := 0; ; attempt++ {
		if attempt == 3 {
			slog.Info("a clipboard change was skipped: the clipboard kept changing while it was being read; the next change will be picked up")
			return
		}

		gen := e.generation()

		var err error
		if item, err = e.readCurrent(ctx); err != nil {
			e.noteReadError(ctx, err, false)
			return // wait for the next event
		}

		hash = hashItem(item)
		now = e.now()

		e.mu.Lock()
		if e.applyGen == gen {
			break // e.mu stays held for the decision below
		}
		e.mu.Unlock()
	}

	suppress := (e.remoteAt != (time.Time{}) && e.remoteHash == hash && now.Sub(e.remoteAt) < echoWindow) ||
		(e.reportAt != (time.Time{}) && e.reportHash == hash && now.Sub(e.reportAt) < repeatWindow)
	var meta Meta
	if !suppress {
		e.reportHash, e.reportAt = hash, now
		// Keep polling's state consistent too, in case we fall back to it.
		e.lastHash, e.hasLastHash = hash, true
		// Stamped in the SAME critical section as the decision: a remote item applied between "this is a new
		// local copy" and the stamp would otherwise be stamped OLDER than a copy that was read before it.
		meta = e.stampLocalCopyLocked()
	}
	e.mu.Unlock()

	if suppress {
		slog.Debug("ignored a clipboard event: echo of a remote item or an immediate repeat", "bytes", len(item.Data))
		return
	}

	onLocalChange(item, meta)
}

// poll checks the clipboard every interval. It is the fallback for backends without change events.
func (e *Engine) poll(ctx context.Context, onLocalChange func(item clipboard.Item, meta Meta)) error {
	ticks, stopTicker := e.newTicker(e.interval)
	defer stopTicker()

	for {
		select {
		case <-ctx.Done():
			return nil

		case <-ticks:
			gen := e.generation()

			item, err := e.readCurrent(ctx)
			if err != nil {
				// A temporary clipboard error should not terminate the
				// synchronization daemon. The next tick will retry.
				if ctx.Err() != nil {
					return nil
				}

				e.noteReadError(ctx, err, true)

				continue
			}

			e.lastSkip = "" // a successful read ends any earlier skip

			hash := hashItem(item)

			meta, ok := e.claimLocalCopy(hash, gen)
			if !ok {
				continue
			}

			// Do not hold e.mu while invoking user/network code.
			onLocalChange(item, meta)
		}
	}
}

// noteLocalCopy stamps a copy detected on this node and records it as the newest known copy. The stamp
// is taken when the copy is DETECTED, which is what is reported later even if the item is held for a
// while before it can be sent.
func (e *Engine) noteLocalCopy() Meta {
	e.mu.Lock()
	defer e.mu.Unlock()

	return e.stampLocalCopyLocked()
}

// stampLocalCopyLocked is noteLocalCopy for a caller that already holds e.mu.
func (e *Engine) stampLocalCopyLocked() Meta {
	e.seq++
	m := Meta{CopiedAt: e.now(), Seq: e.seq}

	e.cur = newStamp(e.self, m)
	e.hasCur = true

	return m
}

// generation returns the current apply generation (see applyGen).
func (e *Engine) generation() uint64 {
	e.mu.Lock()
	defer e.mu.Unlock()

	return e.applyGen
}

// shouldProcess atomically checks whether a clipboard hash is new, for a read that began at apply generation
// gen. A read that overlapped a remote apply is stale and is never new.
//
// The hash is recorded before the caller invokes its callback. This is
// important because the callback may transmit the item while another
// goroutine concurrently receives a remote clipboard item.
func (e *Engine) shouldProcess(hash [32]byte, gen uint64) bool {
	_, ok := e.claimLocalCopy(hash, gen)
	return ok
}

// claimLocalCopy is shouldProcess that also stamps the copy, in the same critical section. Deciding that a read is
// a new local copy and stamping it must be one step: if a remote item were applied between the two, the stale copy
// would be stamped newer than the item that has since replaced it on the clipboard.
func (e *Engine) claimLocalCopy(hash [32]byte, gen uint64) (Meta, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()

	if e.applyGen != gen {
		return Meta{}, false
	}

	if e.hasLastHash && e.lastHash == hash {
		return Meta{}, false
	}

	e.lastHash = hash
	e.hasLastHash = true

	return e.stampLocalCopyLocked(), true
}

// OnRemoteItem applies an item as if it had just been copied: it is always newer than anything known.
// Prefer ApplyRemote, which resolves conflicts using the item's real copy time.
func (e *Engine) OnRemoteItem(ctx context.Context, item clipboard.Item) error {
	_, err := e.ApplyRemote(ctx, item, [8]byte{}, Meta{CopiedAt: e.now()})
	return err
}

// Newer reports whether an item copied as meta by node from would be applied by ApplyRemote right now,
// i.e. it is newer than the newest copy this node knows about. Debounced pull asks before fetching, so an
// item that would be ignored anyway is never transferred.
func (e *Engine) Newer(from [8]byte, meta Meta) bool {
	e.mu.Lock()
	defer e.mu.Unlock()

	return !e.hasCur || newStamp(from, meta).after(e.cur)
}

// ApplyRemote receives a clipboard item from a remote network peer
// and applies it to the local clipboard without triggering a sync loop, unless this node already holds a
// newer copy (see stamp), in which case it is ignored and Superseded is returned.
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
func (e *Engine) ApplyRemote(
	ctx context.Context,
	item clipboard.Item,
	from [8]byte,
	meta Meta,
) (Result, error) {
	if e.board == nil {
		return Applied, errors.New("clipboard must not be nil")
	}

	hash := hashItem(item)
	incoming := newStamp(from, meta)

	e.mu.Lock()
	defer e.mu.Unlock()

	// Conflict resolution: a remote item no newer than the newest copy we know of is dropped.
	if e.hasCur && !incoming.after(e.cur) {
		return Superseded, nil
	}

	e.applyGen++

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

		return Applied, err
	}

	e.cur, e.hasCur = incoming, true

	return Applied, nil
}
