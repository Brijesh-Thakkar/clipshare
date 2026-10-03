// Package x11 is the xclip-based clipboard backend for X11 and XWayland.
//
// It lives in its own package so that the clipboard types (pkg/clipboard) stay free of any
// backend: a future Wayland backend is a sibling package that implements the same interfaces
// and inherits nothing from here.
package x11

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"strings"

	"github.com/Brijesh-Thakkar/clipshare/pkg/clipboard"
)

// Clipboard implements clipboard.Clipboard using xclip.
type Clipboard struct {
	// Display, if set, is the X display xclip talks to (for example ":97"), overriding
	// $DISPLAY and ignoring $XAUTHORITY. Empty means "use the process environment", which
	// is what the daemon does. Tests set it to a private server so that they can never touch
	// the developer's real clipboard.
	Display string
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

// Compile-time assertion that Clipboard implements the backend interface.
var _ clipboard.Clipboard = (*Clipboard)(nil)

// Read retrieves the current clipboard contents from the X11 clipboard.
func (x *Clipboard) Read(
	ctx context.Context,
	format clipboard.Format,
) (clipboard.Item, error) {

	// Phase 1 supports text clipboard contents only.
	if format != clipboard.FormatText {
		return clipboard.Item{}, clipboard.ErrUnsupported
	}

	// Run xclip:
	//
	// xclip -selection clipboard -o
	//
	// -selection clipboard -> use the CLIPBOARD selection
	// -o                   -> output clipboard contents to stdout
	cmd := x.command(ctx, "-selection", "clipboard", "-o")

	// Execute xclip and capture its stdout.
	data, err := cmd.Output()
	if err != nil {
		// If the context expired or was cancelled,
		// return the context error directly.
		if ctx.Err() != nil {
			return clipboard.Item{}, ctx.Err()
		}

		// xclip exits with status 1 when there is no
		// clipboard selection available.
		//
		// Treat this as an empty clipboard rather than
		// treating it as a system/backend failure.
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 {
			return clipboard.Item{}, clipboard.ErrEmpty
		}

		// Any other xclip failure means the clipboard
		// backend is unavailable.
		return clipboard.Item{}, errors.Join(clipboard.ErrUnavailable, err)
	}

	// xclip succeeded but returned no data.
	if len(data) == 0 {
		return clipboard.Item{}, clipboard.ErrEmpty
	}

	return clipboard.Item{
		Data:   data,
		Format: format,
	}, nil
}

// Write writes the provided clipboard item to the X11 clipboard.
func (x *Clipboard) Write(
	ctx context.Context,
	item clipboard.Item,
) error {

	// Phase 1 supports text clipboard contents only.
	if item.Format != clipboard.FormatText {
		return clipboard.ErrUnsupported
	}

	// An empty payload is not a valid clipboard item
	// for the current Phase 1 API.
	if len(item.Data) == 0 {
		return clipboard.ErrEmpty
	}

	// Run xclip:
	//
	// xclip -selection clipboard -i
	//
	// -selection clipboard -> use the CLIPBOARD selection
	// -i                   -> read clipboard data from stdin
	cmd := x.command(ctx, "-selection", "clipboard", "-i")

	// Create a pipe connected to xclip's stdin.
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return errors.Join(clipboard.ErrUnavailable, err)
	}

	// Start xclip before writing to its stdin.
	if err := cmd.Start(); err != nil {
		return errors.Join(clipboard.ErrUnavailable, err)
	}

	// Write the clipboard payload to xclip.
	_, writeErr := stdin.Write(item.Data)

	// Close stdin so xclip receives EOF and knows
	// that there is no more input.
	closeErr := stdin.Close()

	// Wait for xclip to finish.
	waitErr := cmd.Wait()

	// Handle errors from writing the payload.
	if writeErr != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}

		return errors.Join(clipboard.ErrUnavailable, writeErr)
	}

	// Handle errors while closing stdin.
	if closeErr != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}

		return errors.Join(clipboard.ErrUnavailable, closeErr)
	}

	// Handle errors reported by xclip itself.
	if waitErr != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}

		return errors.Join(clipboard.ErrUnavailable, waitErr)
	}

	return nil
}
