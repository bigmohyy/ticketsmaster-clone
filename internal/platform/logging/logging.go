// Package logging creates the application's logger.
package logging

import (
	"io"
	"log/slog"
)

// New returns a logger suited to the environment:
//   - development: readable text lines, including debug messages;
//   - anything else: JSON, one object per line, from info level up, so log
//     tools can search and filter by field.
func New(env string, out io.Writer) *slog.Logger {
	if env == "development" {
		return slog.New(slog.NewTextHandler(out, &slog.HandlerOptions{Level: slog.LevelDebug}))
	}
	return slog.New(slog.NewJSONHandler(out, &slog.HandlerOptions{Level: slog.LevelInfo}))
}
