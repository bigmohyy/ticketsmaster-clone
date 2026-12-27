package e2e_test

import (
	"bufio"
	"fmt"
	"net"
	"net/http"
	"testing"
	"time"

	"github.com/bigmohyy/ticketsmaster-clone/internal/e2e"
)

// Observability (Phase 2 step 3): each program serves its metrics on a
// port of its own.

// TestMetricsServed: the three programs run; a visitor reads the concert's
// event page twice and a made-up event once, and calls a path no route
// matches; fakepay's health check is called once. Checks that each
// program's /metrics answers with the Go runtime metrics; that the API
// counted the requests under their route pattern (never the raw path or
// the ID) with their status; that fakepay counted its own; and that
// /metrics isn't on the public API port.
func TestMetricsServed(t *testing.T) {
	env := e2e.Start(t)
	for _, program := range []string{"api", "worker", "fakepay"} {
		if n := env.Metric(t, program, "go_goroutines"); n <= 0 {
			t.Errorf("%s: go_goroutines = %v, want > 0", program, n)
		}
	}

	visitor := env.Anonymous()
	page := fmt.Sprintf("/api/v1/events/%d", e2e.EventConcert)
	visitor.Get(t, page).Expect(t, 200)
	visitor.Get(t, page).Expect(t, 200)
	visitor.Get(t, "/api/v1/events/999999999").Expect(t, 404)
	visitor.Get(t, "/no/such/path/42").Expect(t, 404)

	const route = "/api/v1/events/{event_id}"
	for status, want := range map[string]float64{"200": 2, "404": 1} {
		if got := env.Metric(t, "api", "http_requests_total", "method", "GET", "route", route, "status", status); got != want {
			t.Errorf("http_requests_total{GET %s %s} = %v, want %v", route, status, got, want)
		}
	}
	if got := env.Metric(t, "api", "http_request_duration_seconds", "method", "GET", "route", route, "status_class", "2xx"); got != 2 {
		t.Errorf("duration samples for the two 200s = %v, want 2", got)
	}
	if got := env.Metric(t, "api", "http_requests_total", "route", "unmatched", "status", "404"); got != 1 {
		t.Errorf("unmatched 404s = %v, want 1", got)
	}
	// No series under a raw path or an ID.
	for _, f := range env.Metrics(t, "api")["http_requests_total"].GetMetric() {
		for _, l := range f.GetLabel() {
			if l.GetName() == "route" && (l.GetValue() == page || l.GetValue() == "/no/such/path/42") {
				t.Errorf("a series labelled with the raw path %q", l.GetValue())
			}
		}
	}

	resp, err := http.Get(env.FakepayURL + "/healthz")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if got := env.Metric(t, "fakepay", "http_requests_total", "method", "GET", "route", "/healthz", "status", "200"); got != 1 {
		t.Errorf("fakepay's /healthz count = %v, want 1", got)
	}

	visitor.Get(t, "/metrics").Expect(t, 404)
}

// TestMetricsDuringShutdown: a fan's POST /holds is held in flight (headers
// and half the body sent on a raw connection); the programs are told to
// stop; once the API refuses new connections, its /metrics is scraped.
// Checks that the scrape still answers, counting the request in flight,
// then that the request finishes (201) and every program stops cleanly:
// the metrics server stops after the API's own.
func TestMetricsDuringShutdown(t *testing.T) {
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
	head := "POST /api/v1/holds HTTP/1.1\r\nHost: " + addr + "\r\nOrigin: " + e2e.Origin + "\r\n" +
		"Cookie: " + fan.CookieHeader() + "\r\nContent-Type: application/json\r\n" +
		fmt.Sprintf("Content-Length: %d\r\n", len(body)) + "Connection: close\r\n\r\n"
	if _, err := conn.Write([]byte(head + body[:half])); err != nil {
		t.Fatal(err)
	}
	e2e.Eventually(t, 5*time.Second, func() bool {
		return env.Metric(t, "api", "http_requests_in_flight") == 1
	}, "the half-sent request to be in flight")

	stopped := env.StopAsync()
	e2e.Eventually(t, 5*time.Second, func() bool {
		c, err := net.DialTimeout("tcp", addr, 200*time.Millisecond)
		if err == nil {
			_ = c.Close()
			return false
		}
		return true
	}, "the API to refuse new connections")
	if n := env.Metric(t, "api", "http_requests_in_flight"); n != 1 {
		t.Errorf("in flight during the shutdown: %v, want 1", n)
	}

	if _, err := conn.Write([]byte(body[half:])); err != nil {
		t.Fatal(err)
	}
	_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatal(err)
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
}
