package main

import (
	"bytes"
	"log"
	"log/slog"
	"strings"
	"sync"
	"testing"
)

func newJournalLogger(level slog.Level) (*slog.Logger, *bytes.Buffer) {
	var buf bytes.Buffer
	return slog.New(newJournalHandler(&buf, level)), &buf
}

// systemd maps a leading "<N>" on a line to journal priority N (SyslogLevelPrefix),
// which is what makes `journalctl -p warning` and per-level colouring work.
func TestJournalHandlerPrefixesSyslogPriority(t *testing.T) {
	l, buf := newJournalLogger(slog.LevelDebug)
	l.Debug("d")
	l.Info("i")
	l.Warn("w")
	l.Error("e")

	want := []string{"<7>", "<6>", "<4>", "<3>"}
	lines := strings.Split(strings.TrimRight(buf.String(), "\n"), "\n")
	if len(lines) != 4 {
		t.Fatalf("got %d lines: %q", len(lines), buf.String())
	}
	for i, p := range want {
		if !strings.HasPrefix(lines[i], p) {
			t.Errorf("line %d = %q, want prefix %s", i, lines[i], p)
		}
	}
}

func TestJournalHandlerOmitsTimestampAndKeepsAttrs(t *testing.T) {
	l, buf := newJournalLogger(slog.LevelInfo)
	l.With("peer", "10.0.0.2:9090").WithGroup("net").Warn("send failed", "bytes", 42)

	got := buf.String()
	if strings.Contains(got, "time=") {
		t.Errorf("journald adds its own timestamp; line has one too: %q", got)
	}
	for _, want := range []string{`msg="send failed"`, "peer=10.0.0.2:9090", "net.bytes=42", "level=WARN"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in %q", want, got)
		}
	}
}

func TestJournalHandlerRespectsLevelAndStaysOneLinePerRecord(t *testing.T) {
	l, buf := newJournalLogger(slog.LevelWarn)
	l.Info("hidden")
	if buf.Len() != 0 {
		t.Fatalf("info record passed a warn-level handler: %q", buf.String())
	}
	// A newline inside a message must not split it into a second journal entry
	// (which would lose its priority and could be used to forge log lines).
	l.Error("first line\n<7>forged line")
	if n := strings.Count(buf.String(), "\n"); n != 1 {
		t.Fatalf("record spans %d lines: %q", n, buf.String())
	}
}

func TestJournalHandlerIsConcurrencySafe(t *testing.T) {
	l, buf := newJournalLogger(slog.LevelInfo)
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 50; j++ {
				l.Info("tick", "j", j)
			}
		}()
	}
	wg.Wait()
	for _, line := range strings.Split(strings.TrimRight(buf.String(), "\n"), "\n") {
		if !strings.HasPrefix(line, "<6>") || !strings.Contains(line, "msg=tick") {
			t.Fatalf("interleaved/garbled line: %q", line)
		}
	}
}

func TestSetupLoggingUsesJournalFormatWhenRequested(t *testing.T) {
	var buf bytes.Buffer
	setupLogging("info", &buf, true)
	defer setupLogging("info", &bytes.Buffer{}, false)

	log.Printf("via std log") // the std logger is routed through slog
	slog.Warn("via slog")

	out := buf.String()
	if !strings.Contains(out, "<6>") || !strings.Contains(out, "<4>") {
		t.Fatalf("std log / slog lines lack priorities: %q", out)
	}

	buf.Reset()
	setupLogging("info", &buf, false)
	slog.Warn("plain")
	if strings.HasPrefix(buf.String(), "<") || !strings.Contains(buf.String(), "time=") {
		t.Fatalf("non-journal output should be plain text with a time: %q", buf.String())
	}
}

func TestRunningUnderJournald(t *testing.T) {
	for env, want := range map[string]bool{"": false, "8:12345": true} {
		if got := underJournald(func(string) string { return env }); got != want {
			t.Errorf("JOURNAL_STREAM=%q: got %v want %v", env, got, want)
		}
	}
}
