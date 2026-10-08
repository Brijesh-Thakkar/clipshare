package x11

import (
	"context"
	"fmt"
	"log"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/jezek/xgb"
	"github.com/jezek/xgb/xfixes"
	"github.com/jezek/xgb/xproto"

	"github.com/Brijesh-Thakkar/clipshare/pkg/clipboard"
)

// The X protocol library writes its own diagnostics straight to stderr ("XGB: conn.go:69: Could not get authority
// info: ..."), unlabelled and unlevelled. A missing ~/.Xauthority is normal (Xvfb, many setups), so that line appeared
// in every daemon log and in the journal. They are routed through slog at DEBUG instead: still available when
// diagnosing, never mistaken for a fault at the default level. Genuine failures are reported by this package's own
// errors and by the engine's "change events ended" warning, not by this text.
type xgbLogWriter struct{}

func (xgbLogWriter) Write(p []byte) (int, error) {
	slog.Debug("xgb", "detail", strings.TrimSpace(string(p)))
	return len(p), nil
}

func init() { xgb.Logger = log.New(xgbLogWriter{}, "", log.Lshortfile) }

// ownWriteWindow is how long after a Write the single selection-owner event that Write itself
// causes is expected. An event inside the window while a Write is pending is ours and is not
// reported.
const ownWriteWindow = 3 * time.Second

// ownWrites tracks Writes made by this process whose resulting selection event has not been seen.
type ownWrites struct {
	mu      sync.Mutex
	pending int
	until   time.Time
}

func (o *ownWrites) begin(now time.Time) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.pending++
	o.until = now.Add(ownWriteWindow)
}

// abort undoes begin when the Write failed (so no event will follow).
func (o *ownWrites) abort() {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.pending > 0 {
		o.pending--
	}
}

// consume reports whether an event at now is the echo of one of our own Writes.
func (o *ownWrites) consume(now time.Time) bool {
	o.mu.Lock()
	defer o.mu.Unlock()

	if o.pending > 0 && now.Before(o.until) {
		o.pending--
		return true
	}

	// An expired window means any remaining pending count is stale.
	if now.After(o.until) {
		o.pending = 0
	}

	return false
}

// Compile-time assertion: this backend can report changes.
var _ clipboard.Notifier = (*Clipboard)(nil)

// Changes subscribes to X11 selection-owner changes of the CLIPBOARD selection (XFixes
// SelectSelectionInput) and reports one clipboard.Change per copy made by something other than
// this Clipboard's own Write. It replaces polling: an idle clipboard costs nothing, and copying
// identical content a second time is a new event, which polling can never see.
//
// It talks to the X server over a pure-Go X11 connection (github.com/jezek/xgb); xclip is still
// used for transferring the content. If the connection or the XFixes extension is unavailable
// an error is returned and the caller keeps polling. The channel is closed when ctx is done or
// the connection to the server is lost (callers must then fall back to polling). It holds only
// the latest change: bursts coalesce, because the consumer's reaction is "read the current
// clipboard", for which only the last event matters.
func (c *Clipboard) Changes(ctx context.Context) (<-chan clipboard.Change, error) {
	conn, err := xgb.NewConnDisplay(c.Display)
	if err != nil {
		return nil, fmt.Errorf("%w: connect to X server: %v", clipboard.ErrUnavailable, err)
	}

	cleanup := func(cause error) (<-chan clipboard.Change, error) {
		conn.Close()
		return nil, fmt.Errorf("%w: %v", clipboard.ErrUnavailable, cause)
	}

	if err := xfixes.Init(conn); err != nil {
		return cleanup(fmt.Errorf("XFixes extension unavailable: %w", err))
	}

	ver, err := xfixes.QueryVersion(conn, 5, 0).Reply()
	if err != nil {
		return cleanup(fmt.Errorf("XFixes version query: %w", err))
	}
	if ver.MajorVersion < 2 {
		return cleanup(fmt.Errorf("XFixes %d.%d is too old (selection events need 2.0)", ver.MajorVersion, ver.MinorVersion))
	}

	screen := xproto.Setup(conn).DefaultScreen(conn)

	// An unmapped, input-only window whose only job is to receive the events.
	wid, err := xproto.NewWindowId(conn)
	if err != nil {
		return cleanup(err)
	}
	if err := xproto.CreateWindowChecked(conn, 0, wid, screen.Root, 0, 0, 1, 1, 0,
		xproto.WindowClassInputOnly, 0, 0, nil).Check(); err != nil {
		return cleanup(fmt.Errorf("create event window: %w", err))
	}

	atom, err := xproto.InternAtom(conn, false, uint16(len("CLIPBOARD")), "CLIPBOARD").Reply()
	if err != nil {
		return cleanup(fmt.Errorf("intern CLIPBOARD: %w", err))
	}

	if err := xfixes.SelectSelectionInputChecked(conn, wid, atom.Atom,
		xfixes.SelectionEventMaskSetSelectionOwner).Check(); err != nil {
		return cleanup(fmt.Errorf("select selection input: %w", err))
	}

	out := make(chan clipboard.Change, 1)
	loopDone := make(chan struct{})

	// Unblock WaitForEvent when the caller is done.
	go func() {
		select {
		case <-ctx.Done():
			conn.Close()
		case <-loopDone:
		}
	}()

	go func() {
		defer close(out)
		defer close(loopDone)

		for {
			ev, xerr := conn.WaitForEvent()
			if ev == nil && xerr == nil {
				return // connection closed
			}
			if xerr != nil {
				continue // an asynchronous protocol error for a request we do not care about
			}

			sn, ok := ev.(xfixes.SelectionNotifyEvent)
			if !ok || sn.Selection != atom.Atom {
				continue
			}

			if c.own.consume(time.Now()) {
				continue
			}

			change := clipboard.Change{Token: fmt.Sprintf("%d:%d:%d", sn.Owner, sn.SelectionTimestamp, sn.Timestamp)}

			// Coalesce: keep only the newest pending change.
			select {
			case out <- change:
			default:
				select {
				case <-out:
				default:
				}
				select {
				case out <- change:
				default:
				}
			}
		}
	}()

	return out, nil
}
