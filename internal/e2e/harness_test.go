package e2e_test

import (
	"fmt"
	"testing"

	"github.com/bigmohyy/ticketsmaster-clone/internal/e2e"
)

// TestExampleHoldAndRelease is the example to copy: a fan holds a seat,
// another fan can't take it, the first lets it go, and the second gets it.
func TestExampleHoldAndRelease(t *testing.T) {
	env := e2e.Start(t)
	alice, bob := env.NewFan(t), env.NewFan(t)
	seat := env.OnSaleTickets(t, e2e.EventConcert, 1)[0]

	hold := alice.Hold(t, e2e.EventConcert, seat)
	if hold.Status != "active" || len(hold.Tickets) != 1 || hold.Tickets[0].TicketID != seat {
		t.Fatalf("alice's hold: %+v", hold)
	}

	// Bob asks for the same seat: refused, with the API's error code.
	bob.Post(t, "/api/v1/holds", map[string]any{
		"event_id":   e2e.EventConcert,
		"ticket_ids": []int64{seat},
	}).ExpectError(t, 409, "tickets_unavailable")

	alice.Delete(t, fmt.Sprintf("/api/v1/holds/%d", hold.HoldID)).Expect(t, 204)
	bob.Hold(t, e2e.EventConcert, seat)
}

// TestEnvironmentsAreIsolated checks the harness itself: a seat held in one
// environment is on sale again in the next (its own database, its own
// Redis), and a hold takes the seat out of the catalog at once (the seat
// cache is cleared through the real Redis).
func TestEnvironmentsAreIsolated(t *testing.T) {
	var seat int64
	t.Run("first", func(t *testing.T) {
		env := e2e.Start(t)
		seat = env.OnSaleTickets(t, e2e.EventConcert, 1)[0]
		env.NewFan(t).Hold(t, e2e.EventConcert, seat)
		if next := env.OnSaleTickets(t, e2e.EventConcert, 1)[0]; next == seat {
			t.Errorf("seat %d still on sale after its hold", seat)
		}
	})
	t.Run("second", func(t *testing.T) {
		env := e2e.Start(t)
		if first := env.OnSaleTickets(t, e2e.EventConcert, 1)[0]; first != seat {
			t.Errorf("first seat on sale is %d, want %d: the first environment's hold leaked", first, seat)
		}
	})
}

// TestStopIsClean checks that Stop returns nil when nothing is running and
// the API then refuses connections.
func TestStopIsClean(t *testing.T) {
	env := e2e.Start(t)
	env.Anonymous().Get(t, "/healthz").Expect(t, 200)
	if err := env.Stop(); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if _, err := env.Anonymous().Send("GET", "/healthz", nil); err == nil {
		t.Error("the API still answers after Stop")
	}
}
