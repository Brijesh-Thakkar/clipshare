package main

import (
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
		got, err := resolvePassword(good, loader)
		if err != nil || got != "from-file" {
			t.Fatalf("got %q err %v", got, err)
		}
	})

	t.Run("no source is an error that says what to use", func(t *testing.T) {
		_, err := resolvePassword("", loader)
		if err == nil || !strings.Contains(err.Error(), "-password-file") || !strings.Contains(err.Error(), "stdin") {
			t.Fatalf("err = %v", err)
		}
	})

	t.Run("loose file is refused", func(t *testing.T) {
		bad := filepath.Join(dir, "bad")
		if err := os.WriteFile(bad, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		_ = os.Chmod(bad, 0o644)
		if _, err := resolvePassword(bad, loader); err == nil {
			t.Fatal("expected error")
		}
	})
}
