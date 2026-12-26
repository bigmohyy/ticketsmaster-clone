package e2e

import (
	"bytes"
	"regexp"
	"strings"
	"sync"
)

// logBook collects every log line of an environment: each program's own
// logger (its lines carry service=api, worker or fakepay) and slog's
// default logger, which the code shared by all three logs through (those
// lines carry no service). The programs write from many goroutines.
type logBook struct {
	mu      sync.Mutex
	lines   []string
	partial []byte // a line not ended yet
}

// Write implements io.Writer, splitting what it gets into lines.
func (b *logBook) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.partial = append(b.partial, p...)
	for {
		i := bytes.IndexByte(b.partial, '\n')
		if i < 0 {
			break
		}
		b.lines = append(b.lines, string(b.partial[:i]))
		b.partial = b.partial[i+1:]
	}
	return len(p), nil
}

// Lines returns a copy of every complete line so far.
func (b *logBook) Lines() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]string(nil), b.lines...)
}

// errorLines returns the lines logged at ERROR that match none of allowed.
// Every full run since step 3 has had no ERROR line (CI's Postman job fails
// on one), so an end-to-end test does too, unless it expects one.
func errorLines(lines []string, allowed []*regexp.Regexp) []string {
	var out []string
	for _, line := range lines {
		if !strings.Contains(line, "level=ERROR") {
			continue
		}
		ok := false
		for _, re := range allowed {
			if re.MatchString(line) {
				ok = true
				break
			}
		}
		if !ok {
			out = append(out, line)
		}
	}
	return out
}
