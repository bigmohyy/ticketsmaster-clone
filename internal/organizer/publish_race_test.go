package organizer

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/bigmohyy/ticketsmaster-clone/internal/checkout"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/ratelimit"
)

// holdService is checkout's hold service on conn, as the API builds it
// (no rush cache, no seat cache).
func holdService(t *testing.T, conn Conn) *checkout.Service {
	t.Helper()
	s, err := checkout.NewService(checkout.NewRepository(conn), nil, nil, ratelimit.NewMemoryCeiling(10), checkout.HoldPolicy{
		Duration: 10 * time.Minute, RushDuration: 5 * time.Minute, RushRate: 100, RushPeriod: time.Hour,
		SpinLimit:       ratelimit.Rule{Name: "hold_spin", Limit: 5, Per: time.Hour},
		PresaleFailures: 5, PresaleWindow: 15 * time.Minute, PaymentExpiryGrace: 2 * time.Minute,
	})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// waitForLockWaits is waitForLockWait for n statements waiting at once.
func waitForLockWaits(t *testing.T, conn Conn, pattern string, n int, done <-chan error) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		var waiting int
		if err := conn.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity
			WHERE wait_event_type = 'Lock' AND query LIKE $1 AND query NOT LIKE '%pg_stat_activity%'`, pattern).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting >= n {
			return
		}
		select {
		case err := <-done:
			t.Fatalf("the request finished (err = %v) instead of waiting on the lock", err)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d of %d statements waited on the lock", waiting, n)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// activeHolds counts an event's active holds.
func activeHolds(t *testing.T, conn Conn, eventID int64) int {
	t.Helper()
	var n int
	if err := conn.QueryRow(ctx, `SELECT count(*) FROM holds WHERE event_id = $1 AND hold_status = 'active'`, eventID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// publishedRaceEvent is a published event of a committed world with three
// tickets; with sold, the first is sold, so unpublishing postpones it.
func publishedRaceEvent(t *testing.T, w *releaseWorld, pool Conn, sold bool) (eventID, releaseID int64, tickets []int64) {
	t.Helper()
	w.events.WithPublishing(&spyLayoutCache{}, w.seatCache, 2*time.Minute)
	eventID, releaseID, tickets = w.onSale(t, pool, "Race "+tag(), 3)
	if _, err := w.events.Publish(ctx, w.orgID, w.userID, eventID); err != nil {
		t.Fatal(err)
	}
	if sold {
		w.fans.add(sellTicket(t, pool, tickets[0])) // deleted after the tickets
	}
	return eventID, releaseID, tickets
}

func unpublishWant(sold bool) (status, holdCode string) {
	if sold {
		return "postponed", "not_on_sale"
	}
	return "draft", "event_not_found"
}

// 6.8 P1, the unpublish first: a POST /holds and a PATCH adding a ticket,
// both past their unlocked checks (the event still published), wait on
// the event's FOR KEY SHARE, then read the status the unpublish
// committed. Never a hold on a draft or postponed event.
func TestUnpublishBeforeAHold(t *testing.T) {
	for _, sold := range []bool{false, true} {
		status, holdCode := unpublishWant(sold)
		t.Run(status, func(t *testing.T) {
			w, pool := committedReleaseWorld(t)
			ev, _, tickets := publishedRaceEvent(t, w, pool, sold)
			holds := holdService(t, pool)
			newFan, _ := user(t, pool, "fan")
			patchFan, _ := user(t, pool, "fan")
			w.fans.add(newFan)
			w.fans.add(patchFan)
			patched, err := holds.CreateHold(ctx, checkout.CreateHoldInput{UserID: patchFan, EventID: ev, TicketIDs: tickets[2:3]})
			if err != nil {
				t.Fatal(err)
			}

			created, updated := make(chan error, 1), make(chan error, 1)
			w.events.hooks = eventHooks{afterPublishLock: func() {
				go func() {
					_, err := holds.CreateHold(ctx, checkout.CreateHoldInput{UserID: newFan, EventID: ev, TicketIDs: tickets[1:2]})
					created <- err
				}()
				waitForLockWait(t, pool, "%name: LockEventForHold %", created)
				go func() {
					_, err := holds.UpdateHold(ctx, checkout.UpdateHoldInput{UserID: patchFan, HoldID: patched.ID, Add: tickets[1:2]})
					updated <- err
				}()
				waitForLockWaits(t, pool, "%name: LockEventForHold %", 2, updated) // the POST's and this one
			}}
			got, err := w.events.Unpublish(ctx, w.orgID, w.userID, ev)
			w.events.hooks = eventHooks{}
			if err != nil || got.Status != status {
				t.Fatalf("unpublish: %+v, %v", got, err)
			}
			if err := <-created; code(err) != holdCode {
				t.Errorf("POST /holds after the unpublish: err = %v, want %s", err, holdCode)
			}
			if err := <-updated; code(err) != "hold_released" {
				t.Errorf("PATCH after the unpublish: err = %v, want hold_released", err)
			}
			if n := activeHolds(t, pool, ev); n != 0 {
				t.Errorf("%d active holds on a %s event", n, status)
			}
			if s := rowString(t, pool, `SELECT ticket_status FROM tickets WHERE ticket_id = $1`, tickets[1]); s != "available" {
				t.Errorf("the contested ticket is %s", s)
			}
		})
	}
}

// 6.8 P1, the claim first: a fan's claim holds the event FOR KEY SHARE
// (the hold's foreign key); the unpublish waits for it, then releases the
// hold it committed.
func TestUnpublishAfterAHold(t *testing.T) {
	for _, sold := range []bool{false, true} {
		status, _ := unpublishWant(sold)
		t.Run(status, func(t *testing.T) {
			w, pool := committedReleaseWorld(t)
			ev, rel, tickets := publishedRaceEvent(t, w, pool, sold)
			c := startFanClaim(t, w, ev, tickets[1:2], rel)
			if c.err != nil || c.n != 1 {
				t.Fatalf("claim: %d, %v", c.n, c.err)
			}
			done := make(chan error, 1)
			go func() {
				got, err := w.events.Unpublish(ctx, w.orgID, w.userID, ev)
				if err == nil && got.Status != status {
					t.Errorf("status %s, want %s", got.Status, status)
				}
				done <- err
			}()
			waitForLockWait(t, pool, "%name: LockOrgEvent %", done)
			c.finish(true)
			if err := <-done; err != nil {
				t.Fatalf("unpublish: %v", err)
			}
			if n := activeHolds(t, pool, ev); n != 0 {
				t.Errorf("%d active holds on a %s event", n, status)
			}
			if s := rowString(t, pool, `SELECT ticket_status FROM tickets WHERE ticket_id = $1`, tickets[1]); s != "available" {
				t.Errorf("the claimed ticket is %s, want available", s)
			}
		})
	}
}

// stubProvider is a payment provider the webhook path never calls.
type stubProvider struct{}

func (stubProvider) Name() string { return "fakepay" }
func (stubProvider) CreateSession(context.Context, checkout.ProviderSessionInput) (checkout.ProviderSession, error) {
	return checkout.ProviderSession{}, errors.New("not in this test")
}
func (stubProvider) RefundSession(context.Context, string) (checkout.ProviderRefund, error) {
	return checkout.ProviderRefund{}, errors.New("not in this test")
}

// deletePaymentsOnCleanup deletes the event's payments and what hangs on
// them (orders, sale rows, provider events). Registered after the
// committed world, it runs before the world's cleanup deletes the tickets
// and holds they point to.
func deletePaymentsOnCleanup(t *testing.T, pool Conn, eventID int64) {
	t.Cleanup(func() {
		for _, q := range []string{
			`DELETE FROM ticket_orders WHERE ticket_id IN (SELECT ticket_id FROM tickets WHERE event_id = $1)`,
			`DELETE FROM orders WHERE payment_id IN (SELECT payment_id FROM payments p JOIN holds h USING (hold_id) WHERE h.event_id = $1)`,
			`DELETE FROM payment_events WHERE payment_id IN (SELECT payment_id FROM payments p JOIN holds h USING (hold_id) WHERE h.event_id = $1)`,
			`DELETE FROM payments WHERE hold_id IN (SELECT hold_id FROM holds WHERE event_id = $1)`,
		} {
			if _, err := pool.Exec(ctx, q, eventID); err != nil {
				t.Errorf("cleanup payments: %v", err)
			}
		}
	})
}

// committedHold is a fan's committed hold of tickets: the hold and its fan.
func committedHold(t *testing.T, w *releaseWorld, pool Conn, eventID, releaseID int64, tickets []int64) (holdID, fan int64) {
	t.Helper()
	c := startFanClaim(t, w, eventID, tickets, releaseID)
	if c.err != nil || c.n != len(tickets) {
		t.Fatalf("claim: %d, %v", c.n, c.err)
	}
	c.finish(true)
	if err := pool.QueryRow(ctx, `SELECT h.hold_id, h.user_id FROM holds h JOIN tickets t USING (hold_id) WHERE t.ticket_id = $1`, tickets[0]).Scan(&holdID, &fan); err != nil {
		t.Fatal(err)
	}
	return holdID, fan
}

// A payment's success (checkout's real webhook path, HandleEvent: hold →
// payment → tickets, no event lock) converting a hold while the unpublish
// waits for that hold's lock: the webhook got in line first, converts and
// commits; the unpublish then skips the converted hold (no longer active)
// and must still see the sale, so the event is postponed, never a draft
// with a sold ticket. A blocker holds the hold's lock until both wait.
func TestUnpublishRacingASale(t *testing.T) {
	w, pool := committedReleaseWorld(t)
	ev, rel, tickets := publishedRaceEvent(t, w, pool, false)
	deletePaymentsOnCleanup(t, pool, ev)
	hold, fan := committedHold(t, w, pool, ev, rel, tickets[:1])
	ref := "pay_" + tag()
	var amountCents int64
	if err := pool.QueryRow(ctx, `INSERT INTO payments (user_id, hold_id, provider_id, provider_payment_id, amount, currency, checkout_url, session_expires_at)
		SELECT $1, $2, provider_id, $3, (SELECT sum(held_price) FROM tickets WHERE hold_id = $2), 'USD', 'https://pay.example/s/' || $3, now() + interval '10 minutes'
		FROM payment_providers WHERE provider_name = 'fakepay' RETURNING (amount * 100)::bigint`, fan, hold, ref).Scan(&amountCents); err != nil {
		t.Fatal(err)
	}
	payments, err := checkout.NewPayments(checkout.NewRepository(pool), stubProvider{}, nil, checkout.PaymentPolicy{
		HoldExtension: time.Minute, HoldMaxLifetime: time.Hour, MaxAttemptsPerHold: 3, MaxRowsPerHold: 10, ExpiryGrace: 2 * time.Minute,
	})
	if err != nil {
		t.Fatal(err)
	}

	blocker, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = blocker.Rollback(ctx) }()
	if _, err := blocker.Exec(ctx, `SELECT 1 FROM holds WHERE hold_id = $1 FOR UPDATE`, hold); err != nil {
		t.Fatal(err)
	}
	sold := make(chan error, 1)
	go func() {
		paidAt := time.Now()
		res, err := payments.HandleEvent(ctx, checkout.ProviderEvent{
			ID: "evt_" + tag(), Type: "payment.succeeded", Reference: ref, AmountCents: amountCents, Currency: "USD", PaidAt: &paidAt,
		})
		if err == nil && res != checkout.EventProcessed {
			err = fmt.Errorf("webhook result %s", res)
		}
		sold <- err
	}()
	waitForLockWait(t, pool, "%name: LockHoldForWebhook %", sold)
	done := make(chan error, 1)
	go func() {
		_, err := w.events.Unpublish(ctx, w.orgID, w.userID, ev)
		done <- err
	}()
	waitForLockWait(t, pool, "%name: LockActiveEventHolds %", done)
	if err := blocker.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-sold; err != nil {
		t.Fatalf("webhook: %v", err)
	}
	if err := <-done; err != nil {
		t.Fatalf("unpublish: %v", err)
	}
	if s := eventStatus(t, pool, ev); s != "postponed" {
		t.Errorf("status %s after a sale committed during the unpublish, want postponed", s)
	}
	if s := rowString(t, pool, `SELECT t.ticket_status || '/' || p.payment_status || '/' || (SELECT count(*) FROM orders o WHERE o.payment_id = p.payment_id)::text
		FROM tickets t, payments p WHERE t.ticket_id = $1 AND p.provider_payment_id = $2`, tickets[0], ref); s != "sold/succeeded/1" {
		t.Errorf("ticket/payment/orders: %s, want sold/succeeded/1", s)
	}
}

// statusAtLog is a slog.Handler that, at checkout's line for a failed
// unstarted payment, reads the event's status on another connection: the
// line must come after the unpublish's commit.
type statusAtLog struct {
	pool    Conn
	eventID int64
	seen    chan<- string
}

func (h statusAtLog) Enabled(context.Context, slog.Level) bool { return true }
func (h statusAtLog) Handle(_ context.Context, r slog.Record) error {
	if strings.Contains(r.Message, "never opened its checkout page") {
		var s string
		if err := h.pool.QueryRow(context.Background(), `SELECT event_status FROM events WHERE event_id = $1`, h.eventID).Scan(&s); err != nil {
			s = err.Error()
		}
		h.seen <- s
	}
	return nil
}
func (h statusAtLog) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h statusAtLog) WithGroup(string) slog.Handler      { return h }

// The payments an unpublish failed are logged after its commit
// (LogStoppedPayments), like every other hold change's.
func TestUnpublishLogsStoppedPaymentsAfterTheCommit(t *testing.T) {
	w, pool := committedReleaseWorld(t)
	ev, rel, tickets := publishedRaceEvent(t, w, pool, false)
	deletePaymentsOnCleanup(t, pool, ev)
	hold, _ := committedHold(t, w, pool, ev, rel, tickets[:1])
	pendingPayment(t, pool, hold, "")

	seen := make(chan string, 4)
	old := slog.Default()
	slog.SetDefault(slog.New(statusAtLog{pool: pool, eventID: ev, seen: seen}))
	got, err := w.events.Unpublish(ctx, w.orgID, w.userID, ev)
	slog.SetDefault(old)
	if err != nil || got.Status != "draft" {
		t.Fatalf("unpublish: %+v, %v", got, err)
	}
	select {
	case s := <-seen:
		if s != "draft" {
			t.Errorf("the failed payment was logged while the event was %q, want after the commit (draft)", s)
		}
	default:
		t.Error("the failed payment was never logged")
	}
}
