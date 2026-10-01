package main

import (
	"fmt"
	"io"
	"log/slog"
	"os"
)

// setupLogging installs a leveled slog handler as the process default.
//
// slog.SetDefault also redirects the standard `log` package, so every
// existing log.Printf call keeps working and is emitted at INFO level; the
// -log-level setting therefore filters them together with the slog.Debug /
// slog.Warn calls. The text handler writes key=value lines to w (stderr),
// which journald captures as-is under systemd.
func setupLogging(level string, w io.Writer) {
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

	slog.SetDefault(slog.New(slog.NewTextHandler(w, &slog.HandlerOptions{Level: lvl})))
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
