package app

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"
)

// startServe runs Serve on a free port with handler, and returns the base
// URL, the cancel that starts the shutdown, and the channel Serve's result
// arrives on.
func startServe(t *testing.T, handler http.Handler, shutdownTimeout time.Duration) (string, context.CancelFunc, <-chan error) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	ready := make(chan string, 1)
	done := make(chan error, 1)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	go func() {
		done <- Serve(ctx, logger, &http.Server{Handler: handler}, ln, shutdownTimeout, func(addr string) { ready <- addr })
	}()
	select {
	case addr := <-ready:
		return "http://" + addr, cancel, done
	case err := <-done:
		t.Fatalf("Serve returned before it was ready: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("Serve never reported ready")
	}
	return "", nil, nil
}

// A request in flight when the shutdown starts still gets its whole answer,
// and Serve returns nil once it has; a new connection afterwards is refused.
func TestServeLetsRequestsInFlightFinish(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	url, cancel, done := startServe(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(entered)
		<-release
		_, _ = io.WriteString(w, "finished")
	}), 5*time.Second)

	answer := make(chan string, 1)
	go func() {
		resp, err := http.Get(url)
		if err != nil {
			answer <- "error: " + err.Error()
			return
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		answer <- string(body)
	}()
	<-entered
	cancel()
	// Serve is waiting for the request: it must not have returned yet.
	select {
	case err := <-done:
		t.Fatalf("Serve returned (%v) while a request was still running", err)
	case <-time.After(100 * time.Millisecond):
	}
	close(release)
	if got := <-answer; got != "finished" {
		t.Errorf("the request in flight got %q, want its whole answer", got)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("Serve = %v, want nil after a clean stop", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Serve didn't return after the last request finished")
	}
	if resp, err := http.Get(url); err == nil {
		resp.Body.Close()
		t.Error("a new request after the shutdown was answered, want the connection refused")
	}
}

// A request still running when the shutdown's time is up is cut off, and
// Serve says so.
func TestServeCutsOffRequestsPastTheTimeout(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	defer close(release)
	url, cancel, done := startServe(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(entered)
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}), 50*time.Millisecond)
	go func() {
		if resp, err := http.Get(url); err == nil {
			resp.Body.Close()
		}
	}()
	<-entered
	cancel()
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "requests still running") {
			t.Errorf("Serve = %v, want the requests-still-running error", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Serve didn't give up after its shutdown timeout")
	}
}

// Env.Check names every missing field, so a caller's mistake is an error,
// not a panic halfway through starting.
func TestEnvCheck(t *testing.T) {
	err := Env{}.Check()
	if err == nil || !strings.Contains(err.Error(), "Getenv") || !strings.Contains(err.Error(), "Stdout") {
		t.Errorf("Env{}.Check() = %v, want both fields named", err)
	}
	if err := (Env{Getenv: func(string) string { return "" }, Stdout: io.Discard}).Check(); err != nil {
		t.Errorf("a complete Env: Check() = %v", err)
	}
}

// StartMetrics serves the handler at GET /metrics only, and stop shuts the
// server down: the port then refuses connections.
func TestStartMetrics(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	base := "http://" + ln.Addr().String()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	stop := StartMetrics(logger, ln, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "up 1\n")
	}))

	for path, want := range map[string]int{"/metrics": 200, "/": 404, "/api/v1/holds": 404} {
		resp, err := http.Get(base + path)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != want {
			t.Errorf("GET %s: %d, want %d", path, resp.StatusCode, want)
		}
		if want == 200 && string(body) != "up 1\n" {
			t.Errorf("GET %s: body %q", path, body)
		}
	}

	stopped := make(chan struct{})
	go func() { stop(); close(stopped) }()
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("stop didn't return")
	}
	if c, err := net.DialTimeout("tcp", ln.Addr().String(), time.Second); err == nil {
		_ = c.Close()
		t.Error("the metrics port still accepts connections after stop")
	}
}

// ListenMetrics returns the socket a test passed in, else listens on the
// host and port (127.0.0.1 here, the default METRICS_ADDR).
func TestListenMetrics(t *testing.T) {
	given, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = given.Close() }()
	got, err := Env{MetricsListener: given}.ListenMetrics("127.0.0.1", "1")
	if err != nil || got != given {
		t.Errorf("ListenMetrics with a listener = %v, %v; want the one given", got, err)
	}
	ln, err := Env{}.ListenMetrics("127.0.0.1", "0")
	if err != nil {
		t.Fatal(err)
	}
	if host, _, _ := net.SplitHostPort(ln.Addr().String()); host != "127.0.0.1" {
		t.Errorf("listening on %s, want 127.0.0.1", ln.Addr())
	}
	_ = ln.Close()
	if _, err := (Env{}).ListenMetrics("127.0.0.1", "not-a-port"); err == nil || !strings.Contains(err.Error(), "listen for metrics") {
		t.Errorf("a bad port: %v, want a listen for metrics error", err)
	}
}

// An IPv6 METRICS_ADDR is joined with its port in brackets ([::1]:port):
// a plain host + ":" + port would be "::1:0", which doesn't parse.
func TestListenMetricsIPv6(t *testing.T) {
	probe, err := net.Listen("tcp", "[::1]:0")
	if err != nil {
		t.Skipf("no IPv6 loopback here: %v", err)
	}
	_ = probe.Close()
	ln, err := Env{}.ListenMetrics("::1", "0")
	if err != nil {
		t.Fatalf("ListenMetrics(::1): %v", err)
	}
	defer func() { _ = ln.Close() }()
	if host, _, _ := net.SplitHostPort(ln.Addr().String()); host != "::1" {
		t.Errorf("listening on %s, want ::1", ln.Addr())
	}
}

// A metrics server that can't serve (here, its socket already closed) is
// logged at ERROR, and the program goes on: StartMetrics returned, and
// stop still returns.
func TestStartMetricsFailureIsLoggedNotFatal(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	_ = ln.Close()
	var logs safeBuffer
	logger := slog.New(slog.NewTextHandler(&logs, nil))
	stop := StartMetrics(logger, ln, http.NotFoundHandler())

	deadline := time.Now().Add(5 * time.Second)
	for !strings.Contains(logs.String(), "metrics server failed") {
		if time.Now().After(deadline) {
			t.Fatalf("no ERROR logged; logs: %q", logs.String())
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !strings.Contains(logs.String(), "level=ERROR") {
		t.Errorf("logged %q, want it at ERROR", logs.String())
	}
	stopped := make(chan struct{})
	go func() { stop(); close(stopped) }()
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("stop didn't return after the failure")
	}
}

// safeBuffer is a bytes.Buffer safe for the server's goroutine and the
// test's.
type safeBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *safeBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *safeBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}
