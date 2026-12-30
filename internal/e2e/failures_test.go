package e2e_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/bigmohyy/ticketsmaster-clone/internal/e2e"
)

// The checks of group 7's helpers themselves (7a). The failure-mode cases
// that use them are in failure_*_test.go.

// TestPurchaseThroughLinks: an environment started WithLinks, with every
// link open, buys a ticket. Checks that a whole purchase goes through the
// links (the API's database and Redis, its call to fakepay, fakepay's
// webhook back) and that each program's connections carry its own
// application_name.
func TestPurchaseThroughLinks(t *testing.T) {
	env := e2e.Start(t, e2e.WithLinks())
	for _, name := range []string{e2e.LinkPostgres, e2e.LinkCacheRedis, e2e.LinkLimitsRedis, e2e.LinkProvider, e2e.LinkWebhook} {
		env.Link(t, name)
	}
	fan := env.NewFan(t)
	hold := fan.Hold(t, e2e.EventConcert, env.OnSaleTickets(t, e2e.EventConcert, 1)...)
	payment := fan.StartPayment(t, hold.HoldID)
	env.Fakepay.Complete(t, payment.SessionID(), e2e.Pay{})
	fan.WaitForPayment(t, payment.PaymentID, "succeeded")
	if n := env.Count(t, `SELECT count(*) FROM orders WHERE user_id = $1`, fan.UserID); n != 1 {
		t.Errorf("%d orders, want 1", n)
	}
	for _, program := range []string{"api", "worker", "fakepay"} {
		if n := env.Count(t, `SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND application_name = $1`,
			e2e.AppName(program)); n == 0 {
			t.Errorf("no connection named %s", e2e.AppName(program))
		}
	}
}

// TestRestartOneProgram: the API is stopped and started again while the
// worker and fakepay keep running. Checks that the stop is clean, the API's
// port refuses requests meanwhile (at once, not after a timeout), the other
// programs still answer, and the restarted API serves the same URL with
// the fan's session still valid.
func TestRestartOneProgram(t *testing.T) {
	env := e2e.Start(t)
	fan := env.NewFan(t)
	if err := env.StopProgram(t, "api"); err != nil {
		t.Fatalf("StopProgram: %v", err)
	}
	start := time.Now()
	if _, err := env.Anonymous().Send("GET", "/healthz", nil); err == nil {
		t.Error("the stopped API still answers")
	}
	if took := time.Since(start); took > 5*time.Second {
		t.Errorf("a request to the stopped API failed after %s; want refused at once", took)
	}
	env.Metric(t, "worker", "worker_job_runs_total")
	env.Metric(t, "fakepay", "http_requests_in_flight")

	env.StartProgram(t, "api")
	env.Anonymous().Get(t, "/healthz").Expect(t, 200)
	fan.Get(t, "/api/v1/me").Expect(t, 200)
}

// TestKillDBConnections: the API's database connections are ended. Checks
// that some were, that the other programs' weren't, and that the API
// answers again (its pool reconnects).
func TestKillDBConnections(t *testing.T) {
	env := e2e.Start(t)
	// pgxpool pings a connection idle for over a second before handing it
	// out and drops a dead one, but one used within the last second is
	// handed out unchecked: each such killed connection fails one request
	// ("conn closed", a 500) before the pool drops it, the failure under
	// test (7.4, case 5).
	env.AllowErrors(`status=500|msg="internal error" error="[^"]*(conn closed|terminating connection)`)
	// The worker's connections to this test's database only: other
	// databases on the server (the dev one, another test's copy) may have
	// workers of their own.
	const workerConns = `SELECT count(*) FROM pg_stat_activity
		WHERE datname = current_database() AND application_name = $1`
	worker := env.Count(t, workerConns, e2e.AppName("worker"))
	if worker == 0 {
		t.Fatal("the worker has no database connection to keep: nothing to check")
	}
	if n := env.KillDBConnections(t, "api"); n == 0 {
		t.Fatal("no API connection to end")
	}
	if got := env.Count(t, workerConns, e2e.AppName("worker")); got < worker {
		t.Errorf("the worker's connections went from %d to %d; want them untouched", worker, got)
	}
	e2e.Eventually(t, 10*time.Second, func() bool {
		r, err := env.Anonymous().Send("GET", "/api/v1/events/1", nil)
		return err == nil && r.Status == 200
	}, "the API to answer after its connections were ended")
}

// TestLockRowsAndReadyz: a row is locked by the test; another transaction
// can't take it until the lock is released. /readyz reports every
// dependency.
func TestLockRowsAndReadyz(t *testing.T) {
	env := e2e.Start(t)
	ready := env.Readyz(t)
	if ready.Status != 200 || ready.Checks["database"] != "ok" {
		t.Errorf("/readyz: %+v; want 200 with the database ok", ready)
	}
	release := env.LockRows(t, `SELECT 1 FROM events WHERE event_id = $1 FOR UPDATE`, e2e.EventConcert)
	tryLock := func() error {
		ctx := context.Background()
		tx, err := env.DB.Begin(ctx)
		if err != nil {
			return err
		}
		defer func() { _ = tx.Rollback(ctx) }()
		_, err = tx.Exec(ctx, `SELECT 1 FROM events WHERE event_id = $1 FOR UPDATE NOWAIT`, e2e.EventConcert)
		return err
	}
	var pgErr *pgconn.PgError
	if err := tryLock(); !errors.As(err, &pgErr) || pgErr.Code != "55P03" {
		t.Errorf("while locked: %v; want 55P03 lock_not_available", err)
	}
	release()
	if err := tryLock(); err != nil {
		t.Errorf("after the release: %v", err)
	}
}

// TestResendAndEnableEndpoint: after a purchase, fakepay's events list the
// delivered success; resending it delivers it again, which the API
// recognizes (still one order); enabling an enabled endpoint is a 200.
func TestResendAndEnableEndpoint(t *testing.T) {
	env := e2e.Start(t)
	fan := env.NewFan(t)
	hold := fan.Hold(t, e2e.EventConcert, env.OnSaleTickets(t, e2e.EventConcert, 1)...)
	payment := fan.StartPayment(t, hold.HoldID)
	env.Fakepay.Complete(t, payment.SessionID(), e2e.Pay{})
	fan.WaitForPayment(t, payment.PaymentID, "succeeded")

	var success e2e.FakepayEvent
	e2e.Eventually(t, 10*time.Second, func() bool {
		for _, ev := range env.FakepayEvents(t) {
			if ev.Type == "payment.succeeded" && ev.Status == "delivered" {
				success = ev
				return true
			}
		}
		return false
	}, "fakepay to list the delivered success")

	env.Fakepay.Resend(t, success.ID)
	e2e.Eventually(t, 10*time.Second, func() bool {
		return env.Count(t, `SELECT count(*) FROM fakepay.deliveries WHERE outbox_id = $1 AND status_code BETWEEN 200 AND 299`, success.ID) >= 2
	}, "the resent event to be delivered")
	if n := env.Count(t, `SELECT count(*) FROM orders WHERE user_id = $1`, fan.UserID); n != 1 {
		t.Errorf("%d orders after the resend, want 1", n)
	}
	env.Fakepay.EnableEndpoint(t)
}
