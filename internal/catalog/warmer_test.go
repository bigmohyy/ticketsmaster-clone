package catalog

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"
)

// fakeSchedule returns fixed upcoming sales, and records the range it was
// asked for.
type fakeSchedule struct {
	sales    []UpcomingSale
	err      error
	from, to time.Time
}

func (f *fakeSchedule) EventsOpeningSoon(_ context.Context, from, to time.Time) ([]UpcomingSale, error) {
	f.from, f.to = from, to
	return f.sales, f.err
}

// fakeRefresher records which layouts and events were refreshed; layouts
// in fail and events in failEvents return an error, layouts in fresh are
// still cached for long enough, and cancel (if set) is called on the first
// refresh, like a shutdown arriving mid-run.
type fakeRefresher struct {
	refreshed  []int64 // layouts reloaded
	events     []int64
	fail       map[int64]bool
	failEvents map[int64]bool
	fresh      map[int64]bool
	cancel     context.CancelFunc
}

func (f *fakeRefresher) WarmLayout(ctx context.Context, layoutID int64) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if f.fail[layoutID] {
		return false, errors.New("redis down")
	}
	if f.fresh[layoutID] {
		return false, nil
	}
	f.refreshed = append(f.refreshed, layoutID)
	return true, nil
}

func (f *fakeRefresher) RefreshEventSales(ctx context.Context, eventID int64) error {
	if f.cancel != nil {
		f.cancel()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if f.failEvents[eventID] {
		return errors.New("redis down")
	}
	f.events = append(f.events, eventID)
	return nil
}

func TestWarmUpcomingRefreshesEachLayoutOnce(t *testing.T) {
	// Events 1 and 2 share layout 10.
	schedule := &fakeSchedule{sales: []UpcomingSale{{1, 10}, {2, 10}, {3, 20}}}
	refresher := &fakeRefresher{}
	w := NewWarmer(schedule, refresher, func() time.Time { return now }, 15*time.Minute)

	result, err := w.WarmUpcoming(context.Background())
	if err != nil {
		t.Fatalf("WarmUpcoming: %v", err)
	}
	if result != (WarmResult{Events: 3, EventSales: 3, Layouts: 2, Failed: 0}) {
		t.Errorf("result = %+v", result)
	}
	if !slices.Equal(refresher.refreshed, []int64{10, 20}) {
		t.Errorf("layouts refreshed %v, want [10 20]", refresher.refreshed)
	}
	// Every event's sale setup, even when its layout was already done.
	if !slices.Equal(refresher.events, []int64{1, 2, 3}) {
		t.Errorf("event sales refreshed %v, want [1 2 3]", refresher.events)
	}
}

func TestWarmUpcomingLooksSlightlyBackAndAheadByLead(t *testing.T) {
	schedule := &fakeSchedule{}
	w := NewWarmer(schedule, &fakeRefresher{}, func() time.Time { return now }, 15*time.Minute)

	if _, err := w.WarmUpcoming(context.Background()); err != nil {
		t.Fatal(err)
	}
	if want := now.Add(-warmLookback); !schedule.from.Equal(want) {
		t.Errorf("from = %v, want %v", schedule.from, want)
	}
	if want := now.Add(15 * time.Minute); !schedule.to.Equal(want) {
		t.Errorf("to = %v, want %v", schedule.to, want)
	}
}

func TestWarmUpcomingContinuesPastAFailure(t *testing.T) {
	schedule := &fakeSchedule{sales: []UpcomingSale{{1, 10}, {2, 20}, {3, 30}}}
	refresher := &fakeRefresher{fail: map[int64]bool{20: true}, failEvents: map[int64]bool{1: true}}
	w := NewWarmer(schedule, refresher, func() time.Time { return now }, 15*time.Minute)

	result, err := w.WarmUpcoming(context.Background())
	if err != nil {
		t.Fatalf("failed refreshes should not fail the run: %v", err)
	}
	// Event 1's sale setup failed, but its layout (10) was still refreshed.
	if result != (WarmResult{Events: 3, EventSales: 2, Layouts: 2, Failed: 2}) {
		t.Errorf("result = %+v", result)
	}
}

func TestWarmUpcomingFailsWhenItCannotFindEvents(t *testing.T) {
	w := NewWarmer(&fakeSchedule{err: errors.New("db down")}, &fakeRefresher{}, func() time.Time { return now }, 15*time.Minute)

	if _, err := w.WarmUpcoming(context.Background()); err == nil {
		t.Error("want an error when the events can't be read")
	}
}

func TestWarmUpcomingSkipsLayoutsCachedForLongEnough(t *testing.T) {
	schedule := &fakeSchedule{sales: []UpcomingSale{{1, 10}, {2, 20}}}
	refresher := &fakeRefresher{fresh: map[int64]bool{10: true}}
	w := NewWarmer(schedule, refresher, func() time.Time { return now }, 15*time.Minute)

	result, err := w.WarmUpcoming(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if result != (WarmResult{Events: 2, EventSales: 2, Layouts: 1, LayoutsFresh: 1}) {
		t.Errorf("result = %+v", result)
	}
}

func TestWarmUpcomingFailsWhenEveryRefreshFails(t *testing.T) {
	schedule := &fakeSchedule{sales: []UpcomingSale{{1, 10}, {2, 20}}}
	refresher := &fakeRefresher{fail: map[int64]bool{10: true, 20: true}, failEvents: map[int64]bool{1: true, 2: true}}
	w := NewWarmer(schedule, refresher, func() time.Time { return now }, 15*time.Minute)

	result, err := w.WarmUpcoming(context.Background())
	if err == nil {
		t.Error("every refresh failed (Redis down?), want an error so the job logs it at ERROR")
	}
	if result.Failed != 4 {
		t.Errorf("Failed = %d, want 4", result.Failed)
	}
}

func TestWarmUpcomingStopsAtOnceOnShutdown(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	schedule := &fakeSchedule{sales: []UpcomingSale{{1, 10}, {2, 20}, {3, 30}}}
	refresher := &fakeRefresher{cancel: cancel} // shutdown arrives during the first refresh
	w := NewWarmer(schedule, refresher, func() time.Time { return now }, 15*time.Minute)

	result, err := w.WarmUpcoming(ctx)
	// context.Canceled, so the job logs "stopped by shutdown", not an error.
	if !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v, want context.Canceled", err)
	}
	if result.Failed != 0 || len(refresher.refreshed) != 0 {
		t.Errorf("result = %+v, refreshed %v; want it to stop without counting failures", result, refresher.refreshed)
	}
}
