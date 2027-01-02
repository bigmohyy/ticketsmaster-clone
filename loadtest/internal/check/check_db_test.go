package check_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/bigmohyy/ticketsmaster-clone/loadtest/internal/check"
	"github.com/bigmohyy/ticketsmaster-clone/loadtest/internal/stacktest"
)

// baseline is a small, healthy database: one event of six tickets (limit 2),
// and fan 1 who bought ticket 1 through fakepay.
const baseline = `
INSERT INTO organizations (org_name) VALUES ('Org');
INSERT INTO cities (city_name, country) VALUES ('City', 'Country');
INSERT INTO venues (venue_name, city_id) VALUES ('Venue', 1);
INSERT INTO categories (category_name) VALUES ('Category');
INSERT INTO subcategories (category_id, subcategory_name) VALUES (1, 'Subcategory');
INSERT INTO layouts (org_id, venue_id, layout_name, image_path) VALUES (1, 1, 'Layout', 'layout.png');
INSERT INTO sections (layout_id, section_name) VALUES (1, 'A');
INSERT INTO seats (section_id, row_label, seat_number) SELECT 1, '1', n::text FROM generate_series(1, 6) AS n ORDER BY n;
INSERT INTO events (org_id, venue_id, layout_id, subcategory_id, event_name, event_status, ticket_limit, starts_at, ends_at)
  VALUES (1, 1, 1, 1, 'Event', 'published', 2, now() + interval '30 days', now() + interval '31 days');
INSERT INTO releases (event_id, release_name, release_type, price) VALUES (1, 'Release', 'standard', 10.00);
INSERT INTO tickets (event_id, seat_id, release_id) SELECT 1, seat_id, 1 FROM seats ORDER BY seat_id;
INSERT INTO users (email, password_hash, first_name, last_name) VALUES
  ('fan1@check.invalid', 'x', 'Fan', 'One'), ('fan2@check.invalid', 'x', 'Fan', 'Two');
INSERT INTO fakepay.endpoints (url, secret) VALUES ('http://api.invalid', 'secret');
` + sale1

// sale1 is fan 1's purchase of ticket 1 (hold 1, payment 1, order 1, its
// webhook delivered and stored).
const sale1 = `
INSERT INTO holds (user_id, event_id, hold_status, expires_at, ended_at) VALUES (1, 1, 'converted', now() + interval '5 minutes', now());
INSERT INTO payments (user_id, hold_id, provider_id, provider_payment_id, amount, currency, payment_status, paid_at)
  VALUES (1, 1, (SELECT provider_id FROM payment_providers WHERE provider_name = 'fakepay'), 'pay_1', 10.00, 'USD', 'succeeded', now());
INSERT INTO orders (user_id, payment_id, total_amount) VALUES (1, 1, 10.00);
UPDATE tickets SET ticket_status = 'sold', owner_id = 1, barcode = 'BARCODE1' WHERE ticket_id = 1;
INSERT INTO ticket_orders (ticket_id, order_id, from_org_id, sale_price) VALUES (1, 1, 1, 10.00);
INSERT INTO fakepay.sessions (id, endpoint_id, reference, amount_cents, currency, status, paid_at, expires_at)
  VALUES ('cs_1', (SELECT max(id) FROM fakepay.endpoints), 'pay_1', 1000, 'USD', 'paid', now(), now() + interval '5 minutes');
INSERT INTO fakepay.outbox (id, endpoint_id, event_type, payload, status, session_id, deliver_until)
  VALUES ('evt_1', (SELECT max(id) FROM fakepay.endpoints), 'payment.succeeded', '{}', 'delivered', 'cs_1', now() + interval '10 minutes');
INSERT INTO payment_events (provider_id, provider_event_id, payment_id, event_type, outcome)
  VALUES ((SELECT provider_id FROM payment_providers WHERE provider_name = 'fakepay'), 'evt_1', 1, 'payment.succeeded', 'applied');
`

// TestChecks plants each problem in a transaction of its own (rolled back)
// and expects the check written for it to find it; the healthy baseline
// passes every check.
func TestChecks(t *testing.T) {
	db := stacktest.Migrated(t)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	pool, err := pgxpool.New(ctx, db.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	if _, err := pool.Exec(ctx, baseline); err != nil {
		t.Fatalf("baseline: %v", err)
	}
	problems, err := check.Run(ctx, pool)
	if err != nil {
		t.Fatal(err)
	}
	if len(problems) > 0 {
		t.Fatalf("the healthy baseline fails: %+v", problems)
	}

	tests := []struct {
		name  string
		plant string
		want  int // the check (index in check.Checks) that must fail
	}{
		{"a ticket sold twice", `
			INSERT INTO holds (user_id, event_id, hold_status, expires_at, ended_at) VALUES (2, 1, 'converted', now() + interval '5 minutes', now());
			INSERT INTO payments (user_id, hold_id, provider_id, provider_payment_id, amount, currency, payment_status, paid_at)
			  VALUES (2, currval('holds_hold_id_seq'), 1, 'pay_2', 10.00, 'USD', 'succeeded', now());
			INSERT INTO orders (user_id, payment_id, total_amount) VALUES (2, currval('payments_payment_id_seq'), 10.00);
			INSERT INTO ticket_orders (ticket_id, order_id, from_org_id, sale_price) VALUES (1, currval('orders_order_id_seq'), 1, 10.00);`, 0},
		{"a sold ticket without a sale row", `
			UPDATE tickets SET ticket_status = 'sold', owner_id = 2, barcode = 'BARCODE2' WHERE ticket_id = 2;`, 1},
		{"a sale row to someone else than the owner", `
			UPDATE tickets SET owner_id = 2 WHERE ticket_id = 1;`, 1},
		{"a ticket held by an expired hold", `
			INSERT INTO holds (user_id, event_id, hold_status, expires_at, ended_at) VALUES (2, 1, 'expired', now(), now());
			UPDATE tickets SET ticket_status = 'held', hold_id = currval('holds_hold_id_seq'), held_price = 10.00 WHERE ticket_id = 3;`, 2},
		{"an active hold without tickets", `
			INSERT INTO holds (user_id, event_id, expires_at) VALUES (2, 1, now() + interval '5 minutes');`, 2},
		{"an order whose total isn't its payment's", `
			UPDATE orders SET total_amount = 11.00;`, 3},
		{"an order whose total isn't its tickets' prices", `
			UPDATE ticket_orders SET sale_price = 9.00;`, 3},
		{"a succeeded payment without an order or a refund owed", `
			INSERT INTO holds (user_id, event_id, hold_status, expires_at, ended_at) VALUES (2, 1, 'converted', now() + interval '5 minutes', now());
			INSERT INTO payments (user_id, hold_id, provider_id, provider_payment_id, amount, currency, payment_status, paid_at)
			  VALUES (2, currval('holds_hold_id_seq'), 1, 'pay_3', 10.00, 'USD', 'succeeded', now());`, 4},
		{"a fan over the event's ticket_limit", `
			INSERT INTO holds (user_id, event_id, expires_at) VALUES (1, 1, now() + interval '5 minutes');
			UPDATE tickets SET ticket_status = 'held', hold_id = currval('holds_hold_id_seq'), held_price = 10.00 WHERE ticket_id IN (4, 5);`, 5},
		{"a fan over a release's per_fan_limit", `
			UPDATE releases SET per_fan_limit = 1;
			INSERT INTO holds (user_id, event_id, expires_at) VALUES (1, 1, now() + interval '5 minutes');
			UPDATE tickets SET ticket_status = 'held', hold_id = currval('holds_hold_id_seq'), held_price = 10.00 WHERE ticket_id = 4;`, 5},
		{"fakepay didn't take the money we recorded", `
			UPDATE fakepay.sessions SET status = 'open', paid_at = NULL;`, 6},
		{"fakepay took another amount", `
			UPDATE fakepay.sessions SET amount_cents = 999;`, 6},
		{"fakepay took money we have no payment for", `
			INSERT INTO fakepay.sessions (id, endpoint_id, reference, amount_cents, currency, status, paid_at, expires_at)
			  VALUES ('cs_x', (SELECT max(id) FROM fakepay.endpoints), 'pay_unknown', 500, 'USD', 'paid', now(), now() + interval '5 minutes');`, 6},
		{"a ticket in a status the check doesn't know", `
			ALTER TABLE tickets DROP CONSTRAINT tickets_ticket_status_check;
			UPDATE tickets SET ticket_status = 'lost' WHERE ticket_id = 6;`, 7},
		{"a delivered webhook we never stored", `
			INSERT INTO fakepay.outbox (id, endpoint_id, event_type, payload, status, session_id, deliver_until)
			  VALUES ('evt_2', (SELECT max(id) FROM fakepay.endpoints), 'payment.succeeded', '{}', 'delivered', 'cs_1', now() + interval '10 minutes');`, 8},
		{"a stored event fakepay never sent", `
			INSERT INTO payment_events (provider_id, provider_event_id, payment_id, event_type, outcome)
			  VALUES (1, 'evt_ghost', 1, 'payment.succeeded', 'ignored');`, 8},
		{"a refund still owed", `
			UPDATE payments SET refund_due_at = now() - interval '90 seconds';`, 9},
		{"a failed payment with an order", `
			UPDATE payments SET payment_status = 'failed';`, 10},
		{"a converted hold without an order", `
			INSERT INTO holds (user_id, event_id, hold_status, expires_at, ended_at) VALUES (2, 1, 'converted', now() + interval '5 minutes', now());`, 10},
	}
	covered := map[int]bool{}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			covered[tt.want] = true
			tx, err := pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = tx.Rollback(ctx) }()
			if _, err := tx.Exec(ctx, tt.plant); err != nil {
				t.Fatalf("plant: %v", err)
			}
			problems, err := check.Run(ctx, tx)
			if err != nil {
				t.Fatal(err)
			}
			want := check.Checks[tt.want].Name
			for _, p := range problems {
				if p.Check == want {
					if p.Count < 1 || len(p.Examples) < 1 {
						t.Errorf("%q: count %d, examples %v", want, p.Count, p.Examples)
					}
					return
				}
			}
			t.Errorf("%q not found; problems: %+v", want, problems)
		})
	}
	for i, c := range check.Checks {
		if !covered[i] {
			t.Errorf("no test plants a problem for %q", c.Name)
		}
	}
}

// Print lists every check, the failed ones with their count and examples.
func TestPrint(t *testing.T) {
	var b strings.Builder
	check.Print(&b, []check.Problem{{Check: check.Checks[0].Name, Count: 12, Examples: []string{"1", "2"}}})
	out := b.String()
	if !strings.Contains(out, "FAIL  "+check.Checks[0].Name+": 12 (1, 2, ...)") {
		t.Errorf("Print = %q, want the failed check with its examples", out)
	}
	if got := strings.Count(out, "ok    "); got != len(check.Checks)-1 {
		t.Errorf("Print = %q, want %d ok lines", out, len(check.Checks)-1)
	}
}
