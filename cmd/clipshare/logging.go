package main

import (
	"io"
	"log/slog"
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
