// Package secret loads the pre-shared password from a protected source.
//
// The password never travels on the command line. A file source is accepted
// only if it is a regular file owned by the current user and not accessible
// to group or others, so a misconfigured (world-readable) secret fails loudly
// instead of being used silently.
package secret

import (
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"syscall"
)

// MaxSecretSize bounds how much is read from a secret source, so a wrong
// path (e.g. a large file or /dev/zero-like input) cannot exhaust memory.
const MaxSecretSize = 4096

// StdinPath is the path value that selects standard input.
const StdinPath = "-"

// Loader reads secrets. Its fields exist so callers (and tests, and a
// systemd LoadCredential setup) can inject the identity and stdin used.
type Loader struct {
	// UID is the user id the secret file must be owned by.
	UID int
	// Stdin is read when the path is "-".
	Stdin io.Reader
}

// NewLoader returns a Loader for the current process.
func NewLoader() Loader {
	return Loader{UID: os.Getuid(), Stdin: os.Stdin}
}

// Load returns the secret at path, or from stdin when path is "-".
// One trailing line ending is trimmed. Errors never include secret content.
func (l Loader) Load(path string) (string, error) {
	if path == StdinPath {
		if l.Stdin == nil {
			return "", errors.New("read secret from stdin: no stdin available")
		}
		return finish(l.Stdin, "stdin")
	}

	f, err := os.Open(path)
	if err != nil {
		return "", fmt.Errorf("open secret file %q: %w", path, err)
	}
	defer f.Close()

	// Stat the opened descriptor, not the path, so the file we validate is
	// the file we read (no check-then-use race).
	info, err := f.Stat()
	if err != nil {
		return "", fmt.Errorf("stat secret file %q: %w", path, err)
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("secret file %q is not a regular file", path)
	}
	if perm := info.Mode().Perm(); perm&0o077 != 0 {
		return "", fmt.Errorf(
			"secret file %q has mode %04o; it must not be accessible to group or others (run: chmod 600 %s)",
			path, perm, path,
		)
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return "", fmt.Errorf("secret file %q: cannot determine owner on this platform", path)
	}
	if int(st.Uid) != l.UID {
		return "", fmt.Errorf(
			"secret file %q is owned by uid %d, but clipshare runs as uid %d",
			path, st.Uid, l.UID,
		)
	}

	return finish(f, fmt.Sprintf("secret file %q", path))
}

func finish(r io.Reader, what string) (string, error) {
	data, err := io.ReadAll(io.LimitReader(r, MaxSecretSize+1))
	if err != nil {
		return "", fmt.Errorf("read %s: %w", what, err)
	}
	if len(data) > MaxSecretSize {
		return "", fmt.Errorf("%s exceeds %d bytes", what, MaxSecretSize)
	}

	s := string(data)
	s = strings.TrimSuffix(s, "\n")
	s = strings.TrimSuffix(s, "\r")

	if strings.TrimSpace(s) == "" {
		return "", fmt.Errorf("%s is empty", what)
	}
	return s, nil
}
