package e2e_test

import (
	"bufio"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/bigmohyy/ticketsmaster-clone/internal/e2e"
)

// Group 2: stopping. A stop signal lets the requests in flight finish,
// refuses new ones, and every program returns cleanly.

// TestShutdownFinishesRequestInFlight: a fan sends POST /holds' headers
// and half its body on a raw connection, so the request is in flight; the
// programs are told to stop; once the API refuses new connections, the
// rest of the body is sent. Checks that the fan still gets 201 (the hold
// is made), and that every program then returns nil.
func TestShutdownFinishesRequestInFlight(t *testing.T) {
	env := e2e.Start(t)
	fan := env.NewFan(t)
	seat := env.OnSaleTickets(t, e2e.EventConcert, 1)[0]
	addr := apiAddr(t, env)

	body := fmt.Sprintf(`{"event_id":%d,"ticket_ids":[%d]}`, e2e.EventConcert, seat)
	half := len(body) / 2
	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	head := "POST /api/v1/holds HTTP/1.1\r\n" +
		"Host: " + addr + "\r\n" +
		"Origin: " + e2e.Origin + "\r\n" +
		"Cookie: " + fan.CookieHeader() + "\r\n" +
		"Content-Type: application/json\r\n" +
		fmt.Sprintf("Content-Length: %d\r\n", len(body)) +
		"Connection: close\r\n\r\n"
	if _, err := conn.Write([]byte(head + body[:half])); err != nil {
		t.Fatal(err)
	}
	// Give the server a moment to start reading it: from then on the
	// connection counts as active, and Shutdown waits for it.
	time.Sleep(200 * time.Millisecond)

	stopped := env.StopAsync()
	e2e.Eventually(t, 5*time.Second, func() bool {
		c, err := net.DialTimeout("tcp", addr, 200*time.Millisecond)
		if err == nil {
			_ = c.Close()
			return false
		}
		return true
	}, "the API to refuse new connections")

	if _, err := conn.Write([]byte(body[half:])); err != nil {
		t.Fatalf("send the rest of the body: %v", err)
	}
	_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatalf("read the answer: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != 201 {
		t.Errorf("the request in flight got %d, want 201", resp.StatusCode)
	}

	select {
	case err := <-stopped:
		if err != nil {
			t.Errorf("stop: %v", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the programs didn't stop")
	}
	if n := env.Count(t, `SELECT count(*) FROM holds WHERE user_id = $1 AND hold_status = 'active'`, fan.UserID); n != 1 {
		t.Errorf("the fan has %d active holds, want 1", n)
	}
}

// TestStopIsQuick: the three programs run with nothing in flight (the
// worker's jobs idle between runs). Checks that a stop makes every program
// return nil within 2 seconds, the worker included, and that the API then
// refuses connections.
func TestStopIsQuick(t *testing.T) {
	env := e2e.Start(t)
	env.Anonymous().Get(t, "/healthz").Expect(t, 200)
	addr := apiAddr(t, env)

	start := time.Now()
	if err := env.Stop(); err != nil {
		t.Fatalf("stop: %v", err)
	}
	if took := time.Since(start); took > 2*time.Second {
		t.Errorf("stopping took %s, want under 2 s", took)
	}
	if c, err := net.DialTimeout("tcp", addr, time.Second); err == nil {
		_ = c.Close()
		t.Error("the API still accepts connections after the stop")
	}
}

// apiAddr returns the API's host:port.
func apiAddr(t *testing.T, env *e2e.Env) string {
	t.Helper()
	u, err := url.Parse(env.APIURL)
	if err != nil || !strings.Contains(u.Host, ":") {
		t.Fatalf("API URL %q: %v", env.APIURL, err)
	}
	return u.Host
}
