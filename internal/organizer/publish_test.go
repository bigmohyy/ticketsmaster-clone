package organizer

import (
	"slices"
	"testing"
	"time"

	"github.com/bigmohyy/ticketsmaster-clone/internal/auth"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/apperr"
)

// publishWorld is a releaseWorld whose events service publishes, with
// spies on the layout cache too.
type publishWorld struct {
	*releaseWorld
	layoutCache *spyLayoutCache
}

func newPublishWorld(t *testing.T, conn Conn) *publishWorld {
	t.Helper()
	w := &publishWorld{releaseWorld: newReleaseWorld(t, conn), layoutCache: &spyLayoutCache{}}
	w.events.WithPublishing(w.layoutCache, w.seatCache, 2*time.Minute)
	return w
}

// onSale makes a draft on layout A with a release whose window is open now
// and tickets on the first n seats; it returns the event, the release and
// the tickets.
func (w *releaseWorld) onSale(t *testing.T, conn Conn, name string, n int) (eventID, releaseID int64, tickets []int64) {
	t.Helper()
	eventID = w.draft(t, name)
	releaseID = w.release(t, eventID, "Floor")
	seats, _ := layoutSeats(t, conn, w.layoutA)
	if _, err := w.releases.Assign(ctx, w.orgID, releaseID, Assignment{SeatIDs: seats[:n]}); err != nil {
		t.Fatal(err)
	}
	if _, err := w.releases.AddWindow(ctx, w.orgID, w.userID, releaseID, window(nil), auth.RoleManager); err != nil {
		t.Fatal(err)
	}
	for _, s := range seats[:n] {
		tickets = append(tickets, ticketOf(t, conn, eventID, s))
	}
	return eventID, releaseID, tickets
}

func eventStatus(t *testing.T, conn Conn, eventID int64) string {
	t.Helper()
	var s string
	if err := conn.QueryRow(ctx, `SELECT event_status FROM events WHERE event_id = $1`, eventID).Scan(&s); err != nil {
		t.Fatal(err)
	}
	return s
}

func TestPublish(t *testing.T) {
	tx := testTx(t)
	w := newPublishWorld(t, tx)

	// D14 sharpened (P2): a release with a window that hasn't ended AND a
	// ticket. Each of these lacks one.
	empty := w.draft(t, "Nothing")
	if _, err := w.events.Publish(ctx, w.orgID, w.userID, empty); code(err) != "nothing_on_sale" {
		t.Errorf("no releases: err = %v", err)
	}
	noWindow := w.draft(t, "No window")
	seats, _ := layoutSeats(t, tx, w.layoutA)
	if _, err := w.releases.Assign(ctx, w.orgID, w.release(t, noWindow, "Floor"), Assignment{SeatIDs: seats[:1]}); err != nil {
		t.Fatal(err)
	}
	if _, err := w.releases.AddWindow(ctx, w.orgID, w.userID, w.release(t, noWindow, "Empty"), window(nil), auth.RoleManager); err != nil {
		t.Fatal(err)
	}
	if _, err := w.events.Publish(ctx, w.orgID, w.userID, noWindow); code(err) != "nothing_on_sale" {
		t.Errorf("the window and the ticket in different releases: err = %v", err)
	}
	ended, rel, _ := w.onSale(t, tx, "Ended", 1)
	if _, err := tx.Exec(ctx, `UPDATE release_windows SET starts_at = now() - interval '2 days', ends_at = now() - interval '1 day' WHERE release_id = $1`, rel); err != nil {
		t.Fatal(err)
	}
	if _, err := w.events.Publish(ctx, w.orgID, w.userID, ended); code(err) != "nothing_on_sale" {
		t.Errorf("only an ended window: err = %v", err)
	}
	if got := eventStatus(t, tx, ended); got != "draft" {
		t.Errorf("refused publish left status %q", got)
	}
	if len(w.eventCache.events) != 0 || len(w.layoutCache.calls) != 0 {
		t.Errorf("refusals cleared caches: %v, %v", w.eventCache.events, w.layoutCache.calls)
	}

	// Publishable: published, the event-sales entry and the layout (with
	// its sections) cleared.
	ev, _, _ := w.onSale(t, tx, "Ready", 2)
	got, err := w.events.Publish(ctx, w.orgID, w.userID, ev)
	if err != nil || got.Status != "published" {
		t.Fatalf("publish: %+v, %v", got, err)
	}
	_, sectionOf := layoutSeats(t, tx, w.layoutA)
	var sections []int64
	for _, s := range sectionOf {
		if !slices.Contains(sections, s) {
			sections = append(sections, s)
		}
	}
	slices.Sort(sections)
	if !slices.Equal(w.eventCache.events, []int64{ev}) || len(w.layoutCache.calls) != 1 ||
		w.layoutCache.calls[0].layoutID != w.layoutA || !slices.Equal(w.layoutCache.calls[0].sectionIDs, sections) {
		t.Errorf("publish cleared events %v, layouts %+v; want [%d], layout %d with %v", w.eventCache.events, w.layoutCache.calls, ev, w.layoutA, sections)
	}
	// Again: 200, no change, nothing cleared.
	w.eventCache.events, w.layoutCache.calls = nil, nil
	if again, err := w.events.Publish(ctx, w.orgID, w.userID, ev); err != nil || again.Status != "published" ||
		len(w.eventCache.events) != 0 || len(w.layoutCache.calls) != 0 {
		t.Errorf("publish twice: %+v, %v; cleared %v, %v", again, err, w.eventCache.events, w.layoutCache.calls)
	}

	// Started: refused (move it first). Postponed: published again.
	started, _, _ := w.onSale(t, tx, "Started", 1)
	if _, err := tx.Exec(ctx, `UPDATE events SET starts_at = now() - interval '1 hour' WHERE event_id = $1`, started); err != nil {
		t.Fatal(err)
	}
	if _, err := w.events.Publish(ctx, w.orgID, w.userID, started); code(err) != "event_already_started" {
		t.Errorf("started: err = %v", err)
	}
	postponed, _, _ := w.onSale(t, tx, "Postponed", 1)
	setStatus(t, tx, postponed, "postponed")
	if got, err := w.events.Publish(ctx, w.orgID, w.userID, postponed); err != nil || got.Status != "published" {
		t.Errorf("postponed: %+v, %v", got, err)
	}
	// Cancelled, another organization's.
	setStatus(t, tx, postponed, "cancelled")
	if _, err := w.events.Publish(ctx, w.orgID, w.userID, postponed); code(err) != "event_cancelled" {
		t.Errorf("cancelled: err = %v", err)
	}
	if _, err := w.events.Publish(ctx, org(t, tx), w.userID, ev); code(err) != "event_not_found" {
		t.Errorf("another organization's: err = %v", err)
	}
}

// holdOwner returns a hold's fan.
func holdOwner(t *testing.T, conn Conn, holdID int64) int64 {
	t.Helper()
	var id int64
	if err := conn.QueryRow(ctx, `SELECT user_id FROM holds WHERE hold_id = $1`, holdID).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

// pendingPayment adds a pending payment to a hold. sessionEnds "" gives it
// no checkout page (unstarted); otherwise a page whose session ends at
// Postgres's now() + sessionEnds (an interval: "10 minutes", "-3 minutes").
func pendingPayment(t *testing.T, conn Conn, holdID int64, sessionEnds string) int64 {
	t.Helper()
	url, ends := any(nil), any(nil)
	if sessionEnds != "" {
		url, ends = "https://pay.example/s/"+tag(), sessionEnds
	}
	return insertID(t, conn, `INSERT INTO payments (user_id, hold_id, provider_id, provider_payment_id, amount, currency, checkout_url, session_expires_at)
		VALUES ($1, $2, (SELECT provider_id FROM payment_providers WHERE provider_name = 'fakepay'), $3, 10, 'USD', $4, now() + $5::interval) RETURNING payment_id`,
		holdOwner(t, conn, holdID), holdID, "pay_"+tag(), url, ends)
}

func rowString(t *testing.T, conn Conn, query string, args ...any) string {
	t.Helper()
	var s string
	if err := conn.QueryRow(ctx, query, args...).Scan(&s); err != nil {
		t.Fatal(err)
	}
	return s
}

// P3/P4: nothing ever sold → a draft again; the holds released (one past
// its expiry, expired), an unstarted payment failed, the tickets freed,
// the caches cleared (the layout too: it may be hidden again).
func TestUnpublishToDraft(t *testing.T) {
	tx := testTx(t)
	w := newPublishWorld(t, tx)
	ev, _, tickets := w.onSale(t, tx, "Back to draft", 3)
	if _, err := w.events.Publish(ctx, w.orgID, w.userID, ev); err != nil {
		t.Fatal(err)
	}
	h1, h2 := activeHold(t, tx, ev), activeHold(t, tx, ev)
	holdTicket(t, tx, h1, tickets[0])
	holdTicket(t, tx, h1, tickets[1])
	holdTicket(t, tx, h2, tickets[2])
	if _, err := tx.Exec(ctx, `UPDATE holds SET expires_at = now() - interval '1 minute' WHERE hold_id = $1`, h2); err != nil {
		t.Fatal(err)
	}
	unstarted := pendingPayment(t, tx, h1, "")
	w.eventCache.events, w.layoutCache.calls, w.seatCache.sections = nil, nil, nil
	if _, err := w.events.Unpublish(ctx, org(t, tx), w.userID, ev); code(err) != "event_not_found" {
		t.Errorf("another organization's event: err = %v, want event_not_found", err)
	}

	got, err := w.events.Unpublish(ctx, w.orgID, w.userID, ev)
	if err != nil || got.Status != "draft" {
		t.Fatalf("unpublish: %+v, %v", got, err)
	}
	if s := rowString(t, tx, `SELECT hold_status FROM holds WHERE hold_id = $1`, h1); s != "released" {
		t.Errorf("hold 1 is %s, want released", s)
	}
	if s := rowString(t, tx, `SELECT hold_status FROM holds WHERE hold_id = $1`, h2); s != "expired" {
		t.Errorf("hold 2 (past its expiry) is %s, want expired", s)
	}
	if s := rowString(t, tx, `SELECT payment_status FROM payments WHERE payment_id = $1`, unstarted); s != "failed" {
		t.Errorf("the unstarted payment is %s, want failed", s)
	}
	var held int
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM tickets WHERE ticket_id = ANY ($1) AND (ticket_status <> 'available' OR hold_id IS NOT NULL)`, tickets).Scan(&held); err != nil || held != 0 {
		t.Errorf("%d tickets not freed (%v)", held, err)
	}
	if !slices.Equal(w.eventCache.events, []int64{ev}) || len(w.seatCache.sections) == 0 ||
		len(w.layoutCache.calls) != 1 || w.layoutCache.calls[0].layoutID != w.layoutA {
		t.Errorf("caches cleared: events %v, sections %v, layouts %+v", w.eventCache.events, w.seatCache.sections, w.layoutCache.calls)
	}
	// A draft: no change, nothing cleared; it can be published again.
	w.eventCache.events = nil
	if again, err := w.events.Unpublish(ctx, w.orgID, w.userID, ev); err != nil || again.Status != "draft" || len(w.eventCache.events) != 0 {
		t.Errorf("unpublish a draft: %+v, %v, cleared %v", again, err, w.eventCache.events)
	}
	if again, err := w.events.Publish(ctx, w.orgID, w.userID, ev); err != nil || again.Status != "published" {
		t.Errorf("publish again: %+v, %v", again, err)
	}
}

// P3/P4: something sold → postponed: sold tickets stay with their owner,
// holds released; the layout stays visible (not cleared); unpublishing
// again changes nothing; publish again, unpublish again (postponed: the
// sale still counts); a cancelled event refuses.
func TestUnpublishToPostponed(t *testing.T) {
	tx := testTx(t)
	w := newPublishWorld(t, tx)
	ev, _, tickets := w.onSale(t, tx, "Postponed", 2)
	if _, err := w.events.Publish(ctx, w.orgID, w.userID, ev); err != nil {
		t.Fatal(err)
	}
	sellTicket(t, tx, tickets[0])
	h := activeHold(t, tx, ev)
	holdTicket(t, tx, h, tickets[1])
	w.layoutCache.calls = nil

	got, err := w.events.Unpublish(ctx, w.orgID, w.userID, ev)
	if err != nil || got.Status != "postponed" {
		t.Fatalf("unpublish after a sale: %+v, %v", got, err)
	}
	if s := rowString(t, tx, `SELECT ticket_status FROM tickets WHERE ticket_id = $1`, tickets[0]); s != "sold" {
		t.Errorf("the sold ticket is %s", s)
	}
	if s := rowString(t, tx, `SELECT ticket_status || '/' || hold_status FROM tickets t, holds h WHERE t.ticket_id = $1 AND h.hold_id = $2`, tickets[1], h); s != "available/released" {
		t.Errorf("the held ticket and its hold: %s, want available/released", s)
	}
	if len(w.layoutCache.calls) != 0 {
		t.Errorf("a postponed event's layout was cleared: %+v", w.layoutCache.calls)
	}
	w.eventCache.events, w.seatCache.sections = nil, nil
	if again, err := w.events.Unpublish(ctx, w.orgID, w.userID, ev); err != nil || again.Status != "postponed" ||
		len(w.eventCache.events) != 0 || len(w.seatCache.sections) != 0 {
		t.Errorf("unpublish a postponed event: %+v, %v; cleared %v, %v (want no change)", again, err, w.eventCache.events, w.seatCache.sections)
	}
	if again, err := w.events.Publish(ctx, w.orgID, w.userID, ev); err != nil || again.Status != "published" {
		t.Errorf("publish a postponed event again: %+v, %v", again, err)
	}
	if again, err := w.events.Unpublish(ctx, w.orgID, w.userID, ev); err != nil || again.Status != "postponed" {
		t.Fatalf("unpublish after publishing again: %+v, %v", again, err)
	}
	setStatus(t, tx, ev, "cancelled")
	if _, err := w.events.Unpublish(ctx, w.orgID, w.userID, ev); code(err) != "event_cancelled" {
		t.Errorf("cancelled: err = %v", err)
	}
}

// Fans on their checkout pages (5b review, item 1): 409 sales_in_progress
// counting them, Retry-After when the last session ends plus the grace
// (2 min here), and nothing changes (the event, the holds, an unstarted
// payment of another hold, the tickets).
func TestUnpublishWithPaymentsInProgress(t *testing.T) {
	tx := testTx(t)
	w := newPublishWorld(t, tx)
	ev, _, tickets := w.onSale(t, tx, "Paying", 3)
	if _, err := w.events.Publish(ctx, w.orgID, w.userID, ev); err != nil {
		t.Fatal(err)
	}
	h1, h2, h3 := activeHold(t, tx, ev), activeHold(t, tx, ev), activeHold(t, tx, ev)
	for i, h := range []int64{h1, h2, h3} {
		holdTicket(t, tx, h, tickets[i])
	}
	unstarted := pendingPayment(t, tx, h1, "")
	pendingPayment(t, tx, h2, "10 minutes")
	pendingPayment(t, tx, h3, "5 minutes")
	w.eventCache.events = nil

	_, err := w.events.Unpublish(ctx, w.orgID, w.userID, ev)
	e, _ := apperr.As(err)
	if e == nil || e.Code != "sales_in_progress" || e.Kind != apperr.KindConflict || e.Details["payments_in_progress"] != 2 {
		t.Fatalf("unpublish while paying: err = %v (%+v)", err, e)
	}
	if e.RetryAfter < 11*time.Minute+50*time.Second || e.RetryAfter > 12*time.Minute {
		t.Errorf("Retry-After %v, want about 12 min (the last session's end + the 2 min grace)", e.RetryAfter)
	}
	if s := eventStatus(t, tx, ev); s != "published" {
		t.Errorf("status %s, want published", s)
	}
	if s := rowString(t, tx, `SELECT string_agg(hold_status, ',' ORDER BY hold_id) FROM holds WHERE hold_id IN ($1, $2, $3)`, h1, h2, h3); s != "active,active,active" {
		t.Errorf("holds %s, want all active", s)
	}
	if s := rowString(t, tx, `SELECT payment_status FROM payments WHERE payment_id = $1`, unstarted); s != "pending" {
		t.Errorf("the other hold's unstarted payment is %s, want pending (untouched)", s)
	}
	if s := rowString(t, tx, `SELECT string_agg(ticket_status, ',' ORDER BY ticket_id) FROM tickets WHERE ticket_id = ANY ($1)`, tickets); s != "held,held,held" {
		t.Errorf("tickets %s, want held", s)
	}
	if len(w.eventCache.events) != 0 {
		t.Errorf("a refused unpublish cleared %v", w.eventCache.events)
	}
}

// A page whose session ended less than PAYMENT_EXPIRY_GRACE (2 min) ago
// is still in progress (the provider's word may come): 409, Retry-After
// the rest of the grace. Past the grace it is abandoned: failed, and the
// unpublish goes on.
func TestUnpublishWithAnAbandonedPayment(t *testing.T) {
	tx := testTx(t)
	w := newPublishWorld(t, tx)
	ev, _, tickets := w.onSale(t, tx, "Abandoned", 1)
	if _, err := w.events.Publish(ctx, w.orgID, w.userID, ev); err != nil {
		t.Fatal(err)
	}
	h := activeHold(t, tx, ev)
	holdTicket(t, tx, h, tickets[0])
	pay := pendingPayment(t, tx, h, "-1 minute")

	_, err := w.events.Unpublish(ctx, w.orgID, w.userID, ev)
	if e, _ := apperr.As(err); e == nil || e.Code != "sales_in_progress" || e.RetryAfter < 50*time.Second || e.RetryAfter > time.Minute {
		t.Fatalf("within the grace: err = %v, want sales_in_progress with Retry-After about 1 min", err)
	}
	if _, err := tx.Exec(ctx, `UPDATE payments SET session_expires_at = now() - interval '3 minutes' WHERE payment_id = $1`, pay); err != nil {
		t.Fatal(err)
	}
	if got, err := w.events.Unpublish(ctx, w.orgID, w.userID, ev); err != nil || got.Status != "draft" {
		t.Fatalf("past the grace: %+v, %v", got, err)
	}
	if s := rowString(t, tx, `SELECT payment_status || '/' || hold_status FROM payments p JOIN holds h USING (hold_id) WHERE payment_id = $1`, pay); s != "failed/released" {
		t.Errorf("the abandoned payment and its hold: %s, want failed/released", s)
	}
}

// A paid hold (converted, its payment succeeded, its ticket sold) is not
// active: the unpublish leaves it, its payment and its ticket alone, and
// the sale makes the event postponed.
func TestUnpublishWithAPaidHold(t *testing.T) {
	tx := testTx(t)
	w := newPublishWorld(t, tx)
	ev, _, tickets := w.onSale(t, tx, "Paid", 1)
	if _, err := w.events.Publish(ctx, w.orgID, w.userID, ev); err != nil {
		t.Fatal(err)
	}
	h := activeHold(t, tx, ev)
	holdTicket(t, tx, h, tickets[0])
	pay := pendingPayment(t, tx, h, "10 minutes")
	for _, q := range []string{
		`UPDATE payments SET payment_status = 'succeeded', paid_at = now() WHERE payment_id = $1`,
		`UPDATE tickets SET ticket_status = 'sold', owner_id = (SELECT user_id FROM payments WHERE payment_id = $1), barcode = 'B' || $1::text, hold_id = NULL, held_price = NULL
			WHERE hold_id = (SELECT hold_id FROM payments WHERE payment_id = $1)`,
		`UPDATE holds SET hold_status = 'converted', ended_at = now() WHERE hold_id = (SELECT hold_id FROM payments WHERE payment_id = $1)`,
	} {
		if _, err := tx.Exec(ctx, q, pay); err != nil {
			t.Fatal(err)
		}
	}
	if got, err := w.events.Unpublish(ctx, w.orgID, w.userID, ev); err != nil || got.Status != "postponed" {
		t.Fatalf("unpublish: %+v, %v", got, err)
	}
	if s := rowString(t, tx, `SELECT payment_status || '/' || hold_status || '/' || ticket_status FROM payments p JOIN holds h USING (hold_id), tickets t
		WHERE p.payment_id = $1 AND t.ticket_id = $2`, pay, tickets[0]); s != "succeeded/converted/sold" {
		t.Errorf("payment/hold/ticket: %s, want succeeded/converted/sold", s)
	}
}

// A succeeded payment on a hold still active (a broken state: the webhook
// ends the hold when it settles the payment) is not the fan's 409: a plain
// error (a 500, logged at ERROR), and nothing changes.
func TestUnpublishWithASettledPaymentOnAnActiveHold(t *testing.T) {
	tx := testTx(t)
	w := newPublishWorld(t, tx)
	ev, _, tickets := w.onSale(t, tx, "Broken", 1)
	if _, err := w.events.Publish(ctx, w.orgID, w.userID, ev); err != nil {
		t.Fatal(err)
	}
	h := activeHold(t, tx, ev)
	holdTicket(t, tx, h, tickets[0])
	pay := pendingPayment(t, tx, h, "10 minutes")
	if _, err := tx.Exec(ctx, `UPDATE payments SET payment_status = 'succeeded', paid_at = now() WHERE payment_id = $1`, pay); err != nil {
		t.Fatal(err)
	}
	_, err := w.events.Unpublish(ctx, w.orgID, w.userID, ev)
	if e, isApp := apperr.As(err); err == nil || isApp {
		t.Fatalf("err = %v (apperr %+v), want a plain error (500)", err, e)
	}
	if s := eventStatus(t, tx, ev); s != "published" {
		t.Errorf("status %s, want published", s)
	}
	if s := rowString(t, tx, `SELECT hold_status FROM holds WHERE hold_id = $1`, h); s != "active" {
		t.Errorf("the hold is %s, want active", s)
	}
}
