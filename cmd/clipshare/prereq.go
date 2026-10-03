package main

import (
	"errors"
)

// checkClipboardPrereqs verifies, at startup, what the X11 clipboard backend
// needs: an X display and the xclip binary.
//
// Without this the daemon starts "successfully" and then fails every poll
// silently (clipboard read errors are retried quietly by design), which looks
// to the user like sync simply not working. Failing fast with the reason is
// far easier to diagnose, and exiting with the config status (78) stops a
// service manager from restart-looping on something it cannot fix.
func checkClipboardPrereqs(
	getenv func(string) string,
	lookPath func(string) (string, error),
) error {
	if getenv("DISPLAY") == "" {
		return errors.New(
			"DISPLAY is not set, so the X11 clipboard (xclip) cannot be reached; " +
				"start clipshare from your graphical session, or under systemd run: " +
				"systemctl --user import-environment DISPLAY XAUTHORITY WAYLAND_DISPLAY",
		)
	}

	if _, err := lookPath("xclip"); err != nil {
		return errors.New("xclip was not found in PATH; install it (for example: sudo apt install xclip)")
	}

	return nil
}
