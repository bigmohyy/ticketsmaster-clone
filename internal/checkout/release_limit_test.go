package checkout

import (
	"context"
	"fmt"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/apperr"
)

// limitWorld is a fixture (ticket_limit 4) with two limited releases, each
// with a public window open now: a (per_fan_limit 2, tickets a) and b (1,
// tickets b); the Standard release's tickets (c) have no limit of their
// own.
type limitWorld struct {
	f       fixture
	s       *Service
	relA    int64
	relB    int64
	a, b, c []int64
}

func newLimitWorld(t *testing.T, conn Conn) limitWorld {
	t.Helper()
	f := newFixture(t, conn, 12)
	w := limitWorld{f: f, s: newTestService(t, conn), a: f.tickets[0:5], b: f.tickets[5:8], c: f.tickets[8:12]}
	w.relA = f.moveToRelease(t, conn, w.a, "public")
	w.relB = f.moveToRelease(t, conn, w.b, "public")
	exec(t, conn, `UPDATE releases SET per_fan_limit = 2 WHERE release_id = $1`, w.relA)
	exec(t, conn, `UPDATE releases SET per_fan_limit = 1 WHERE release_id = $1`, w.relB)
	return w
}

func (w limitWorld) fan(t *testing.T, conn Conn) int64 {
	t.Helper()
	return w.f.user(t, conn, "fan"+tagSuffix())
}

var tagCounter struct {
	sync.Mutex
	n int
}

func tagSuffix() string {
	tagCounter.Lock()
	defer tagCounter.Unlock()
	tagCounter.n++
	return fmt.Sprint(tagCounter.n)
}

// overReleases returns release_limit_reached's listed releases as
// "id:limit:counted", or fails the test for any other error.
func overReleases(t *testing.T, err error) []string {
	t.Helper()
	e, ok := apperr.As(err)
	if !ok || e.Code != "release_limit_reached" {
		t.Fatalf("err = %v, want release_limit_reached", err)
	}
	var out []string
	for _, r := range e.Details["releases"].([]map[string]any) {
		out = append(out, fmt.Sprintf("%d:%d:%d", r["release_id"], r["per_fan_limit"], r["counted"]))
	}
	return out
}

func entry(releaseID int64, limit, counted int) string {
	return fmt.Sprintf("%d:%d:%d", releaseID, limit, counted)
}

// The per-fan release limit in POST /holds (6.2, 6.8 L3).
func TestReleaseLimitOnCreate(t *testing.T) {
	ctx := context.Background()
	t.Run("exactly at the limit, others unaffected", func(t *testing.T) {
		tx := testTx(t)
		w := newLimitWorld(t, tx)
		// 2 of a (its limit) + 1 of b (its limit) + 1 of c: the event's 4.
		if _, err := w.s.CreateHold(ctx, CreateHoldInput{UserID: w.fan(t, tx), EventID: w.f.eventID,
			TicketIDs: []int64{w.a[0], w.a[1], w.b[0], w.c[0]}}); err != nil {
			t.Fatalf("at the limits: %v", err)
		}
	})
	t.Run("over one release", func(t *testing.T) {
		tx := testTx(t)
		w := newLimitWorld(t, tx)
		_, err := w.s.CreateHold(ctx, CreateHoldInput{UserID: w.fan(t, tx), EventID: w.f.eventID, TicketIDs: w.a[0:3]})
		if got := overReleases(t, err); len(got) != 1 || got[0] != entry(w.relA, 2, 0) {
			t.Errorf("listed %v", got)
		}
	})
	t.Run("two releases over, both listed by ID", func(t *testing.T) {
		tx := testTx(t)
		w := newLimitWorld(t, tx)
		exec(t, tx, `UPDATE releases SET per_fan_limit = 1 WHERE release_id = $1`, w.relA)
		// 2 of a and 2 of b: the event's 4, each release's 1 passed.
		_, err := w.s.CreateHold(ctx, CreateHoldInput{UserID: w.fan(t, tx), EventID: w.f.eventID,
			TicketIDs: []int64{w.a[0], w.a[1], w.b[0], w.b[1]}})
		want := []string{entry(w.relA, 1, 0), entry(w.relB, 1, 0)} // relA was created first
		if got := overReleases(t, err); len(got) != 2 || got[0] != want[0] || got[1] != want[1] {
			t.Errorf("listed %v, want %v", got, want)
		}
	})
	t.Run("sold tickets count", func(t *testing.T) {
		tx := testTx(t)
		w := newLimitWorld(t, tx)
		fan := w.fan(t, tx)
		exec(t, tx, `UPDATE tickets SET ticket_status = 'sold', owner_id = $1, barcode = 'b' || ticket_id WHERE ticket_id = $2`, fan, w.a[0])
		_, err := w.s.CreateHold(ctx, CreateHoldInput{UserID: fan, EventID: w.f.eventID, TicketIDs: w.a[1:3]})
		if got := overReleases(t, err); len(got) != 1 || got[0] != entry(w.relA, 2, 1) {
			t.Errorf("listed %v", got)
		}
		if _, err := w.s.CreateHold(ctx, CreateHoldInput{UserID: fan, EventID: w.f.eventID, TicketIDs: w.a[1:2]}); err != nil {
			t.Errorf("1 sold + 1 held is the limit: %v", err)
		}
	})
	t.Run("another fan's purchase doesn't count", func(t *testing.T) {
		tx := testTx(t)
		w := newLimitWorld(t, tx)
		buyer := w.fan(t, tx)
		exec(t, tx, `UPDATE tickets SET ticket_status = 'sold', owner_id = $1, barcode = 'b' || ticket_id WHERE ticket_id = $2`, buyer, w.a[0])
		if _, err := w.s.CreateHold(ctx, CreateHoldInput{UserID: w.fan(t, tx), EventID: w.f.eventID, TicketIDs: w.a[1:3]}); err != nil {
			t.Errorf("up to a's limit after another fan bought in a: %v", err)
		}
	})
	t.Run("tickets owned in another release don't count", func(t *testing.T) {
		tx := testTx(t)
		w := newLimitWorld(t, tx)
		fan := w.fan(t, tx)
		exec(t, tx, `UPDATE tickets SET ticket_status = 'sold', owner_id = $1, barcode = 'b' || ticket_id WHERE ticket_id = ANY ($2)`, fan, w.c[0:2])
		_, err := w.s.CreateHold(ctx, CreateHoldInput{UserID: fan, EventID: w.f.eventID, TicketIDs: w.a[0:3]})
		if e, _ := apperr.As(err); e == nil || e.Code != "ticket_limit_exceeded" {
			t.Fatalf("2 owned + 3 is over the event's 4: err = %v", err)
		}
		exec(t, tx, `UPDATE tickets SET ticket_status = 'available', owner_id = NULL, barcode = NULL WHERE ticket_id = $1`, w.c[1])
		_, err = w.s.CreateHold(ctx, CreateHoldInput{UserID: fan, EventID: w.f.eventID, TicketIDs: w.a[0:3]})
		if got := overReleases(t, err); len(got) != 1 || got[0] != entry(w.relA, 2, 0) {
			t.Errorf("3 of a with 1 of c owned: listed %v, want a counted 0", got)
		}
		if _, err := w.s.CreateHold(ctx, CreateHoldInput{UserID: fan, EventID: w.f.eventID, TicketIDs: w.a[0:2]}); err != nil {
			t.Errorf("2 of a (its limit) with 1 of c owned: %v", err)
		}
	})
	t.Run("ticket_limit first (F3)", func(t *testing.T) {
		tx := testTx(t)
		w := newLimitWorld(t, tx)
		_, err := w.s.CreateHold(ctx, CreateHoldInput{UserID: w.fan(t, tx), EventID: w.f.eventID, TicketIDs: w.a})
		if e, _ := apperr.As(err); e == nil || e.Code != "ticket_limit_exceeded" {
			t.Errorf("5 of a, the event allows 4: err = %v, want ticket_limit_exceeded", err)
		}
	})
	t.Run("checked again under the lock", func(t *testing.T) {
		tx := testTx(t)
		w := newLimitWorld(t, tx)
		fan := w.fan(t, tx)
		// The fan buys one of a between the check before and the claim.
		w.s.setHooks(testHooks{beforeCreate: func() {
			exec(t, tx, `UPDATE tickets SET ticket_status = 'sold', owner_id = $1, barcode = 'b' || ticket_id WHERE ticket_id = $2`, fan, w.a[4])
		}})
		_, err := w.s.CreateHold(ctx, CreateHoldInput{UserID: fan, EventID: w.f.eventID, TicketIDs: w.a[0:2]})
		if got := overReleases(t, err); len(got) != 1 || got[0] != entry(w.relA, 2, 1) {
			t.Errorf("listed %v", got)
		}
	})
}

// The per-fan release limit in PATCH /holds (6.2, 6.8 L1).
func TestReleaseLimitOnUpdate(t *testing.T) {
	ctx := context.Background()
	hold := func(t *testing.T, tx pgx.Tx, w limitWorld, tickets ...int64) (int64, int64) {
		t.Helper()
		fan := w.fan(t, tx)
		h, err := w.s.CreateHold(ctx, CreateHoldInput{UserID: fan, EventID: w.f.eventID, TicketIDs: tickets})
		if err != nil {
			t.Fatal(err)
		}
		return fan, h.ID
	}
	t.Run("adding past the limit", func(t *testing.T) {
		tx := testTx(t)
		w := newLimitWorld(t, tx)
		fan, id := hold(t, tx, w, w.a[0])
		_, err := w.s.UpdateHold(ctx, UpdateHoldInput{UserID: fan, HoldID: id, Add: w.a[1:3]})
		if got := overReleases(t, err); len(got) != 1 || got[0] != entry(w.relA, 2, 1) {
			t.Errorf("listed %v", got)
		}
		if _, err := w.s.UpdateHold(ctx, UpdateHoldInput{UserID: fan, HoldID: id, Add: w.a[1:2]}); err != nil {
			t.Errorf("up to the limit: %v", err)
		}
	})
	t.Run("a swap keeping the hold's size into a limited release", func(t *testing.T) {
		tx := testTx(t)
		w := newLimitWorld(t, tx)
		fan, id := hold(t, tx, w, w.b[0], w.c[0])
		_, err := w.s.UpdateHold(ctx, UpdateHoldInput{UserID: fan, HoldID: id, Add: w.b[1:2], Remove: w.c[0:1]})
		if got := overReleases(t, err); len(got) != 1 || got[0] != entry(w.relB, 1, 1) {
			t.Errorf("listed %v", got)
		}
		// Swapping within b (one out, one in) doesn't grow it.
		if _, err := w.s.UpdateHold(ctx, UpdateHoldInput{UserID: fan, HoldID: id, Add: w.b[1:2], Remove: w.b[0:1]}); err != nil {
			t.Errorf("a swap within the release: %v", err)
		}
	})
	t.Run("a release over a lowered limit can shrink", func(t *testing.T) {
		tx := testTx(t)
		w := newLimitWorld(t, tx)
		// 3 of a held while it had no limit, then the limit lowered to 1:
		// the hold is 2 over, and stays (lowering keeps holds).
		exec(t, tx, `UPDATE releases SET per_fan_limit = NULL WHERE release_id = $1`, w.relA)
		fan, id := hold(t, tx, w, w.a[0], w.a[1], w.a[2])
		exec(t, tx, `UPDATE releases SET per_fan_limit = 1 WHERE release_id = $1`, w.relA)
		// a shrinks from 3 to 2, still over 1, while c grows (no limit):
		// allowed, since a release that only shrinks is never checked.
		if _, err := w.s.UpdateHold(ctx, UpdateHoldInput{UserID: fan, HoldID: id, Add: w.c[0:1], Remove: w.a[2:3]}); err != nil {
			t.Fatalf("a shrinking swap: %v", err)
		}
		// A swap within a (one out, one in: net 0) is allowed though a is
		// over its limit.
		if _, err := w.s.UpdateHold(ctx, UpdateHoldInput{UserID: fan, HoldID: id, Add: w.a[3:4], Remove: w.a[1:2]}); err != nil {
			t.Fatalf("a swap within a, over its limit: %v", err)
		}
		if _, err := w.s.UpdateHold(ctx, UpdateHoldInput{UserID: fan, HoldID: id, Add: w.a[1:2], Remove: w.a[3:4]}); err != nil {
			t.Fatalf("and back: %v", err)
		}
		// Adding to a is refused.
		_, err := w.s.UpdateHold(ctx, UpdateHoldInput{UserID: fan, HoldID: id, Add: w.a[3:4], Remove: w.c[0:1]})
		if got := overReleases(t, err); len(got) != 1 || got[0] != entry(w.relA, 1, 2) {
			t.Errorf("listed %v", got)
		}
		if _, err := w.s.UpdateHold(ctx, UpdateHoldInput{UserID: fan, HoldID: id, Remove: w.a[0:1]}); err != nil {
			t.Errorf("removing only: %v", err)
		}
	})
	t.Run("two releases over, both listed", func(t *testing.T) {
		tx := testTx(t)
		w := newLimitWorld(t, tx)
		fan, id := hold(t, tx, w, w.a[0], w.b[0])
		exec(t, tx, `UPDATE releases SET per_fan_limit = 1 WHERE release_id = $1`, w.relA)
		_, err := w.s.UpdateHold(ctx, UpdateHoldInput{UserID: fan, HoldID: id, Add: []int64{w.a[1], w.b[1]}})
		want := []string{entry(w.relA, 1, 1), entry(w.relB, 1, 1)}
		if got := overReleases(t, err); len(got) != 2 || got[0] != want[0] || got[1] != want[1] {
			t.Errorf("listed %v, want %v", got, want)
		}
	})
	t.Run("checked under the lock", func(t *testing.T) {
		tx := testTx(t)
		w := newLimitWorld(t, tx)
		fan, id := hold(t, tx, w, w.a[0])
		w.s.setHooks(testHooks{beforeLock: func() {
			exec(t, tx, `UPDATE tickets SET ticket_status = 'sold', owner_id = $1, barcode = 'b' || ticket_id WHERE ticket_id = $2`, fan, w.a[4])
		}})
		_, err := w.s.UpdateHold(ctx, UpdateHoldInput{UserID: fan, HoldID: id, Add: w.a[1:2]})
		if got := overReleases(t, err); len(got) != 1 || got[0] != entry(w.relA, 2, 2) {
			t.Errorf("listed %v", got)
		}
	})
}

// RACE: two PATCHes of one hold, each adding one ticket of a release with
// one place left: the hold's lock runs them one after the other, and the
// second counts the first's ticket. Exactly one fits.
func TestReleaseLimitConcurrentPatches(t *testing.T) {
	pool := testPool(t)
	f := committedFixture(t, pool, 6)
	s := newTestService(t, pool)
	rel := f.moveToRelease(t, pool, f.tickets[0:4], "public")
	exec(t, pool, `UPDATE releases SET per_fan_limit = 2 WHERE release_id = $1`, rel)
	fan := f.user(t, pool, "fan")
	ctx := context.Background()
	h, err := s.CreateHold(ctx, CreateHoldInput{UserID: fan, EventID: f.eventID, TicketIDs: f.tickets[0:1]})
	if err != nil {
		t.Fatal(err)
	}
	for round := range 5 {
		var wg sync.WaitGroup
		errs := make([]error, 2)
		start := make(chan struct{})
		for i := range errs {
			wg.Go(func() {
				<-start
				_, errs[i] = s.UpdateHold(ctx, UpdateHoldInput{UserID: fan, HoldID: h.ID, Add: f.tickets[1+i : 2+i]})
			})
		}
		close(start)
		wg.Wait()
		ok := 0
		for _, err := range errs {
			if err == nil {
				ok++
			} else if e, _ := apperr.As(err); e == nil || e.Code != "release_limit_reached" {
				t.Errorf("round %d: err = %v, want release_limit_reached", round, err)
			}
		}
		if held := heldBy(t, pool, h.ID); ok != 1 || len(held) != 2 {
			t.Fatalf("round %d: %d fitted, hold %v; want exactly one, 2 tickets", round, ok, held)
		}
		// Back to one ticket for the next round.
		var extra int64
		for _, id := range heldBy(t, pool, h.ID) {
			if id != f.tickets[0] {
				extra = id
			}
		}
		if _, err := s.UpdateHold(ctx, UpdateHoldInput{UserID: fan, HoldID: h.ID, Remove: []int64{extra}}); err != nil {
			t.Fatal(err)
		}
	}
}
