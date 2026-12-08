package logging

import (
	"context"
	"log/slog"
	"sync"
	"time"
)

// ThrottleEvery is how often a Throttled log used for an outage writes at
// most: one line every 10 seconds.
const ThrottleEvery = 10 * time.Second

// Throttled writes a line at most once per interval and counts the ones it
// skipped, reported with the next one it writes. It is for failures that
// hit every request during an outage (Postgres or Redis down): one line per
// request would flood the log and bury everything else, while one line
// every few seconds still says the outage goes on and how big it is. It is
// safe for concurrent use.
type Throttled struct {
	every time.Duration
	now   func() time.Time

	mu      sync.Mutex
	next    time.Time // no line before this
	skipped int       // lines not written since the last one
}

// NewThrottled returns a Throttled log writing at most once every every,
// by the clock now (time.Now, or a fake in tests).
func NewThrottled(every time.Duration, now func() time.Time) *Throttled {
	return &Throttled{every: every, now: now}
}

// Warn writes msg with args at WARN, through the default logger, unless a
// line was written less than every ago; then it only counts it. A written
// line carries "skipped", the number of lines left out since the previous
// one.
func (l *Throttled) Warn(ctx context.Context, msg string, args ...any) {
	l.log(ctx, slog.LevelWarn, msg, args)
}

// Error is Warn at ERROR: for what should never happen, which someone must
// look at, but which a client could still repeat on every request.
func (l *Throttled) Error(ctx context.Context, msg string, args ...any) {
	l.log(ctx, slog.LevelError, msg, args)
}

func (l *Throttled) log(ctx context.Context, level slog.Level, msg string, args []any) {
	l.mu.Lock()
	now := l.now()
	if now.Before(l.next) {
		l.skipped++
		l.mu.Unlock()
		return
	}
	skipped := l.skipped
	l.skipped, l.next = 0, now.Add(l.every)
	l.mu.Unlock()

	slog.Log(ctx, level, msg, append(args, "skipped", skipped)...)
}
