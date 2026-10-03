package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Brijesh-Thakkar/clipshare/pkg/secret"
)

func TestResolvePassword(t *testing.T) {
	dir := t.TempDir()
	good := filepath.Join(dir, "pw")
	if err := os.WriteFile(good, []byte("from-file\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	loader := secret.Loader{UID: os.Getuid()}

	t.Run("file", func(t *testing.T) {
		var warn bytes.Buffer
		got, err := resolvePassword("", good, loader, &warn)
		if err != nil || got != "from-file" || warn.Len() != 0 {
			t.Fatalf("got %q err %v warn %q", got, err, warn.String())
		}
	})

	t.Run("deprecated flag warns and names the leak", func(t *testing.T) {
		var warn bytes.Buffer
		got, err := resolvePassword("cli-secret", "", loader, &warn)
		if err != nil || got != "cli-secret" {
			t.Fatalf("got %q err %v", got, err)
		}
		w := warn.String()
		for _, want := range []string{"DEPRECATED", "/proc", "history", "-password-file"} {
			if !strings.Contains(w, want) {
				t.Errorf("warning missing %q: %s", want, w)
			}
		}
		if strings.Contains(w, "cli-secret") {
			t.Error("warning must not echo the password")
		}
	})

	t.Run("both is an error", func(t *testing.T) {
		if _, err := resolvePassword("x", good, loader, &bytes.Buffer{}); err == nil {
			t.Fatal("expected error")
		}
	})

	t.Run("neither is an error", func(t *testing.T) {
		if _, err := resolvePassword("", "", loader, &bytes.Buffer{}); err == nil {
			t.Fatal("expected error")
		}
	})

	t.Run("loose file is refused", func(t *testing.T) {
		bad := filepath.Join(dir, "bad")
		if err := os.WriteFile(bad, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		_ = os.Chmod(bad, 0o644)
		if _, err := resolvePassword("", bad, loader, &bytes.Buffer{}); err == nil {
			t.Fatal("expected error")
		}
	})
}
