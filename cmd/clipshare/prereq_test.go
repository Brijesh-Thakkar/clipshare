package main

import (
	"errors"
	"strings"
	"testing"
)

func TestClipboardPrerequisites(t *testing.T) {
	found := func(string) (string, error) { return "/usr/bin/xclip", nil }
	missing := func(string) (string, error) { return "", errors.New("not found") }
	env := func(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

	t.Run("ok", func(t *testing.T) {
		if err := checkClipboardPrereqs(env(map[string]string{"DISPLAY": ":0"}), found); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("no DISPLAY names the systemd fix", func(t *testing.T) {
		err := checkClipboardPrereqs(env(nil), found)
		if err == nil {
			t.Fatal("accepted a missing DISPLAY")
		}
		for _, want := range []string{"DISPLAY", "import-environment"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("error should mention %q: %v", want, err)
			}
		}
	})

	t.Run("no xclip says how to install it", func(t *testing.T) {
		err := checkClipboardPrereqs(env(map[string]string{"DISPLAY": ":0"}), missing)
		if err == nil || !strings.Contains(err.Error(), "xclip") {
			t.Fatalf("got %v", err)
		}
	})
}
