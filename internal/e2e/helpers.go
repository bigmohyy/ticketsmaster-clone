package e2e

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/webhooksig"
)

// The seed's development organizer (db/seed/dev.sql, step 6 O1): the owner
// of Live Nation, which runs the seed's events.
const (
	OrganizerEmail    = "owner@organizer.dev.test"
	OrganizerPassword = "organizer dev password"
)

// The seed's events (db/seed/dev.sql).
const (
	// EventConcert is the Metallica concert: a presale, a release on sale
	// now, a later one and a held-back one.
	EventConcert int64 = 1
	// EventDraft is a draft: not public.
	EventDraft int64 = 2
	// EventMatch is Giants vs. Jets, on sale.
	EventMatch int64 = 3
)

// waitTimeout is how long WaitForPayment waits by default: fakepay delivers
// within a poll (50 ms in tests) unless a test delays it.
const waitTimeout = 20 * time.Second

// Fan is a signed-up, logged-in fan: an API client holding their session.
type Fan struct {
	*Client
	UserID   int64
	Email    string
	Password string
}

// NewFan signs a new fan up (which logs them in) and returns them.
func (env *Env) NewFan(t testing.TB) *Fan {
	t.Helper()
	fan, err := env.signup()
	if err != nil {
		t.Fatal(err)
	}
	return fan
}

// NewFans signs n fans up, a few at a time: the API hashes at most one
// password per CPU at once and answers 429 server_busy beyond that, by
// design, rather than queueing (internal/auth/password.go).
func (env *Env) NewFans(t testing.TB, n int) []*Fan {
	t.Helper()
	fans := make([]*Fan, n)
	errs := make([]error, n)
	slots := make(chan struct{}, signupsAtOnce)
	Together(n, func(i int) {
		slots <- struct{}{}
		defer func() { <-slots }()
		fans[i], errs[i] = env.signup()
	})
	for _, err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	return fans
}

// signupsAtOnce is how many signups NewFans sends at the same time.
const signupsAtOnce = 4

// signupTries bounds the tries of one signup refused with server_busy.
const signupTries = 10

// signup creates a fan with a unique email. A signup refused with 429
// server_busy (every password-hash slot taken) is tried again after its
// Retry-After.
func (env *Env) signup() (*Fan, error) {
	n := env.fanCounter.Add(1)
	fan := &Fan{
		Client:   env.Anonymous(),
		Email:    fmt.Sprintf("fan-%d-%s@example.com", n, randomHex(3)),
		Password: "e2e fan password " + randomHex(4),
	}
	body := map[string]string{
		"email":      fan.Email,
		"password":   fan.Password,
		"first_name": "Fan",
		"last_name":  strconv.FormatInt(n, 10),
	}
	var r *Response
	for try := 1; ; try++ {
		var err error
		r, err = fan.Send("POST", "/api/v1/auth/signup", body)
		if err != nil {
			return nil, fmt.Errorf("sign up %s: %w", fan.Email, err)
		}
		if r.Status != 429 || !strings.Contains(string(r.Body), `"server_busy"`) || try == signupTries {
			break
		}
		wait := time.Second
		if secs, err := strconv.Atoi(r.Header.Get("Retry-After")); err == nil && secs > 0 {
			wait = time.Duration(secs) * time.Second
		}
		time.Sleep(wait)
	}
	if r.Status != 201 {
		return nil, fmt.Errorf("sign up %s: status %d, want 201; body: %s", fan.Email, r.Status, r.Body)
	}
	var user struct {
		User struct {
			UserID int64 `json:"user_id"`
		} `json:"user"`
	}
	if err := json.Unmarshal(r.Body, &user); err != nil {
		return nil, fmt.Errorf("sign up %s: %w", fan.Email, err)
	}
	fan.UserID = user.User.UserID
	return fan, nil
}

// Organizer returns an API client logged in as the seed's organizer
// (OrganizerEmail, the owner of Live Nation).
func (env *Env) Organizer(t testing.TB) *Client {
	t.Helper()
	c := env.Anonymous()
	c.Post(t, "/api/v1/organizer/auth/login", map[string]string{
		"email":    OrganizerEmail,
		"password": OrganizerPassword,
	}).Expect(t, 200)
	return c
}

// OnSaleTickets returns the IDs of the first n tickets of the event a fan
// can buy now without a presale code (the catalog's ticket list, presale
// tickets left out), failing if there are fewer. The concert has 4 in
// the seed, the match many more.
func (env *Env) OnSaleTickets(t testing.TB, eventID int64, n int) []int64 {
	t.Helper()
	var body struct {
		Tickets []struct {
			TicketID int64 `json:"ticket_id"`
			Presale  bool  `json:"presale"`
		} `json:"tickets"`
	}
	env.Anonymous().Get(t, fmt.Sprintf("/api/v1/events/%d/tickets?limit=100", eventID)).Expect(t, 200).JSON(t, &body)
	ids := make([]int64, 0, n)
	for _, tk := range body.Tickets {
		if !tk.Presale && len(ids) < n {
			ids = append(ids, tk.TicketID)
		}
	}
	if len(ids) < n {
		t.Fatalf("event %d has %d tickets on sale without a code among its first 100, want %d", eventID, len(ids), n)
	}
	return ids
}

// Hold is a hold as the API answers it (the fields tests use).
type Hold struct {
	HoldID    int64     `json:"hold_id"`
	EventID   int64     `json:"event_id"`
	Status    string    `json:"status"`
	ExpiresAt time.Time `json:"expires_at"`
	Total     int64     `json:"total"` // cents
	Tickets   []struct {
		TicketID int64 `json:"ticket_id"`
		Price    int64 `json:"price"` // cents
	} `json:"tickets"`
}

// Hold holds the tickets for the fan; the test fails unless it's a 201.
func (f *Fan) Hold(t testing.TB, eventID int64, ticketIDs ...int64) Hold {
	t.Helper()
	var h Hold
	f.Post(t, "/api/v1/holds", map[string]any{"event_id": eventID, "ticket_ids": ticketIDs}).Expect(t, 201).JSON(t, &h)
	return h
}

// Payment is a payment as the API answers it.
type Payment struct {
	PaymentID   int64   `json:"payment_id"`
	HoldID      int64   `json:"hold_id"`
	Status      string  `json:"status"` // pending, succeeded, failed, refunded
	Amount      int64   `json:"amount"` // cents
	Currency    string  `json:"currency"`
	CheckoutURL *string `json:"checkout_url"`
	OrderID     *int64  `json:"order_id"`
}

// SessionID is fakepay's session ID: the last part of the checkout URL.
func (p Payment) SessionID() string {
	if p.CheckoutURL == nil {
		return ""
	}
	return (*p.CheckoutURL)[strings.LastIndex(*p.CheckoutURL, "/")+1:]
}

// StartPayment starts paying for the hold; the test fails unless it's a 201.
func (f *Fan) StartPayment(t testing.TB, holdID int64) Payment {
	t.Helper()
	var p Payment
	f.Post(t, "/api/v1/payments", map[string]int64{"hold_id": holdID}).Expect(t, 201).JSON(t, &p)
	if p.SessionID() == "" {
		t.Fatalf("payment %d has no checkout URL", p.PaymentID)
	}
	return p
}

// Payment reads one of the fan's payments.
func (f *Fan) Payment(t testing.TB, paymentID int64) Payment {
	t.Helper()
	var p Payment
	f.Get(t, fmt.Sprintf("/api/v1/payments/%d", paymentID)).Expect(t, 200).JSON(t, &p)
	return p
}

// WaitForPayment polls the payment until it has the status (the webhook
// arrived), failing after waitTimeout.
func (f *Fan) WaitForPayment(t testing.TB, paymentID int64, status string) Payment {
	t.Helper()
	return f.WaitForPaymentWithin(t, paymentID, status, waitTimeout)
}

// WaitForPaymentWithin is WaitForPayment with another timeout, for a
// status a worker job sets (its wake-ups are up to 30 s apart).
func (f *Fan) WaitForPaymentWithin(t testing.TB, paymentID int64, status string, timeout time.Duration) Payment {
	t.Helper()
	var p Payment
	Eventually(t, timeout, func() bool {
		p = f.Payment(t, paymentID)
		return p.Status == status
	}, "payment %d to be %s", paymentID, status)
	return p
}

// Fakepay drives the fake provider, as the fan on its checkout page and as
// our API (its merchant).
type Fakepay struct {
	client *Client
	apiKey string
}

// Pay is how a fan finishes fakepay's checkout, with its test knobs (see
// internal/fakepay/handler.go's completeRequest).
type Pay struct {
	// Outcome is "succeeded" (the default when empty) or "declined".
	Outcome string `json:"outcome"`
	// WebhookDelaySeconds delays the webhook (0 to 3600).
	WebhookDelaySeconds int `json:"webhook_delay_seconds,omitempty"`
	// SendTwice delivers the event twice.
	SendTwice bool `json:"send_twice,omitempty"`
	// FailFirstDeliveries makes fakepay act as if its first deliveries
	// failed (0 to 5), so it retries.
	FailFirstDeliveries int `json:"fail_first_deliveries,omitempty"`
	// HoldBackSeconds keeps the event until a later event of the session
	// was delivered (out of order: complete with it, then refund).
	HoldBackSeconds int `json:"hold_back_seconds,omitempty"`
}

// Complete finishes the session's checkout; the test fails unless fakepay
// answers 200.
func (fp *Fakepay) Complete(t testing.TB, sessionID string, pay Pay) {
	t.Helper()
	if pay.Outcome == "" {
		pay.Outcome = "succeeded"
	}
	fp.client.Post(t, "/sessions/"+sessionID+"/complete", pay).Expect(t, 200)
}

// Refund refunds a paid session from the provider's side (as a merchant's
// dashboard would), with our API key; the test fails unless it's a 200.
func (fp *Fakepay) Refund(t testing.TB, sessionID string) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, fp.client.base+"/sessions/"+sessionID+"/refund", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+fp.apiKey)
	resp, err := fp.client.Do(req)
	if err != nil {
		t.Fatalf("refund %s: %v", sessionID, err)
	}
	resp.Expect(t, 200)
}

// WebhookSignature signs body as fakepay does, for a test sending its own
// webhook (header webhooksig.Header).
func (env *Env) WebhookSignature(body []byte) string {
	return env.WebhookSignatureAt(body, time.Now())
}

// WebhookSignatureAt signs body as fakepay would have at the time at (for
// a signature too old to be accepted).
func (env *Env) WebhookSignatureAt(body []byte, at time.Time) string {
	return webhooksig.Sign(env.webhookKey, at, body)
}

// ExpireHoldNow moves the hold's expiry, and the end of its pending
// payment's checkout session, a second into the past, as if its time had
// run out; the worker expires it at its next wake-up (within 30 s).
// HOLD_DURATION can't go under a minute, so this is how a test gets an
// expired hold without waiting.
func (env *Env) ExpireHoldNow(t testing.TB, holdID int64) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	tag, err := env.DB.Exec(ctx, `UPDATE holds SET expires_at = now() - interval '1 second'
		WHERE hold_id = $1 AND hold_status = 'active'`, holdID)
	if err != nil {
		t.Fatalf("expire hold %d: %v", holdID, err)
	}
	if tag.RowsAffected() != 1 {
		t.Fatalf("expire hold %d: no active hold with that ID", holdID)
	}
	if _, err := env.DB.Exec(ctx, `UPDATE payments SET session_expires_at = now() - interval '1 second'
		WHERE hold_id = $1 AND payment_status = 'pending' AND session_expires_at IS NOT NULL`, holdID); err != nil {
		t.Fatalf("end hold %d's checkout session: %v", holdID, err)
	}
}

// SeatStatus returns the status the public seat map (the section detail)
// shows for the seat of the ticket: available, presale, not_yet_on_sale or
// unavailable (sold, held, ...).
func (env *Env) SeatStatus(t testing.TB, ticketID int64) string {
	t.Helper()
	var eventID, sectionID, seatID int64
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	err := env.DB.QueryRow(ctx, `SELECT t.event_id, s.section_id, s.seat_id
		FROM tickets t JOIN seats s ON s.seat_id = t.seat_id WHERE t.ticket_id = $1`, ticketID).Scan(&eventID, &sectionID, &seatID)
	if err != nil {
		t.Fatalf("find ticket %d's seat: %v", ticketID, err)
	}
	var section struct {
		Seats []struct {
			SeatID int64  `json:"seat_id"`
			Status string `json:"status"`
		} `json:"seats"`
	}
	env.Anonymous().Get(t, fmt.Sprintf("/api/v1/events/%d/sections/%d", eventID, sectionID)).Expect(t, 200).JSON(t, &section)
	for _, s := range section.Seats {
		if s.SeatID == seatID {
			return s.Status
		}
	}
	t.Fatalf("seat %d isn't in section %d's seat map", seatID, sectionID)
	return ""
}

// Count runs a query returning one number (SELECT count(*) ...) on this
// environment's database.
func (env *Env) Count(t testing.TB, query string, args ...any) int64 {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var n int64
	if err := env.DB.QueryRow(ctx, query, args...).Scan(&n); err != nil {
		t.Fatalf("count (%s): %v", query, err)
	}
	return n
}

// Eventually checks cond every 50 ms until it is true, failing the test
// with the message (what it waited for) after timeout.
func Eventually(t testing.TB, timeout time.Duration, cond func() bool, format string, args ...any) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("waited %s for "+format, append([]any{timeout}, args...)...)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// Together runs fn(0) ... fn(n-1) in n goroutines released at the same
// moment, and returns when all have returned. fn must not call t.Fatal
// (Go allows it only on the test's own goroutine): use Client.Send, and
// keep results in a slice by i.
func Together(n int, fn func(i int)) {
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			fn(i)
		}()
	}
	close(start)
	wg.Wait()
}
