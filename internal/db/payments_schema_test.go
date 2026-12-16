package db_test

import (
	"context"
	"testing"
	"time"

	"github.com/bigmohyy/ticketsmaster-clone/internal/db"
)

// The payments migration (step 5, docs/api-design.md "Step 5 design" 5.4):
// the fake provider's row exists; a pending payment starts with no
// checkout_url, session_expires_at or paid_at; each provider event is
// stored once (a redelivery is refused with 23505 on
// payment_events_provider_id_provider_event_id_key, which the webhook
// answers with 2xx and nothing done); an event with no known payment is
// still recorded (payment_id NULL).
func TestPaymentEventsStoredOnce(t *testing.T) {
	tx := testTx(t)
	q := db.New(tx)
	ctx := context.Background()
	f := createHoldFixture(t, tx, 1)
	fan := createTestUser(t, q, "payer").UserID
	hold := createHold(t, q, fan, f.eventID, time.Minute)

	var provider int64
	if err := tx.QueryRow(ctx, `SELECT provider_id FROM payment_providers WHERE provider_name = 'fakepay'`).Scan(&provider); err != nil {
		t.Fatalf("the fakepay provider row: %v", err)
	}
	var payment int64
	var url *string
	var sessionEnds, paid *time.Time
	if err := tx.QueryRow(ctx, `INSERT INTO payments (user_id, hold_id, provider_id, provider_payment_id, amount, currency)
		VALUES ($1, $2, $3, 'pay_test', 50.00, 'USD')
		RETURNING payment_id, checkout_url, session_expires_at, paid_at`, fan, hold, provider).Scan(&payment, &url, &sessionEnds, &paid); err != nil {
		t.Fatal(err)
	}
	if url != nil || sessionEnds != nil || paid != nil {
		t.Errorf("a new payment: checkout_url %v, session_expires_at %v, paid_at %v; want all null", url, sessionEnds, paid)
	}

	insert := func(eventID string, paymentID *int64, outcome *string) error {
		t.Helper()
		sp, err := tx.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		_, err = sp.Exec(ctx, `INSERT INTO payment_events (provider_id, provider_event_id, payment_id, event_type, outcome)
			VALUES ($1, $2, $3, 'payment.succeeded', $4)`, provider, eventID, paymentID, outcome)
		if err != nil {
			_ = sp.Rollback(ctx)
			return err
		}
		if err := sp.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		return nil
	}
	applied, ignored, parked, other := "applied", "ignored", "parked", "done"
	if err := insert("evt_1", &payment, &applied); err != nil {
		t.Fatalf("the first delivery: %v", err)
	}
	wantRefused(t, "the same event again", insert("evt_1", &payment, &applied), "23505", "payment_events_provider_id_provider_event_id_key")
	if err := insert("evt_unknown", nil, &ignored); err != nil {
		t.Errorf("an event with no known payment: %v; want it recorded", err)
	}
	// What the event did (migration 20261216120000): one of three, always
	// said (no default).
	if err := insert("evt_parked", &payment, &parked); err != nil {
		t.Errorf("a parked event: %v; want it recorded", err)
	}
	wantRefused(t, "another outcome", insert("evt_other", &payment, &other), "23514", "payment_events_outcome_check")
	wantRefused(t, "no outcome", insert("evt_none", &payment, nil), "23502", "")
}
