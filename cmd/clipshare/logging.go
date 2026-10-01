package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"sync"
)

// setupLogging installs a leveled slog handler as the process default.
//
// slog.SetDefault also redirects the standard `log` package, so every
// existing log.Printf call keeps working and is emitted at INFO level; the
// -log-level setting therefore filters them together with the slog.Debug /
// slog.Warn calls.
//
// With journal=true (stderr is connected to systemd-journald) each line is
// prefixed with a syslog priority and carries no timestamp, because journald
// records its own; without it, a plain key=value text line with a timestamp.
func setupLogging(level string, w io.Writer, journal bool) {
	var lvl slog.Level

	switch level {
	case "debug":
		lvl = slog.LevelDebug
	case "warn":
		lvl = slog.LevelWarn
	case "error":
		lvl = slog.LevelError
	default:
		lvl = slog.LevelInfo
	}

	if journal {
		slog.SetDefault(slog.New(newJournalHandler(w, lvl)))
		return
	}

	slog.SetDefault(slog.New(slog.NewTextHandler(w, &slog.HandlerOptions{Level: lvl})))
}

// underJournald reports whether stdout/stderr are connected to the systemd
// journal. systemd sets JOURNAL_STREAM ("device:inode") in that case.
func underJournald(getenv func(string) string) bool {
	return getenv("JOURNAL_STREAM") != ""
}

// journalHandler formats records as key=value text prefixed with a syslog
// priority ("<3>" error ... "<7>" debug). systemd (SyslogLevelPrefix=, on by
// default) turns the prefix into the journal entry's PRIORITY, so
// `journalctl --user -u clipshare -p warning` and level colouring work, and
// strips it from the message. One record is exactly one Write, and text
// values are quoted, so a newline in a message can never split an entry or
// forge another line's priority.
type journalHandler struct {
	inner slog.Handler // a TextHandler writing into buf
	mu    *sync.Mutex  // guards buf and out; shared by derived handlers
	buf   *bytes.Buffer
	out   io.Writer
}

func newJournalHandler(w io.Writer, level slog.Leveler) slog.Handler {
	buf := &bytes.Buffer{}
	inner := slog.NewTextHandler(buf, &slog.HandlerOptions{
		Level: level,
		ReplaceAttr: func(groups []string, a slog.Attr) slog.Attr {
			if len(groups) == 0 && a.Key == slog.TimeKey {
				return slog.Attr{} // journald timestamps entries itself
			}
			return a
		},
	})
	return &journalHandler{inner: inner, mu: &sync.Mutex{}, buf: buf, out: w}
}

func (h *journalHandler) Enabled(ctx context.Context, l slog.Level) bool {
	return h.inner.Enabled(ctx, l)
}

func (h *journalHandler) Handle(ctx context.Context, r slog.Record) error {
	h.mu.Lock()
	defer h.mu.Unlock()

	h.buf.Reset()
	if err := h.inner.Handle(ctx, r); err != nil {
		return err
	}

	prefix := "<6>"
	switch {
	case r.Level >= slog.LevelError:
		prefix = "<3>"
	case r.Level >= slog.LevelWarn:
		prefix = "<4>"
	case r.Level < slog.LevelInfo:
		prefix = "<7>"
	}

	line := append([]byte(prefix), h.buf.Bytes()...)
	_, err := h.out.Write(line)
	return err
}

func (h *journalHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return &journalHandler{inner: h.inner.WithAttrs(attrs), mu: h.mu, buf: h.buf, out: h.out}
}

func (h *journalHandler) WithGroup(name string) slog.Handler {
	return &journalHandler{inner: h.inner.WithGroup(name), mu: h.mu, buf: h.buf, out: h.out}
}

// fatalf logs at ERROR and exits with status 1.
//
// log.Fatalf must not be used after setupLogging: the standard logger is
// routed through slog at INFO, so with -log-level warn or error a fatal
// startup message would be filtered out and the daemon would exit silently.
// ERROR is never filtered.
func fatalf(format string, args ...any) {
	slog.Error(fmt.Sprintf(format, args...))
	os.Exit(1)
}

// exitConfig is the process exit status for configuration errors: sysexits.h
// EX_CONFIG (78). A service manager can then refuse to restart-loop on a
// problem only a human can fix (bad flag, bad config file, missing or
// unreadable password), via systemd's RestartPreventExitStatus=78, while
// still restarting after genuine runtime failures (exit status 1).
const exitConfig = 78

// fatalConfig is fatalf for configuration errors: it exits with exitConfig.
func fatalConfig(format string, args ...any) {
	slog.Error(fmt.Sprintf(format, args...))
	os.Exit(exitConfig)
}
