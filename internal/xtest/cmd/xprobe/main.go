// Command xprobe asks an X server, over the SAME connection route the daemon's change-event subscription uses
// (jezek/xgb, which dials only the /tmp/.X11-unix/X<n> socket file), who owns the CLIPBOARD selection.
//
//	xprobe :70   ->   "owner=none" or "owner=<hex window id>"
//
// It exists for scripts/netns-test.sh: network namespaces do not isolate that socket file, and xclip (libxcb)
// reaches the server by a different route (the abstract socket), so only a probe through this route can show that
// the daemon will talk to the server it is supposed to.
package main

import (
	"fmt"
	"os"

	"github.com/jezek/xgb"
	"github.com/jezek/xgb/xproto"
)

func main() {
	if len(os.Args) != 2 {
		fmt.Fprintln(os.Stderr, "usage: xprobe DISPLAY")
		os.Exit(2)
	}
	c, err := xgb.NewConnDisplay(os.Args[1])
	if err != nil {
		fmt.Fprintln(os.Stderr, "cannot connect:", err)
		os.Exit(3)
	}
	defer c.Close()

	a, err := xproto.InternAtom(c, false, uint16(len("CLIPBOARD")), "CLIPBOARD").Reply()
	if err != nil {
		fmt.Fprintln(os.Stderr, "intern:", err)
		os.Exit(3)
	}
	r, err := xproto.GetSelectionOwner(c, a.Atom).Reply()
	if err != nil {
		fmt.Fprintln(os.Stderr, "get owner:", err)
		os.Exit(3)
	}
	if r.Owner == 0 {
		fmt.Println("owner=none")
		return
	}
	fmt.Printf("owner=%#x\n", uint32(r.Owner))
}
