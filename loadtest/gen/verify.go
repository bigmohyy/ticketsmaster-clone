package main

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5/pgxpool"
)

// verify checks what was written against what was planned, as the dev seed
// checks itself, and reports every mismatch together.
func verify(ctx context.Context, pool *pgxpool.Pool, sz sizes, c catalog) error {
	checks := []struct {
		what string
		sql  string
		args []any
		want int64
	}{
		{"seats in the layout", `SELECT count(*) FROM seats st JOIN sections s USING (section_id) WHERE s.layout_id = $1`,
			[]any{c.layoutID}, int64(sz.seats())},
		{"tickets of the big event", "SELECT count(*) FROM tickets WHERE event_id = $1", []any{c.big.EventID}, int64(sz.seats())},
		{"tickets of the rush event", "SELECT count(*) FROM tickets WHERE event_id = $1", []any{c.rush.EventID}, int64(sz.rushTickets)},
		{"tickets not available", "SELECT count(*) FROM tickets WHERE ticket_status <> 'available'", nil, 0},
		// The rule the database can't enforce: a ticket's seat is in its
		// event's layout.
		{"tickets whose seat is outside their event's layout", `SELECT count(*)
			FROM tickets t JOIN events e USING (event_id) JOIN seats st USING (seat_id) JOIN sections s ON s.section_id = st.section_id
			WHERE s.layout_id <> e.layout_id`, nil, 0},
		{"releases without an open window", `SELECT count(*) FROM releases r
			WHERE NOT EXISTS (SELECT 1 FROM release_windows w
				WHERE w.release_id = r.release_id AND w.starts_at <= now() AND w.ends_at > now() AND w.presale_code IS NULL)`, nil, 0},
		{"fans", "SELECT count(*) FROM users", nil, int64(sz.fans)},
		{"fans without exactly one session", `SELECT count(*) FROM users u
			WHERE (SELECT count(*) FROM sessions s WHERE s.user_id = u.user_id) <> 1`, nil, 0},
	}
	var errs []error
	for _, ch := range checks {
		var got int64
		if err := pool.QueryRow(ctx, ch.sql, ch.args...).Scan(&got); err != nil {
			return fmt.Errorf("check %s: %w", ch.what, err)
		}
		if got != ch.want {
			errs = append(errs, fmt.Errorf("%s: %d, want %d", ch.what, got, ch.want))
		}
	}
	if err := errors.Join(errs...); err != nil {
		return fmt.Errorf("the generated data doesn't check out:\n%w", err)
	}
	return nil
}
