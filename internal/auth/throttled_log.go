package auth

import (
	"context"
	"log/slog"
	"sync"
	"time"
)

// throttledLogEvery is how often a throttledLog writes at most.
const throttledLogEvery = 10 * time.Second

// throttledLog writes a warning at most once per interval and counts the
// ones it skipped, reported with the next one it writes. It is for
// failures that hit every request during an outage (Postgres or Redis
// down): one line per request would flood the log and bury everything
// else, while one line every few seconds still says the outage goes on
// and how big it is.
type throttledLog struct {
	every time.Duration
	now   func() time.Time // replaced in tests

	mu      sync.Mutex
	next    time.Time // no line before this
	skipped int       // lines not written since the last one
}

func newThrottledLog(every time.Duration) *throttledLog {
	return &throttledLog{every: every, now: time.Now}
}

// warn writes msg with args at WARN, unless a line was written less than
// every ago; then it only counts it. A written line carries "skipped", the
// number of lines left out since the previous one.
func (l *throttledLog) warn(ctx context.Context, msg string, args ...any) {
	l.log(ctx, slog.LevelWarn, msg, args)
}

// error is warn at ERROR: for what should never happen, which someone
// must look at, but which a client could still repeat on every request.
func (l *throttledLog) error(ctx context.Context, msg string, args ...any) {
	l.log(ctx, slog.LevelError, msg, args)
}

func (l *throttledLog) log(ctx context.Context, level slog.Level, msg string, args []any) {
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
