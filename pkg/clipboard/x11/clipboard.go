// Package x11 is the xclip-based clipboard backend for X11 and XWayland.
//
// It lives in its own package so that the clipboard types (pkg/clipboard) stay free of any
// backend: a future Wayland backend is a sibling package that implements the same interfaces
// and inherits nothing from here.
package x11

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/Brijesh-Thakkar/clipshare/pkg/clipboard"
)

// DefaultMaxBytes bounds what one Read will accept from xclip.
const DefaultMaxBytes int64 = 10 * 1024 * 1024

// DefaultTimeout bounds one xclip run. A multi-megabyte image takes tens of milliseconds locally; this only
// has to be longer than a slow but live application, and short enough that a hung one is given up on.
const DefaultTimeout = 20 * time.Second

// maxTargetsBytes bounds the answer to a TARGETS query (a few dozen atom names in practice).
const maxTargetsBytes = 64 * 1024

// Clipboard implements clipboard.Clipboard using xclip.
type Clipboard struct {
	// Display, if set, is the X display xclip talks to (for example ":97"), overriding
	// $DISPLAY and ignoring $XAUTHORITY. Empty means "use the process environment", which
	// is what the daemon does. Tests set it to a private server so that they can never touch
	// the developer's real clipboard.
	Display string

	// MaxBytes caps how much content a Read accepts (0 means DefaultMaxBytes). A larger
	// clipboard is reported as ErrTooLarge and xclip is stopped, rather than buffered.
	MaxBytes int64

	// Timeout bounds every xclip run (0 means DefaultTimeout). The caller's context is the daemon's
	// lifetime and has no deadline, so without this a selection owner that stalls mid-transfer (an INCR
	// transfer that never finishes) would block the watcher, and with it every later copy, forever.
	Timeout time.Duration

	// own tracks this Clipboard's own Writes so Changes does not report them back.
	own ownWrites
}

// Compile-time assertion that Clipboard implements the backend interface.
var _ clipboard.Clipboard = (*Clipboard)(nil)

func (x *Clipboard) maxBytes() int64 {
	if x.MaxBytes > 0 {
		return x.MaxBytes
	}
	return DefaultMaxBytes
}

// command builds an xclip invocation for this clipboard's display.
func (x *Clipboard) command(ctx context.Context, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, "xclip", args...)

	if x.Display != "" {
		env := make([]string, 0, len(os.Environ())+1)
		for _, kv := range os.Environ() {
			if strings.HasPrefix(kv, "DISPLAY=") || strings.HasPrefix(kv, "XAUTHORITY=") || strings.HasPrefix(kv, "WAYLAND_DISPLAY=") {
				continue
			}
			env = append(env, kv)
		}
		cmd.Env = append(env, "DISPLAY="+x.Display)
	}

	return cmd
}

// output runs xclip and returns at most limit bytes of stdout. If xclip produces more, it is
// killed and clipboard.ErrTooLarge is returned, so a huge selection never sits in memory.
func (x *Clipboard) output(parent context.Context, limit int64, args ...string) ([]byte, error) {
	timeout := x.Timeout
	if timeout <= 0 {
		timeout = DefaultTimeout
	}

	ctx, cancel := context.WithTimeout(parent, timeout)
	defer cancel()

	cmd := x.command(ctx, args...)

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, errors.Join(clipboard.ErrUnavailable, err)
	}

	// xclip's stderr holds its diagnosis ("target STRING not available" vs "Can't open display").
	// It never contains clipboard content, only xclip's own messages, so it is safe to keep.
	var stderr boundedBuffer
	cmd.Stderr = &stderr

	if err := cmd.Start(); err != nil {
		return nil, errors.Join(clipboard.ErrUnavailable, err)
	}

	data, readErr := io.ReadAll(io.LimitReader(stdout, limit+1))

	tooLarge := int64(len(data)) > limit
	if tooLarge {
		_ = cmd.Process.Kill()
	}

	waitErr := cmd.Wait()

	if tooLarge {
		return nil, fmt.Errorf("%w: more than %d bytes (the limit is max-payload-size)", clipboard.ErrTooLarge, limit)
	}

	if parent.Err() != nil {
		return nil, parent.Err() // the caller gave up (shutdown), not a fault of the owner
	}

	if ctx.Err() != nil {
		return nil, errors.Join(clipboard.ErrUnavailable, fmt.Errorf("xclip did not finish within %s (selection owner stalled?)", timeout))
	}

	if readErr != nil {
		return nil, errors.Join(clipboard.ErrUnavailable, readErr)
	}

	if waitErr != nil {
		return nil, classify(waitErr, stderr.String())
	}

	return data, nil
}

// boundedBuffer keeps at most 4 KiB of what is written to it.
type boundedBuffer struct{ b bytes.Buffer }

func (w *boundedBuffer) Write(p []byte) (int, error) {
	if room := 4096 - w.b.Len(); room > 0 {
		if len(p) > room {
			w.b.Write(p[:room])
		} else {
			w.b.Write(p)
		}
	}
	return len(p), nil
}

func (w *boundedBuffer) String() string { return strings.TrimSpace(w.b.String()) }

// classify turns a failed xclip into the right clipboard error. xclip exits with status 1 for BOTH
// "nothing (of that type) is on the clipboard" and "cannot reach the X server"; only its message
// tells them apart. Treating both as "empty" (as earlier versions did) made a dead display look
// like an idle user and hid a broken setup indefinitely.
func classify(waitErr error, stderr string) error {
	var exitErr *exec.ExitError
	if errors.As(waitErr, &exitErr) && exitErr.ExitCode() == 1 {
		switch {
		case strings.Contains(stderr, "not available"): // "Error: target STRING not available"
			return clipboard.ErrEmpty
		case stderr == "": // an older xclip that says nothing
			return clipboard.ErrEmpty
		}
	}

	return errors.Join(clipboard.ErrUnavailable, fmt.Errorf("xclip: %w: %s", waitErr, stderr))
}

// targets returns the raw target names the current selection owner offers.
func (x *Clipboard) targets(ctx context.Context) ([]string, error) {
	out, err := x.output(ctx, maxTargetsBytes, "-selection", "clipboard", "-t", "TARGETS", "-o")
	if err != nil {
		return nil, err
	}

	var names []string
	for _, line := range strings.Split(string(out), "\n") {
		if line = strings.TrimSpace(line); line != "" {
			names = append(names, line)
		}
	}

	return names, nil
}

// textTargets are the X targets that carry text, best first. UTF8_STRING must come before
// STRING (Latin-1) or non-ASCII text would be mangled.
var textTargets = []string{"UTF8_STRING", "text/plain;charset=utf-8", "text/plain", "STRING", "TEXT"}

const pngTarget = "image/png"

// Formats reports which supported formats the current selection offers, best first (an image
// before text, since an image on the clipboard is the more specific copy). It asks only for the
// TARGETS list, never the content.
func (x *Clipboard) Formats(ctx context.Context) ([]clipboard.Format, error) {
	names, err := x.targets(ctx)
	if err != nil {
		return nil, err
	}

	formats := orderFor(names)

	if len(formats) == 0 {
		// An empty clipboard answers TARGETS with an error (ErrEmpty above). Reaching here means the owner offered
		// something, just nothing we carry: say what, so the user can be told why the copy was not shared.
		if offered := interestingTargets(names); len(offered) > 0 {
			return nil, &clipboard.NoSupportedFormatError{Offered: offered}
		}
		return nil, clipboard.ErrEmpty
	}

	return formats, nil
}

// protocolTargets are X selection housekeeping targets every owner offers; they say nothing about the content.
var protocolTargets = map[string]bool{
	"TARGETS": true, "TIMESTAMP": true, "MULTIPLE": true, "SAVE_TARGETS": true, "DELETE": true,
	"INSERT_PROPERTY": true, "INSERT_SELECTION": true, "LENGTH": true, "LIST_LENGTH": true, "ATOM": true,
}

// interestingTargets keeps the target names that describe content, at most eight, for the "not synced" message.
func interestingTargets(names []string) []string {
	var out []string
	for _, n := range names {
		if protocolTargets[n] {
			continue
		}
		out = append(out, n)
		if len(out) == 8 {
			break
		}
	}
	return out
}

// orderFor maps the raw target names a selection owner offers to the supported formats, best first:
// an image before text, since an image on the clipboard is the more specific copy.
func orderFor(names []string) []clipboard.Format {
	have := make(map[string]bool, len(names))
	for _, n := range names {
		have[n] = true
	}

	var formats []clipboard.Format

	if have[pngTarget] {
		formats = append(formats, clipboard.FormatPNG)
	}

	for _, t := range textTargets {
		if have[t] {
			formats = append(formats, clipboard.FormatText)
			break
		}
	}

	return formats
}

// Read retrieves the clipboard payload for format. The content is validated before it is
// returned, so a selection owner that offers "image/png" but supplies something else is not
// passed on to peers.
func (x *Clipboard) Read(ctx context.Context, format clipboard.Format) (clipboard.Item, error) {
	var args []string

	switch format {
	case clipboard.FormatPNG:
		args = []string{"-selection", "clipboard", "-t", pngTarget, "-o"}

	case clipboard.FormatText:
		// Almost every owner offers UTF8_STRING, so ask for it directly: one xclip process instead of
		// two (no TARGETS round trip). Only if that target is not available do we look at what is
		// offered and pick the best text target.
		args = []string{"-selection", "clipboard", "-t", textTargets[0], "-o"}

		data, err := x.output(ctx, x.maxBytes(), args...)
		if errors.Is(err, clipboard.ErrEmpty) {
			args = x.fallbackTextArgs(ctx)
			data, err = x.output(ctx, x.maxBytes(), args...)
		}

		return x.finish(data, err, clipboard.FormatText)

	default:
		return clipboard.Item{}, clipboard.ErrUnsupported
	}

	data, err := x.output(ctx, x.maxBytes(), args...)

	return x.finish(data, err, format)
}

// finish turns the bytes xclip produced into a validated item.
func (x *Clipboard) finish(data []byte, err error, format clipboard.Format) (clipboard.Item, error) {
	if err != nil {
		return clipboard.Item{}, err
	}

	if len(data) == 0 {
		return clipboard.Item{}, clipboard.ErrEmpty
	}

	item := clipboard.Item{Data: data, Format: format}

	if err := clipboard.Validate(item); err != nil {
		return clipboard.Item{}, err
	}

	return item, nil
}

// fallbackTextArgs picks the best text target the owner actually offers, or lets xclip choose.
func (x *Clipboard) fallbackTextArgs(ctx context.Context) []string {
	args := []string{"-selection", "clipboard"}

	if names, err := x.targets(ctx); err == nil {
		for _, t := range textTargets {
			for _, n := range names {
				if n == t {
					return append(args, "-t", t, "-o")
				}
			}
		}
	}

	return append(args, "-o")
}

// Write places item on the clipboard. The item is validated first: an application the user pastes
// into will decode it, so an invalid image is refused here rather than handed to them.
func (x *Clipboard) Write(ctx context.Context, item clipboard.Item) error {
	if len(item.Data) == 0 {
		return clipboard.ErrEmpty
	}

	if int64(len(item.Data)) > x.maxBytes() {
		return clipboard.ErrTooLarge
	}

	var args []string

	switch item.Format {
	case clipboard.FormatText:
		args = []string{"-selection", "clipboard", "-i"}

	case clipboard.FormatPNG:
		args = []string{"-selection", "clipboard", "-t", pngTarget, "-i"}

	default:
		return clipboard.ErrUnsupported
	}

	if err := clipboard.Validate(item); err != nil {
		return err
	}

	cmd := x.command(ctx, args...)
	cmd.Stdin = bytes.NewReader(item.Data)

	// This Write will produce a selection-owner event; Changes must not report it as a copy.
	x.own.begin(time.Now())

	// xclip forks into the background to serve the selection and the parent exits once it owns it;
	// with a bytes.Reader on Stdin, exec copies the data in a goroutine and Run waits for it.
	if err := cmd.Run(); err != nil {
		x.own.abort()

		if ctx.Err() != nil {
			return ctx.Err()
		}

		return errors.Join(clipboard.ErrUnavailable, fmt.Errorf("xclip write: %w", err))
	}

	return nil
}
