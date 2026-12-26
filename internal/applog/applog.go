// Package applog sets up the log of cradle's services.
package applog

import (
	"log/slog"
	"os"
)

// Setup logs to stderr, without timestamps under systemd, whose journal adds
// its own.
func Setup() {
	opts := &slog.HandlerOptions{}
	if os.Getenv("JOURNAL_STREAM") != "" {
		opts.ReplaceAttr = func(_ []string, a slog.Attr) slog.Attr {
			if a.Key == slog.TimeKey {
				return slog.Attr{}
			}
			return a
		}
	}
	slog.SetDefault(slog.New(slog.NewTextHandler(os.Stderr, opts)))
}
