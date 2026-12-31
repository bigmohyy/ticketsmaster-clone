// Command smoke checks the load-test stack (loadtest/compose.yaml,
// docs/api-design.md 7.5, step 4a) end to end, before any load:
//
//  1. both API servers answer /readyz;
//  2. both accept the session cookie of a fan the generator made
//     (loadtest/gen, step 4b: its cookies are signed by the auth package's
//     code with the stack's SESSION_TOKEN_SECRET);
//  3. a fan signs up on lt-api-1, and lt-api-2 accepts the same cookie (the
//     servers share SESSION_TOKEN_SECRET);
//  4. the fan buys one ticket of the generated big event through lt-api-1
//     and one through lt-api-2 (hold, payment, fakepay's checkout, the
//     webhook, the order);
//  5. both webhooks landed on lt-api-2 (fakepay sends them all there, H6 A),
//     read from the servers' metrics;
//  6. no container of the stack logged an ERROR since the check started.
//
// It prints one line per step and exits 1 at the first failure. Run it from
// the repository's root, with the stack up and its data generated:
//
//	go run ./loadtest/gen
//	go run ./loadtest/smoke
//
// It's a Go program rather than a PowerShell script because the API's
// session cookie is Secure, and Windows PowerShell's web client doesn't send
// a Secure cookie back over plain http.
package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/csv"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// settings are the stack's addresses on this machine (loadtest/compose.yaml).
type settings struct {
	api1, api2         string // the API servers
	metrics1, metrics2 string // their metrics servers
	fakepay            string
	origin             string // an allowed Origin (loadtest.env's CORS_ALLOWED_ORIGINS)
	manifest           string // the generator's manifest (loadtest/gen)
	eventID            int64  // the event to buy from; 0: the manifest's big event
	composeFile        string // for the logs
}

func main() {
	var s settings
	flag.StringVar(&s.api1, "api1", "http://localhost:8181", "lt-api-1's URL")
	flag.StringVar(&s.api2, "api2", "http://localhost:8182", "lt-api-2's URL")
	flag.StringVar(&s.metrics1, "metrics1", "http://localhost:9181/metrics", "lt-api-1's metrics")
	flag.StringVar(&s.metrics2, "metrics2", "http://localhost:9182/metrics", "lt-api-2's metrics")
	flag.StringVar(&s.fakepay, "fakepay", "http://localhost:8190", "lt-fakepay's URL")
	flag.StringVar(&s.origin, "origin", "http://loadtest.local", "the Origin header to send")
	flag.StringVar(&s.manifest, "manifest", "loadtest/out/manifest.json", "the generator's manifest")
	flag.Int64Var(&s.eventID, "event", 0, "the event to buy tickets from (0: the manifest's big event)")
	flag.StringVar(&s.composeFile, "compose-file", "loadtest/compose.yaml", "the stack's compose file, for its logs")
	flag.Parse()

	if err := run(context.Background(), s); err != nil {
		fmt.Println("FAIL:", err)
		os.Exit(1)
	}
	fmt.Println("smoke check passed")
}

// run does the steps in order and returns the first failure.
func run(ctx context.Context, s settings) error {
	// The logs are read from a little before the start: Docker's clock and
	// this machine's may differ slightly.
	started := time.Now().Add(-2 * time.Second)

	for _, base := range []string{s.api1, s.api2} {
		if err := waitReady(ctx, base+"/readyz", time.Minute); err != nil {
			return err
		}
	}
	step("both API servers are ready")

	gen, err := readGenerated(s.manifest)
	if err != nil {
		return err
	}
	if s.eventID == 0 {
		s.eventID = gen.eventID
	}
	for i, base := range []string{s.api1, s.api2} {
		generated := newClient(s.origin)
		generated.cookies[gen.cookieName] = gen.cookie
		if _, err := generated.expect(ctx, "GET", base+"/api/v1/me", nil, 200); err != nil {
			return fmt.Errorf("lt-api-%d refused the generated fan %s (generated for another stack? run the generator again on a fresh one): %w",
				i+1, gen.email, err)
		}
	}
	step("both API servers accept a generated fan's session")

	webhooks1, err := webhooksProcessed(ctx, s.metrics1)
	if err != nil {
		return err
	}
	webhooks2, err := webhooksProcessed(ctx, s.metrics2)
	if err != nil {
		return err
	}

	fan := newClient(s.origin)
	email := "smoke-" + randomHex(6) + "@loadtest.invalid"
	if _, err := fan.expect(ctx, "POST", s.api1+"/api/v1/auth/signup", map[string]string{
		"email": email, "password": "rehearsal passphrase " + randomHex(4),
		"first_name": "Smoke", "last_name": "Check",
	}, 201); err != nil {
		return fmt.Errorf("sign up on lt-api-1: %w", err)
	}
	if _, err := fan.expect(ctx, "GET", s.api2+"/api/v1/me", nil, 200); err != nil {
		return fmt.Errorf("lt-api-2 refused lt-api-1's session cookie (do both share SESSION_TOKEN_SECRET?): %w", err)
	}
	step("a fan signed up on lt-api-1; lt-api-2 accepts the same cookie")

	tickets, err := onSaleTickets(ctx, fan, s.api1, s.eventID, 2)
	if err != nil {
		return err
	}
	for i, base := range []string{s.api1, s.api2} {
		name := fmt.Sprintf("lt-api-%d", i+1)
		if err := buy(ctx, fan, base, s.fakepay, s.eventID, tickets[i]); err != nil {
			return fmt.Errorf("buy ticket %d through %s: %w", tickets[i], name, err)
		}
		step(fmt.Sprintf("bought ticket %d through %s", tickets[i], name))
	}

	var orders struct {
		Orders []json.RawMessage `json:"orders"`
	}
	body, err := fan.expect(ctx, "GET", s.api1+"/api/v1/orders", nil, 200)
	if err != nil {
		return fmt.Errorf("list the fan's orders: %w", err)
	}
	if err := json.Unmarshal(body, &orders); err != nil {
		return fmt.Errorf("list the fan's orders: %w", err)
	}
	if len(orders.Orders) != 2 {
		return fmt.Errorf("the fan has %d orders, want 2", len(orders.Orders))
	}
	step("the fan has both orders")

	after1, err := webhooksProcessed(ctx, s.metrics1)
	if err != nil {
		return err
	}
	after2, err := webhooksProcessed(ctx, s.metrics2)
	if err != nil {
		return err
	}
	// Other webhooks may arrive meanwhile only if something else is using
	// the stack: lt-api-1 must have got none, lt-api-2 at least these two.
	if after1 != webhooks1 || after2-webhooks2 < 2 {
		return fmt.Errorf("webhooks processed: lt-api-1 %v → %v (want no change), lt-api-2 %v → %v (want +2): fakepay should send them all to lt-api-2",
			webhooks1, after1, webhooks2, after2)
	}
	step("both webhooks landed on lt-api-2")

	logs, err := exec.CommandContext(ctx, "docker", "compose", "-f", s.composeFile, "logs", "--no-color",
		"--since", started.UTC().Format(time.RFC3339)).CombinedOutput()
	if err != nil {
		return fmt.Errorf("read the stack's logs: %w: %s", err, bytes.TrimSpace(logs))
	}
	if lines := errorLines(logs); len(lines) > 0 {
		return fmt.Errorf("%d ERROR lines in the stack's logs, the first: %s", len(lines), lines[0])
	}
	step("no ERROR in the stack's logs")
	return nil
}

// generated is what the smoke check uses of the generator's output.
type generated struct {
	eventID    int64  // the big event
	cookieName string // the session cookie's name
	email      string // the first fan's
	cookie     string // the first fan's session
}

// readGenerated reads the manifest and the first fan of its fans file,
// which sits next to it.
func readGenerated(manifestPath string) (generated, error) {
	var g generated
	b, err := os.ReadFile(manifestPath)
	if err != nil {
		return g, fmt.Errorf("read the generator's manifest (run go run ./loadtest/gen first): %w", err)
	}
	var m struct {
		FansFile      string `json:"fans_file"`
		SessionCookie string `json:"session_cookie"`
		BigEvent      struct {
			EventID int64 `json:"event_id"`
		} `json:"big_event"`
	}
	if err := json.Unmarshal(b, &m); err != nil {
		return g, fmt.Errorf("read %s: %w", manifestPath, err)
	}
	if m.FansFile == "" || m.SessionCookie == "" || m.BigEvent.EventID <= 0 {
		return g, fmt.Errorf("%s lacks fans_file, session_cookie or big_event.event_id", manifestPath)
	}
	f, err := os.Open(filepath.Join(filepath.Dir(manifestPath), m.FansFile))
	if err != nil {
		return g, fmt.Errorf("read the generator's fans: %w", err)
	}
	defer f.Close()
	r := csv.NewReader(f)
	header, err := r.Read()
	if err != nil {
		return g, fmt.Errorf("read %s: %w", f.Name(), err)
	}
	first, err := r.Read()
	if err != nil {
		return g, fmt.Errorf("read %s's first fan: %w", f.Name(), err)
	}
	if strings.Join(header, ",") != "user_id,email,cookie" || len(first) != 3 {
		return g, fmt.Errorf("%s: want the columns user_id,email,cookie, got %v", f.Name(), header)
	}
	return generated{eventID: m.BigEvent.EventID, cookieName: m.SessionCookie, email: first[1], cookie: first[2]}, nil
}

// step prints a passed step.
func step(what string) {
	fmt.Println("ok  ", what)
}

// waitReady polls url until it answers 200, for at most within.
func waitReady(ctx context.Context, url string, within time.Duration) error {
	deadline := time.Now().Add(within)
	client := &http.Client{Timeout: 3 * time.Second}
	for {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		if err != nil {
			return err
		}
		resp, err := client.Do(req)
		if err == nil {
			_, _ = io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
			if resp.StatusCode == 200 {
				return nil
			}
			err = fmt.Errorf("status %d", resp.StatusCode)
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("%s not ready after %v: %w (is the stack up? docker compose -f loadtest/compose.yaml ps)", url, within, err)
		}
		time.Sleep(time.Second)
	}
}

// onSaleTickets returns the first n tickets of the event anyone can buy now
// (no presale code needed).
func onSaleTickets(ctx context.Context, c *client, base string, eventID int64, n int) ([]int64, error) {
	body, err := c.expect(ctx, "GET", fmt.Sprintf("%s/api/v1/events/%d/tickets?limit=100", base, eventID), nil, 200)
	if err != nil {
		return nil, fmt.Errorf("list event %d's tickets: %w", eventID, err)
	}
	var list struct {
		Tickets []struct {
			TicketID int64 `json:"ticket_id"`
			Presale  bool  `json:"presale"`
		} `json:"tickets"`
	}
	if err := json.Unmarshal(body, &list); err != nil {
		return nil, fmt.Errorf("list event %d's tickets: %w", eventID, err)
	}
	var ids []int64
	for _, t := range list.Tickets {
		if !t.Presale && len(ids) < n {
			ids = append(ids, t.TicketID)
		}
	}
	if len(ids) < n {
		return nil, fmt.Errorf("event %d has %d tickets on sale among its first 100, want %d (wipe the stack, start it again and generate: down -v, up, go run ./loadtest/gen)", eventID, len(ids), n)
	}
	return ids, nil
}

// buy holds the ticket, starts the payment, completes fakepay's checkout as
// the fan would, and waits for the webhook to turn the payment into an
// order, every API call made on base.
func buy(ctx context.Context, fan *client, base, fakepay string, eventID, ticketID int64) error {
	var hold struct {
		HoldID int64 `json:"hold_id"`
	}
	body, err := fan.expect(ctx, "POST", base+"/api/v1/holds", map[string]any{"event_id": eventID, "ticket_ids": []int64{ticketID}}, 201)
	if err != nil {
		return fmt.Errorf("hold: %w", err)
	}
	if err := json.Unmarshal(body, &hold); err != nil {
		return fmt.Errorf("hold: %w", err)
	}

	var payment struct {
		PaymentID   int64   `json:"payment_id"`
		Status      string  `json:"status"`
		CheckoutURL *string `json:"checkout_url"`
		OrderID     *int64  `json:"order_id"`
	}
	body, err = fan.expect(ctx, "POST", base+"/api/v1/payments", map[string]int64{"hold_id": hold.HoldID}, 201)
	if err != nil {
		return fmt.Errorf("start the payment: %w", err)
	}
	if err := json.Unmarshal(body, &payment); err != nil {
		return fmt.Errorf("start the payment: %w", err)
	}
	if payment.CheckoutURL == nil {
		return fmt.Errorf("payment %d has no checkout URL", payment.PaymentID)
	}
	session := (*payment.CheckoutURL)[strings.LastIndex(*payment.CheckoutURL, "/")+1:]

	// fakepay's checkout page, as the fan: no Origin, no cookie.
	if _, err := newClient("").expect(ctx, "POST", fakepay+"/sessions/"+session+"/complete", map[string]string{"outcome": "succeeded"}, 200); err != nil {
		return fmt.Errorf("complete fakepay's checkout: %w", err)
	}

	deadline := time.Now().Add(30 * time.Second)
	for {
		body, err := fan.expect(ctx, "GET", fmt.Sprintf("%s/api/v1/payments/%d", base, payment.PaymentID), nil, 200)
		if err != nil {
			return fmt.Errorf("read the payment: %w", err)
		}
		if err := json.Unmarshal(body, &payment); err != nil {
			return fmt.Errorf("read the payment: %w", err)
		}
		if payment.Status == "succeeded" && payment.OrderID != nil {
			return nil
		}
		if payment.Status != "pending" || time.Now().After(deadline) {
			return fmt.Errorf("payment %d is %s with order %v after the checkout, want succeeded with an order (the webhook goes fakepay → lt-api-2)",
				payment.PaymentID, payment.Status, payment.OrderID)
		}
		time.Sleep(250 * time.Millisecond)
	}
}

// webhooksProcessed reads a metrics page and returns how many webhook
// events the server processed (payment_webhook_events_total with
// result="processed", every type).
func webhooksProcessed(ctx context.Context, url string) (float64, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return 0, err
	}
	resp, err := (&http.Client{Timeout: 5 * time.Second}).Do(req)
	if err != nil {
		return 0, fmt.Errorf("read %s: %w", url, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return 0, fmt.Errorf("read %s: status %d", url, resp.StatusCode)
	}
	return sumMetric(resp.Body, "payment_webhook_events_total", `result="processed"`)
}

// sumMetric adds up the samples of the metric whose labels contain label,
// in Prometheus's text format.
func sumMetric(r io.Reader, name, label string) (float64, error) {
	var sum float64
	found := false
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64<<10), 1<<20)
	for sc.Scan() {
		line := sc.Text()
		if !strings.HasPrefix(line, name+"{") || !strings.Contains(line, label) {
			continue
		}
		v, err := strconv.ParseFloat(line[strings.LastIndexByte(line, ' ')+1:], 64)
		if err != nil {
			return 0, fmt.Errorf("metric line %q: %w", line, err)
		}
		sum += v
		found = true
	}
	if err := sc.Err(); err != nil {
		return 0, err
	}
	if !found {
		return 0, fmt.Errorf("no %s{%s} in the metrics", name, label)
	}
	return sum, nil
}

// errorLines returns the log lines at ERROR: the programs log JSON
// (ENV=test), `"level":"ERROR"`.
func errorLines(logs []byte) []string {
	var lines []string
	for line := range strings.Lines(string(logs)) {
		if strings.Contains(line, `"level":"ERROR"`) {
			lines = append(lines, strings.TrimSpace(line))
		}
	}
	return lines
}

// client is a small JSON client that keeps the cookies the server sets, by
// name, and sends them back to any host and port: the session cookie is
// Secure and the stack is plain http, and the two API servers are one site
// on two ports. It sends Origin (when set) on every request.
type client struct {
	http    *http.Client
	origin  string
	cookies map[string]string
}

func newClient(origin string) *client {
	return &client{http: &http.Client{Timeout: 15 * time.Second}, origin: origin, cookies: map[string]string{}}
}

// expect sends body as JSON (nil: no body) and returns the answer's body,
// or an error unless the status is want.
func (c *client) expect(ctx context.Context, method, url string, body any, want int) ([]byte, error) {
	var reader io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		reader = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, url, reader)
	if err != nil {
		return nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.origin != "" {
		req.Header.Set("Origin", c.origin)
	}
	for name, value := range c.cookies {
		req.AddCookie(&http.Cookie{Name: name, Value: value})
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	answer, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, err
	}
	for _, ck := range resp.Cookies() {
		if ck.Value == "" || ck.MaxAge < 0 {
			delete(c.cookies, ck.Name)
			continue
		}
		c.cookies[ck.Name] = ck.Value
	}
	if resp.StatusCode != want {
		return nil, fmt.Errorf("%s %s: status %d, want %d: %s", method, url, resp.StatusCode, want, bytes.TrimSpace(answer))
	}
	return answer, nil
}

// randomHex returns n random bytes in hex, for unique emails.
func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b) // never fails (crypto/rand, Go 1.24+)
	return hex.EncodeToString(b)
}
