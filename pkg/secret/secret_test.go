package secret

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeSecret(t *testing.T, content string, mode os.FileMode) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "pw")
	if err := os.WriteFile(path, []byte(content), mode); err != nil {
		t.Fatal(err)
	}
	// WriteFile is subject to umask; force the exact mode.
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestLoadFileAcceptsStrictModes(t *testing.T) {
	for _, mode := range []os.FileMode{0o600, 0o400} {
		path := writeSecret(t, "correct horse battery staple\n", mode)
		l := Loader{UID: os.Getuid()}
		got, err := l.Load(path)
		if err != nil {
			t.Fatalf("mode %o: %v", mode, err)
		}
		if got != "correct horse battery staple" {
			t.Fatalf("mode %o: trailing newline not trimmed: %q", mode, got)
		}
	}
}

func TestLoadFileRejectsLoosePermissions(t *testing.T) {
	for _, mode := range []os.FileMode{0o640, 0o604, 0o644, 0o660, 0o666, 0o700 | 0o070} {
		path := writeSecret(t, "secret-value-xyz", mode)
		l := Loader{UID: os.Getuid()}
		_, err := l.Load(path)
		if err == nil {
			t.Fatalf("mode %o: expected refusal", mode)
		}
		if strings.Contains(err.Error(), "secret-value-xyz") {
			t.Fatalf("error leaks the secret: %v", err)
		}
	}
}

func TestLoadFileRejectsForeignOwner(t *testing.T) {
	path := writeSecret(t, "abc", 0o600)
	l := Loader{UID: os.Getuid() + 1}
	if _, err := l.Load(path); err == nil {
		t.Fatal("expected refusal for file not owned by the current user")
	}
}

func TestLoadFileRejectsBadInputs(t *testing.T) {
	l := Loader{UID: os.Getuid()}

	if _, err := l.Load(filepath.Join(t.TempDir(), "missing")); err == nil {
		t.Fatal("missing file must fail")
	}
	if _, err := l.Load(t.TempDir()); err == nil {
		t.Fatal("directory must fail")
	}
	for _, c := range []string{"", "\n", "   \r\n"} {
		if _, err := l.Load(writeSecret(t, c, 0o600)); err == nil {
			t.Fatalf("empty/blank secret %q must fail", c)
		}
	}
	big := strings.Repeat("a", MaxSecretSize+1)
	if _, err := l.Load(writeSecret(t, big, 0o600)); err == nil {
		t.Fatal("oversized secret must fail")
	}
}

func TestLoadTrimsOnlyOneLineEnding(t *testing.T) {
	l := Loader{UID: os.Getuid()}
	for in, want := range map[string]string{
		"pw\n":   "pw",
		"pw\r\n": "pw",
		"pw":     "pw",
		" pw \n": " pw ", // interior/leading spaces are part of the secret
		"p\nw\n": "p\nw",
	} {
		got, err := l.Load(writeSecret(t, in, 0o600))
		if err != nil || got != want {
			t.Fatalf("in %q: got %q err %v, want %q", in, got, err, want)
		}
	}
}

func TestLoadStdin(t *testing.T) {
	l := Loader{UID: os.Getuid(), Stdin: strings.NewReader("piped-secret\n")}
	got, err := l.Load("-")
	if err != nil || got != "piped-secret" {
		t.Fatalf("got %q err %v", got, err)
	}

	l = Loader{UID: os.Getuid(), Stdin: strings.NewReader("")}
	if _, err := l.Load("-"); err == nil {
		t.Fatal("empty stdin must fail")
	}

	l = Loader{UID: os.Getuid(), Stdin: strings.NewReader(strings.Repeat("a", MaxSecretSize+10))}
	if _, err := l.Load("-"); err == nil {
		t.Fatal("oversized stdin must fail")
	}
}
