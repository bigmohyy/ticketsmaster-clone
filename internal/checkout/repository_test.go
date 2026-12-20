package checkout

import (
	"context"
	"testing"
	"time"
)

// nextHoldExpiry: "none active" when no hold is active, else the wait
// until the earliest expires_at (negative once due), by Postgres's clock.
// Other tests and the dev database may have active holds, and this test
// must not touch them, so it shadows holds with an empty temporary table
// of the same shape, in its own transaction (a temporary table comes
// first in the search path; it is dropped with the rollback).
func TestNextHoldExpiry(t *testing.T) {
	tx := testTx(t)
	ctx := context.Background()
	// INCLUDING ALL copies hold_id's default, nextval of the real
	// holds_hold_id_seq: the rows below take real IDs from that sequence,
	// and a rollback doesn't give them back (sequences aren't
	// transactional). Harmless: hold IDs only need to be unique, not
	// gapless.
	exec(t, tx, `CREATE TEMPORARY TABLE holds (LIKE public.holds INCLUDING ALL)`)
	repo := NewRepository(tx)

	if wait, ok, err := repo.nextHoldExpiry(ctx, testPaymentGrace); err != nil || ok {
		t.Errorf("no hold = %s, %v, %v; want none active", wait, ok, err)
	}

	exec(t, tx, `INSERT INTO holds (user_id, event_id, expires_at, hold_status, ended_at)
		VALUES (1, 1, now() - interval '1 hour', 'expired', now())`) // ended: doesn't count
	if wait, ok, err := repo.nextHoldExpiry(ctx, testPaymentGrace); err != nil || ok {
		t.Errorf("only an ended hold = %s, %v, %v; want none active", wait, ok, err)
	}

	exec(t, tx, `INSERT INTO holds (user_id, event_id, expires_at) VALUES
		(1, 2, now() + interval '90 seconds'), (2, 1, now() + interval '1 hour')`)
	if wait, ok, err := repo.nextHoldExpiry(ctx, testPaymentGrace); err != nil || !ok || wait != 90*time.Second {
		t.Errorf("active holds = %s, %v, %v; want the earliest, 90 s away", wait, ok, err)
	}

	exec(t, tx, `INSERT INTO holds (user_id, event_id, expires_at) VALUES (3, 1, now() - interval '2 minutes')`)
	if wait, ok, err := repo.nextHoldExpiry(ctx, testPaymentGrace); err != nil || !ok || wait != -2*time.Minute {
		t.Errorf("a hold already due = %s, %v, %v; want -2m", wait, ok, err)
	}
}
