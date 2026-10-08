package e2e

import (
	"strings"
	"testing"
	"time"

	clipcrypto "github.com/Brijesh-Thakkar/clipshare/pkg/crypto"
)

// Only copies made AFTER the daemon started are synced. Whatever is on the clipboard when it starts may be hours old (a password
// copied this morning); it used to be treated as a fresh copy and sent to the first peer that appeared.
//
// The real daemon, the real xclip and a real X server, with a genuine signed peer. The old item is copied before the daemon
// exists; the daemon says it saw it and is not syncing it; the peer then appears, and the first thing that reaches it is the NEW
// copy. Order makes the check positive rather than a wait for something not to happen: a held old item is delivered the moment a
// peer is discovered, so it would arrive before the new one.
func TestWhatTheClipboardHeldAtStartupIsNotSynced(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping daemon process test in short mode")
	}
	for _, backend := range []string{"auto", "xclip"} { // change events, then polling
		t.Run(backend, func(t *testing.T) {
			display := privateXvfb(t)
			const old, fresh = "copied-hours-ago-before-the-daemon-started", "copied-after-the-daemon-started"
			copyOnDisplay(t, display, old)

			// A fast poll: the old item must have been looked at (and wrongly held) well before the peer shows up, or a regression would
			// go unseen because the new copy replaced the held one before the first tick.
			udp, logs := startDaemonOnDisplay(t, display, "-clipboard-backend", backend, "-interval", "50ms")

			eventually(t, "the daemon to note what was already on the clipboard", 15*time.Second, func() bool {
				return strings.Contains(logs.String(), "already held")
			})

			cipher, err := clipcrypto.NewCipher(daemonPassword)
			if err != nil {
				t.Fatal(err)
			}
			peer := startReceiver(t, udp, cipher)

			// Only now is anything the daemon holds delivered, so a startup item wrongly treated as a copy would reach the peer FIRST.
			eventually(t, "the daemon to discover the peer", 15*time.Second, func() bool {
				return strings.Contains(logs.String(), "a peer appeared")
			})

			copyOnDisplay(t, display, fresh)
			if got := peer.next(t, "the copy made after the daemon started"); got != fresh {
				t.Fatalf("the first item the peer received was %q, want the new copy (the old one must not be synced)", got)
			}

			if strings.Contains(logs.String(), "holding the copy") {
				t.Fatalf("the daemon treated the clipboard's startup content as a copy:\n%s", logs.String())
			}
			if strings.Contains(logs.String(), old) || strings.Contains(logs.String(), fresh) {
				t.Fatal("clipboard content appeared in the logs")
			}
		})
	}
}
