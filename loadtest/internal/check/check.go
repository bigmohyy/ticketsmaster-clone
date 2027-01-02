// Package check is the SQL check every load-test run ends with (K6 A,
// docs/api-design.md 7.5, step 4c, R6 A): it reads the stack's database in
// one snapshot and lists what must never happen, whatever the load: a seat
// sold twice, a payment with two orders, a fan over a limit, money taken for
// nothing, or fakepay and us disagreeing about who paid.
package check

import (
	"context"
	"fmt"
	"io"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/database"
)

// examples is how many offending rows each problem lists.
const examples = 10

// Check is one rule. Its query returns one text column, id: the rows that
// break the rule (nothing when it holds).
type Check struct {
	Name  string
	Query string
}

// Checks are the rules, in the order they are reported.
var Checks = []Check{
	{"no ticket sold twice (two sale rows)", `
		SELECT ticket_id::text AS id FROM ticket_orders GROUP BY ticket_id HAVING count(*) > 1`},

	{"every sold ticket has exactly one sale row, to its owner", `
		SELECT t.ticket_id::text AS id FROM tickets t
		WHERE t.ticket_status = 'sold'
		  AND (SELECT count(*) FROM ticket_orders s WHERE s.ticket_id = t.ticket_id) <> 1
		UNION
		SELECT s.ticket_id::text FROM ticket_orders s
		JOIN tickets t USING (ticket_id) JOIN orders o USING (order_id)
		WHERE t.ticket_status <> 'sold' OR t.owner_id IS DISTINCT FROM o.user_id`},

	{"every held ticket is in an active hold, and every active hold has tickets", `
		SELECT 'ticket ' || t.ticket_id AS id FROM tickets t
		LEFT JOIN holds h ON h.hold_id = t.hold_id
		WHERE t.ticket_status = 'held' AND (h.hold_id IS NULL OR h.hold_status <> 'active')
		UNION
		SELECT 'hold ' || h.hold_id FROM holds h
		WHERE h.hold_status = 'active' AND NOT EXISTS (SELECT 1 FROM tickets t WHERE t.hold_id = h.hold_id)`},

	{"no payment has two orders; each order's total = its payment = its tickets' prices", `
		SELECT 'payment ' || payment_id AS id FROM orders GROUP BY payment_id HAVING count(*) > 1
		UNION
		SELECT 'order ' || o.order_id FROM orders o JOIN payments p USING (payment_id)
		WHERE o.total_amount <> p.amount OR o.user_id <> p.user_id
		   OR o.total_amount <> (SELECT coalesce(sum(s.sale_price), 0) FROM ticket_orders s WHERE s.order_id = o.order_id)`},

	{"every succeeded payment has an order or a refund owed", `
		SELECT p.payment_id::text AS id FROM payments p
		WHERE p.payment_status = 'succeeded' AND p.refund_due_at IS NULL
		  AND NOT EXISTS (SELECT 1 FROM orders o WHERE o.payment_id = p.payment_id)`},

	// What a fan owns plus what they hold, as the ticket limit counts it
	// (CountTicketsTowardLimit), per event and per limited release.
	{"no fan over an event's ticket_limit or a release's per_fan_limit", `
		WITH mine AS (
			SELECT t.event_id, t.release_id, coalesce(t.owner_id, h.user_id) AS user_id
			FROM tickets t
			LEFT JOIN holds h ON h.hold_id = t.hold_id AND h.hold_status = 'active'
			WHERE t.ticket_status = 'sold' OR (t.ticket_status = 'held' AND h.hold_id IS NOT NULL))
		SELECT 'fan ' || m.user_id || ' event ' || m.event_id AS id
		FROM mine m JOIN events e USING (event_id)
		GROUP BY m.user_id, m.event_id, e.ticket_limit HAVING count(*) > e.ticket_limit
		UNION
		SELECT 'fan ' || m.user_id || ' release ' || m.release_id
		FROM mine m JOIN releases r USING (release_id)
		WHERE r.per_fan_limit IS NOT NULL
		GROUP BY m.user_id, m.release_id, r.per_fan_limit HAVING count(*) > r.per_fan_limit`},

	// Money taken: fakepay's session paid (or paid, then refunded); ours
	// succeeded, refunded, or failed with a refund owed. The session is
	// found by our reference, as fakepay's webhooks find the payment.
	{"fakepay and we agree on who paid, and how much", `
		SELECT 'payment ' || p.payment_id AS id
		FROM payments p
		LEFT JOIN fakepay.sessions s ON s.reference = p.provider_payment_id
		WHERE (p.payment_status IN ('succeeded', 'refunded') OR p.refund_due_at IS NOT NULL)
		  AND (s.id IS NULL OR s.status NOT IN ('paid', 'refunded') OR s.amount_cents <> (p.amount * 100)::bigint)
		UNION
		SELECT 'session ' || s.id
		FROM fakepay.sessions s
		LEFT JOIN payments p ON p.provider_payment_id = s.reference
		WHERE s.status IN ('paid', 'refunded')
		  AND (p.payment_id IS NULL
		       OR NOT (p.payment_status IN ('succeeded', 'refunded') OR p.refund_due_at IS NOT NULL))`},

	{"per event, available + held + sold = every ticket", `
		SELECT event_id::text AS id FROM tickets GROUP BY event_id
		HAVING count(*) FILTER (WHERE ticket_status IN ('available', 'held', 'sold')) <> count(*)`},

	// Step 4d, P5 A. Every webhook fakepay delivered reached us and was
	// stored (at most once: payment_events' unique key), and we stored
	// nothing fakepay never sent. Duplicates (send_twice, a resend) are the
	// same event ID.
	{"every webhook fakepay delivered is stored once, and nothing else", `
		SELECT 'event ' || o.id AS id FROM fakepay.outbox o
		WHERE o.status = 'delivered'
		  AND NOT EXISTS (SELECT 1 FROM payment_events e WHERE e.provider_event_id = o.id)
		UNION
		SELECT 'stored ' || e.provider_event_id FROM payment_events e
		WHERE NOT EXISTS (SELECT 1 FROM fakepay.outbox o WHERE o.id = e.provider_event_id)`},

	// Money owed back and not yet returned: after a run has settled (the
	// runner waits for the refunds job), none. Each with how long it's owed.
	{"no refund still owed", `
		SELECT 'payment ' || payment_id || ' (owed ' || extract(epoch FROM now() - refund_due_at)::bigint || ' s)' AS id
		FROM payments
		WHERE refund_due_at IS NOT NULL AND payment_status <> 'refunded'`},

	// An order only from money taken; a converted hold only through an order
	// paid by one of its payments. (A failed payment's hold may still be
	// converted, by a later payment: declined, then paid.)
	{"only a succeeded or refunded payment has an order, and every converted hold has one", `
		SELECT 'payment ' || p.payment_id AS id FROM payments p JOIN orders o USING (payment_id)
		WHERE p.payment_status NOT IN ('succeeded', 'refunded')
		UNION
		SELECT 'hold ' || h.hold_id FROM holds h
		WHERE h.hold_status = 'converted'
		  AND NOT EXISTS (SELECT 1 FROM payments p JOIN orders o USING (payment_id) WHERE p.hold_id = h.hold_id)`},
}

// Problem is a rule that didn't hold.
type Problem struct {
	Check    string
	Count    int64
	Examples []string // at most examples, sorted
}

// Run runs every check in one read-only snapshot, so they all see the same
// moment. A nil slice means everything holds. conn is the pool (or, in
// tests, a transaction: the checks then run in a savepoint of it).
func Run(ctx context.Context, conn database.Beginner) ([]Problem, error) {
	var problems []Problem
	err := database.WithSnapshot(ctx, conn, func(tx pgx.Tx) error {
		for _, c := range Checks {
			var p Problem
			if err := tx.QueryRow(ctx, `WITH bad AS (`+c.Query+`)
				SELECT count(*), coalesce((SELECT array_agg(id ORDER BY id) FROM (SELECT id FROM bad ORDER BY id LIMIT $1) x), '{}')
				FROM bad`, examples).Scan(&p.Count, &p.Examples); err != nil {
				return fmt.Errorf("check %q: %w", c.Name, err)
			}
			if p.Count > 0 {
				p.Check = c.Name
				problems = append(problems, p)
			}
		}
		return nil
	})
	return problems, err
}

// Print writes one line per check, ok or the problem with its examples.
func Print(w io.Writer, problems []Problem) {
	failed := map[string]Problem{}
	for _, p := range problems {
		failed[p.Check] = p
	}
	for _, c := range Checks {
		p, bad := failed[c.Name]
		if !bad {
			fmt.Fprintf(w, "ok    %s\n", c.Name)
			continue
		}
		more := ""
		if p.Count > int64(len(p.Examples)) {
			more = ", ..."
		}
		fmt.Fprintf(w, "FAIL  %s: %d (%s%s)\n", c.Name, p.Count, strings.Join(p.Examples, ", "), more)
	}
}
