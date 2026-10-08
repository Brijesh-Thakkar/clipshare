package main

import (
	"errors"
	"fmt"
	"runtime"

	"github.com/Brijesh-Thakkar/clipshare/pkg/protocol"
)

// Stamped at build time with -ldflags "-X main.version=... -X main.commit=... -X main.date=..." (the exact command is in the README, and a test builds
// with it). A build without them says so rather than guessing.
var (
	version = ""
	commit  = ""
	date    = ""
)

// errShowVersion is returned by parseOptions for -version; main prints the version and exits 0, before anything that needs a password or a display.
var errShowVersion = errors.New("version requested")

// versionString is the one line `clipshare -version` prints: what is installed, from which commit, when it was built, and which wire protocol it
// speaks (peers must all speak the same one).
func versionString() string {
	v, c, d := version, commit, date
	if v == "" {
		v = "dev"
	}
	if c == "" {
		c = "unknown"
	}
	if d == "" {
		d = "unknown"
	}

	return fmt.Sprintf("clipshare %s (commit %s, built %s, %s, protocol %d)", v, c, d, runtime.Version(), protocol.Version)
}
