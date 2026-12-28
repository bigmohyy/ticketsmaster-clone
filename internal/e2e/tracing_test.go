package e2e_test

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"go.opentelemetry.io/otel/attribute"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
	coltracepb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	"google.golang.org/protobuf/proto"

	"github.com/bigmohyy/ticketsmaster-clone/internal/e2e"
)

// Traces (Phase 2 step 3, build step 3c): each program records its spans in
// memory in these tests (env.Spans), one provider per program as in
// production.

// TestPurchaseIsTraced: a fan holds a ticket, starts paying and pays on
// fakepay's page; fakepay's webhook completes the purchase. Checks that:
// the hold's request is a span named by its route, with its status and
// request ID, and the claim query (named by sqlc) is its child; the
// payment's request has a client span calling fakepay, and fakepay's span
// for that call continues the same trace; the webhook's request starts a
// new trace of the API's own, linked to fakepay's delivery, with the order
// written inside it; the request's log lines carry its trace ID; the
// worker's job runs are traces with their queries inside; and no span
// carries SQL text or a raw path, nor is a health check traced.
func TestPurchaseIsTraced(t *testing.T) {
	env := e2e.Start(t)
	p := startPaying(t, env)
	env.Fakepay.Complete(t, p.payment.SessionID(), e2e.Pay{})
	paid := p.fan.WaitForPayment(t, p.payment.PaymentID, "succeeded")
	// One request carries a caller's trace with a tracestate: the API's
	// span links it, but nothing of the tracestate may be kept.
	const stateMarker = "callerstate7q"
	read, err := http.NewRequest(http.MethodGet, env.APIURL+fmt.Sprintf("/api/v1/payments/%d", p.payment.PaymentID), nil)
	if err != nil {
		t.Fatal(err)
	}
	read.Header.Set("traceparent", "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01")
	read.Header.Set("tracestate", "vendor="+stateMarker+",other=x")
	if r, err := p.fan.Do(read); err != nil || r.Status != http.StatusOK {
		t.Fatalf("read the payment with a tracestate: %v %v", r, err)
	}
	resp, err := http.Get(env.APIURL + "/healthz")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()

	// The webhook's span ends after the payment shows succeeded (the
	// answer is written last), and fakepay's delivery span when the answer
	// reaches it: wait for both before reading the spans.
	var webhook sdktrace.ReadOnlySpan
	e2e.Eventually(t, 10*time.Second, func() bool {
		webhook = findSpan(env.Spans("api"), "POST /api/v1/webhooks/fakepay", nil)
		if webhook == nil || len(webhook.Links()) == 0 {
			return false
		}
		linked := webhook.Links()[0].SpanContext.SpanID()
		return findSpan(env.Spans("fakepay"), "POST webhook", func(s sdktrace.ReadOnlySpan) bool {
			return s.SpanContext().SpanID() == linked
		}) != nil
	}, "the webhook's span and fakepay's delivery span")
	api := env.Spans("api")
	fakepay := env.Spans("fakepay")
	if read := findSpan(api, "GET /api/v1/payments/{payment_id}", func(s sdktrace.ReadOnlySpan) bool { return len(s.Links()) == 1 }); read == nil {
		t.Errorf("no span linking the caller's trace for GET /api/v1/payments/{payment_id} among %v", spanNames(api))
	}

	// The hold: a server span named by its route, the claim inside it.
	hold := findSpan(api, "POST /api/v1/holds", nil)
	if hold == nil {
		t.Fatalf("no span for POST /api/v1/holds among %v", spanNames(api))
	}
	if hold.SpanKind() != trace.SpanKindServer || attr(hold, "http.route") != "/api/v1/holds" ||
		attr(hold, "http.response.status_code") != "201" || attr(hold, "request_id") == "" {
		t.Errorf("hold span: kind %v, attributes %v", hold.SpanKind(), hold.Attributes())
	}
	if hold.Parent().IsValid() {
		t.Errorf("the hold's span has a parent %v: every API request starts its own trace", hold.Parent())
	}
	if claim := findSpan(api, "ClaimTickets", childOf(hold)); claim == nil {
		t.Errorf("no ClaimTickets span under the hold's span; its children: %v", spanNames(children(api, hold)))
	} else if attr(claim, "db.system.name") != "postgresql" || attr(claim, "db.rows") != "1" {
		t.Errorf("claim span attributes %v", claim.Attributes())
	}

	// The payment: the API calls fakepay, which continues the trace.
	payment := findSpan(api, "POST /api/v1/payments", nil)
	if payment == nil {
		t.Fatalf("no span for POST /api/v1/payments among %v", spanNames(api))
	}
	if findSpan(api, "CreatePayment", childOf(payment)) == nil {
		t.Errorf("no CreatePayment span under the payment's span")
	}
	call := findSpan(api, "POST fakepay", childOf(payment))
	if call == nil {
		t.Fatalf("no client span calling fakepay under the payment's span; its children: %v", spanNames(children(api, payment)))
	}
	if call.SpanKind() != trace.SpanKindClient || attr(call, "http.response.status_code") != "201" {
		t.Errorf("client span: kind %v, attributes %v", call.SpanKind(), call.Attributes())
	}
	session := findSpan(fakepay, "POST /sessions", childOf(call))
	if session == nil {
		t.Fatalf("fakepay's POST /sessions doesn't continue the API's trace; fakepay's spans: %v", spanNames(fakepay))
	}
	if len(children(fakepay, session)) == 0 {
		t.Errorf("fakepay's session span has no query inside it")
	}
	if attr(session, "request_id") == "" {
		t.Errorf("fakepay's span has no request_id")
	}

	// The webhook: a new trace of the API's own, linked to the delivery.
	if webhook.Parent().IsValid() {
		t.Errorf("the webhook's span continues fakepay's trace %v: it must start its own", webhook.Parent())
	}
	if len(webhook.Links()) != 1 {
		t.Fatalf("the webhook's span has %d links, want 1 (fakepay's delivery)", len(webhook.Links()))
	}
	link := webhook.Links()[0].SpanContext
	delivery := findSpan(fakepay, "POST webhook", func(s sdktrace.ReadOnlySpan) bool {
		return s.SpanContext().SpanID() == link.SpanID()
	})
	if delivery == nil {
		t.Fatalf("the webhook's link %v matches no fakepay delivery span; fakepay's spans: %v", link, spanNames(fakepay))
	}
	if delivery.SpanContext().TraceID() == webhook.SpanContext().TraceID() {
		t.Errorf("the webhook's span shares fakepay's trace ID")
	}
	if delivery.SpanKind() != trace.SpanKindClient || delivery.Parent().IsValid() {
		t.Errorf("delivery span: kind %v, parent %v; want a client span starting its own trace", delivery.SpanKind(), delivery.Parent())
	}
	if findSpan(api, "CreateOrder", childOf(webhook)) == nil {
		t.Errorf("no CreateOrder span under the webhook's span; its children: %v", spanNames(children(api, webhook)))
	}

	// The hold's log lines carry its trace ID.
	traceID := hold.SpanContext().TraceID().String()
	if !slices.ContainsFunc(env.Logs(), func(line string) bool {
		return strings.Contains(line, "trace_id="+traceID) && strings.Contains(line, "/api/v1/holds")
	}) {
		t.Errorf("no log line of the hold's request carries trace_id=%s", traceID)
	}

	// The worker: each job run is a trace, its queries inside.
	e2e.Eventually(t, 10*time.Second, func() bool {
		worker := env.Spans("worker")
		run := findSpan(worker, "job hold-expiry", nil)
		return run != nil && !run.Parent().IsValid() && len(children(worker, run)) > 0
	}, "a hold-expiry run's trace with its queries")

	// Nothing a span carries (its name, attributes, status, events, links)
	// is private: no SQL, no query string, no raw path or ID, no email; no
	// health check is traced. Text that only this purchase has is searched
	// for anywhere; its numeric IDs as a whole value, text or number (a
	// status code or a row count can share their digits, and only those
	// count attributes may equal an ID by chance).
	sessionID := p.payment.SessionID()
	private := []string{"?", p.fan.Email, sessionID, "healthz", stateMarker,
		fmt.Sprintf("/holds/%d", p.hold.HoldID), fmt.Sprintf("/payments/%d", p.payment.PaymentID),
		fmt.Sprintf("/orders/%d", *paid.OrderID), fmt.Sprintf("/tickets/%d", p.ticket)}
	ids := []string{strconv.FormatInt(p.hold.HoldID, 10), strconv.FormatInt(p.payment.PaymentID, 10),
		strconv.FormatInt(*paid.OrderID, 10), strconv.FormatInt(p.ticket, 10), strconv.FormatInt(p.fan.UserID, 10)}
	// Names (of spans, of a batch's events) may be a query's first keyword
	// ("SELECT" for a hand-written one); values never hold SQL.
	sql := []string{"SELECT", "select ", "UPDATE ", "INSERT ", "DELETE "}
	// counts are the numeric attributes that are never IDs.
	counts := []attribute.Key{"http.response.status_code", "db.rows", "db.operation.batch.size"}
	check := func(program, span, where, text string, isWhole bool) {
		bads := private
		if where != "name" && where != "event" {
			bads = append(slices.Clone(private), sql...)
		}
		for _, bad := range bads {
			if strings.Contains(text, bad) {
				t.Errorf("%s: span %q: %s %q contains %q", program, span, where, text, bad)
			}
		}
		if isWhole && slices.Contains(ids, text) {
			t.Errorf("%s: span %q: %s is an ID (%q)", program, span, where, text)
		}
	}
	checkAttrs := func(program, span, where string, kvs []attribute.KeyValue) {
		for _, kv := range kvs {
			if kv.Key == "db.query.text" || kv.Key == "db.statement" || kv.Key == "url.full" || kv.Key == "url.path" || kv.Key == "url.query" {
				t.Errorf("%s: span %q carries %s", program, span, kv.Key)
			}
			whole := kv.Value.Type() == attribute.STRING ||
				((kv.Value.Type() == attribute.INT64 || kv.Value.Type() == attribute.FLOAT64) && !slices.Contains(counts, kv.Key))
			check(program, span, where+" "+string(kv.Key), kv.Value.String(), whole)
		}
	}
	for program, spans := range map[string][]sdktrace.ReadOnlySpan{"api": api, "fakepay": fakepay, "worker": env.Spans("worker")} {
		for _, s := range spans {
			// No digit in a name but the version prefix's: an ID would be one.
			if strings.ContainsAny(strings.ReplaceAll(s.Name(), "/api/v1/", "/"), "0123456789") {
				t.Errorf("%s: span named %q", program, s.Name())
			}
			check(program, s.Name(), "name", s.Name(), true)
			checkAttrs(program, s.Name(), "attribute", s.Attributes())
			check(program, s.Name(), "status", s.Status().Description, true)
			for _, e := range s.Events() {
				check(program, s.Name(), "event", e.Name, true)
				checkAttrs(program, s.Name(), "event attribute", e.Attributes)
			}
			for _, l := range s.Links() {
				checkAttrs(program, s.Name(), "link attribute", l.Attributes)
				check(program, s.Name(), "link tracestate", l.SpanContext.TraceState().String(), true)
			}
		}
	}
}

// TestCallersTraceOnlyLinked: a client sends the API a traceparent of its
// own, marked sampled. Checks that the API's span starts a new trace with
// its own ID, the client's context only a link, so no client can choose
// the API's trace IDs or join its traces.
func TestCallersTraceOnlyLinked(t *testing.T) {
	env := e2e.Start(t)
	const clientTrace = "4bf92f3577b34da6a3ce929d0e0e4736"
	req, err := http.NewRequest(http.MethodGet, env.APIURL+"/api/v1/events/1", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("traceparent", "00-"+clientTrace+"-00f067aa0ba902b7-01")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()

	var page sdktrace.ReadOnlySpan
	e2e.Eventually(t, 5*time.Second, func() bool {
		page = findSpan(env.Spans("api"), "GET /api/v1/events/{event_id}", nil)
		return page != nil
	}, "the event page's span")
	if got := page.SpanContext().TraceID().String(); got == clientTrace {
		t.Errorf("the API's span took the client's trace ID")
	}
	if page.Parent().IsValid() {
		t.Errorf("the API's span has the client's span as parent: %v", page.Parent())
	}
	if len(page.Links()) != 1 || page.Links()[0].SpanContext.TraceID().String() != clientTrace {
		t.Errorf("links %v, want one to the client's trace", page.Links())
	}
}

// TestTracesSentAtStop: the programs run with their own providers, sending
// to a fake OTLP collector. A visitor calls fakepay; a fan's POST /holds is
// held in flight (half its body sent) while the programs are told to stop,
// then finished. Checks that after the stop the collector received the
// hold's span, which ended during the shutdown, so each program sends its
// last spans only after its work has stopped; and spans from all three
// programs, each named by its service.
func TestTracesSentAtStop(t *testing.T) {
	collector := newCollector(t)
	env := e2e.Start(t, e2e.Settings{"OTEL_EXPORTER_OTLP_ENDPOINT": collector.url})
	fan := env.NewFan(t)
	seat := env.OnSaleTickets(t, e2e.EventConcert, 1)[0]
	resp, err := http.Get(env.FakepayURL + "/sessions/cs_nosuchsession")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()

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
	if _, err := conn.Write([]byte(body[half:])); err != nil {
		t.Fatal(err)
	}
	_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	answer, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatal(err)
	}
	_ = answer.Body.Close()
	if answer.StatusCode != 201 {
		t.Fatalf("the request in flight got %d, want 201", answer.StatusCode)
	}
	select {
	case err := <-stopped:
		if err != nil {
			t.Fatalf("stop: %v", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the programs didn't stop")
	}

	got := collector.received()
	for _, want := range []string{"ticketsmaster-api POST /api/v1/holds", "fakepay GET /sessions/{id}"} {
		if !slices.Contains(got, want) {
			t.Errorf("the collector has no %q; it has %q", want, got)
		}
	}
	if !slices.ContainsFunc(got, func(s string) bool { return strings.HasPrefix(s, "ticketsmaster-worker job ") }) {
		t.Errorf("the collector has no worker job run; it has %q", got)
	}
}

// collector is a fake OTLP/HTTP trace collector.
type collector struct {
	url   string
	mu    sync.Mutex
	spans []string // "service span name"
}

// newCollector starts one, stopped when the test ends.
func newCollector(t *testing.T) *collector {
	c := &collector{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1/traces" {
			http.Error(w, "not a trace export", http.StatusNotFound)
			return
		}
		raw, err := io.ReadAll(r.Body)
		var req coltracepb.ExportTraceServiceRequest
		if err == nil {
			err = proto.Unmarshal(raw, &req)
		}
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		c.mu.Lock()
		for _, rs := range req.GetResourceSpans() {
			service := ""
			for _, a := range rs.GetResource().GetAttributes() {
				if a.GetKey() == "service.name" {
					service = a.GetValue().GetStringValue()
				}
			}
			for _, ss := range rs.GetScopeSpans() {
				for _, span := range ss.GetSpans() {
					c.spans = append(c.spans, service+" "+span.GetName())
				}
			}
		}
		c.mu.Unlock()
		w.Header().Set("Content-Type", "application/x-protobuf")
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)
	c.url = srv.URL
	return c
}

// received returns what it has received so far.
func (c *collector) received() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.spans)
}

// findSpan returns the first span named name that also matches (nil: any).
func findSpan(spans []sdktrace.ReadOnlySpan, name string, match func(sdktrace.ReadOnlySpan) bool) sdktrace.ReadOnlySpan {
	for _, s := range spans {
		if s.Name() == name && (match == nil || match(s)) {
			return s
		}
	}
	return nil
}

// childOf matches the spans whose parent is parent.
func childOf(parent sdktrace.ReadOnlySpan) func(sdktrace.ReadOnlySpan) bool {
	return func(s sdktrace.ReadOnlySpan) bool {
		return s.Parent().SpanID() == parent.SpanContext().SpanID() &&
			s.Parent().TraceID() == parent.SpanContext().TraceID()
	}
}

// children returns parent's direct children among spans.
func children(spans []sdktrace.ReadOnlySpan, parent sdktrace.ReadOnlySpan) []sdktrace.ReadOnlySpan {
	var out []sdktrace.ReadOnlySpan
	for _, s := range spans {
		if childOf(parent)(s) {
			out = append(out, s)
		}
	}
	return out
}

// spanNames lists the spans' names, for failure messages.
func spanNames(spans []sdktrace.ReadOnlySpan) []string {
	names := make([]string, len(spans))
	for i, s := range spans {
		names[i] = s.Name()
	}
	return names
}

// attr is a span attribute's value as text, "" when absent.
func attr(s sdktrace.ReadOnlySpan, key attribute.Key) string {
	for _, kv := range s.Attributes() {
		if kv.Key == key {
			return kv.Value.String()
		}
	}
	return ""
}
