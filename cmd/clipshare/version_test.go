package main

import (
	"errors"
	"strconv"
	"strings"
	"testing"

	"github.com/Brijesh-Thakkar/clipshare/pkg/protocol"
)

func TestVersionFlagAsksForTheVersionAndNeedsNothingElse(t *testing.T) {
	isolate(t)

	// No password, no display, nothing else is required to ask what is installed.
	if _, err := parse(t, "-version"); !errors.Is(err, errShowVersion) {
		t.Fatalf("-version: err = %v, want errShowVersion", err)
	}
	if _, err := parse(t, "--version"); !errors.Is(err, errShowVersion) {
		t.Fatalf("--version: err = %v, want errShowVersion", err)
	}
}

func TestVersionStringNamesVersionCommitDateAndProtocol(t *testing.T) {
	oldV, oldC, oldD := version, commit, date
	defer func() { version, commit, date = oldV, oldC, oldD }()

	version, commit, date = "v9.8.7", "abc1234", "2026-10-08T01:02:03Z"
	got := versionString()
	for _, want := range []string{"clipshare", "v9.8.7", "abc1234", "2026-10-08T01:02:03Z", "protocol " + strconv.Itoa(int(protocol.Version))} {
		if !strings.Contains(got, want) {
			t.Errorf("the version line lacks %q: %s", want, got)
		}
	}

	// A build without -ldflags still says something true.
	version, commit, date = "", "", ""
	got = versionString()
	for _, want := range []string{"dev", "unknown"} {
		if !strings.Contains(got, want) {
			t.Errorf("an unstamped build should say %q: %s", want, got)
		}
	}
}
