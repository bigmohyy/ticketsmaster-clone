package e2e_test

import (
	"testing"
	"time"

	"github.com/bigmohyy/ticketsmaster-clone/internal/e2e"
)

// Group 7, the API (case 14, docs/api-design.md 7.4).

// TestAPIRestartedMidPurchase stops the API while a fan is on fakepay's
// checkout page, then the fan pays. Checks that the API stopped cleanly;
// that fakepay keeps retrying the success webhook while the API's port
// refuses it (the event's attempts rise, still pending). The API started
// again on the same address, the next retry is delivered, and the payment
// ends in exactly one order; the fan's session survived the restart.
func TestAPIRestartedMidPurchase(t *testing.T) {
	env := e2e.Start(t, e2e.WithLinks())
	p := startPaying(t, env)

	if err := env.StopProgram(t, "api"); err != nil {
		t.Fatalf("the API's stop: %v", err)
	}

	env.Fakepay.Complete(t, p.payment.SessionID(), e2e.Pay{})
	e2e.Eventually(t, 20*time.Second, func() bool {
		ev, ok := successEvent(t, env)
		return ok && ev.Status == "pending" && ev.Attempts >= 3
	}, "fakepay to retry the success webhook while the API is down")

	env.StartProgram(t, "api")

	payAndCheckDelivered(t, env, p)
	p.fan.Get(t, "/api/v1/me").Expect(t, 200)
}
