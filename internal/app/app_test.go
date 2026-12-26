package app

import (
	"context"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strings"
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
