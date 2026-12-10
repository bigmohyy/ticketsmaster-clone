package checkout

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/bigmohyy/ticketsmaster-clone/internal/db"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/apperr"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/ratelimit"
)

// endedHolds inserts n holds of the fan for the event that ended with
// status ("released", "expired", "converted") ago.
func endedHolds(t *testing.T, conn db.DBTX, userID, eventID int64, n int, status string, ago time.Duration) {
	t.Helper()
	for range n {
		exec(t, conn, `INSERT INTO holds (user_id, event_id, hold_status, expires_at, ended_at)
			VALUES ($1, $2, $3, now(), now() - $4 * interval '1 millisecond')`, userID, eventID, status, ago.Milliseconds())
	}
}

// wantRetryAfter fails unless e's Retry-After is within a second below want.
func wantRetryAfter(t *testing.T, e *apperr.Error, want time.Duration) {
	t.Helper()
	if e.RetryAfter > want || e.RetryAfter < want-time.Second {
		t.Errorf("Retry-After %s; want about %s", e.RetryAfter, want)
	}
}

// Anti-spinning (Step 4 design 4.5, step 4): 5 holds for the event that
// ended unpaid within the hour (released or expired) refuse a sixth, 429
// hold_limit, Retry-After when the oldest counted leaves the hour; paid
// holds, older ones and another event's don't count.
func TestCreateHoldSpinLimit(t *testing.T) {
	tx := testTx(t)
	ctx := context.Background()
	f := newFixture(t, tx, 2)
	other := newFixture(t, tx, 1)
	s := newTestService(t, tx)
	fan := f.user(t, tx, "spinner")
	post := func() error {
		t.Helper()
		_, err := s.CreateHold(ctx, CreateHoldInput{UserID: fan, EventID: f.eventID, TicketIDs: f.tickets[:1]})
		return err
	}

	// Through the API: 5 holds made and released, the sixth refused.
	for i := range 5 {
		h, err := s.CreateHold(ctx, CreateHoldInput{UserID: fan, EventID: f.eventID, TicketIDs: f.tickets[:1]})
		if err != nil {
			t.Fatalf("hold %d: %v", i+1, err)
		}
		if err := s.ReleaseHold(ctx, fan, h.ID); err != nil {
			t.Fatal(err)
		}
	}
	e := wantCode(t, post(), "hold_limit")
	if e.Kind != apperr.KindTooManyRequests {
		t.Errorf("kind %v; want 429", e.Kind)
	}
	wantRetryAfter(t, e, time.Hour)

	// The other limits' inputs: another fan, another event, are free.
	other2 := f.user(t, tx, "other")
	if _, err := s.CreateHold(ctx, CreateHoldInput{UserID: other2, EventID: f.eventID, TicketIDs: f.tickets[1:]}); err != nil {
		t.Errorf("another fan: %v; want a hold", err)
	}
	if _, err := s.CreateHold(ctx, CreateHoldInput{UserID: fan, EventID: other.eventID, TicketIDs: other.tickets}); err != nil {
		t.Errorf("another event: %v; want a hold", err)
	}

	// The window, the five spread over the hour (the third review of build
	// step 7, 2026-12-10: all at one time, the oldest, the newest and the
	// limit-th most recent looked the same): ended 10, 20, 30, 40 and 50
	// minutes ago, one more may start in 10, when the oldest leaves the hour.
	exec(t, tx, `UPDATE holds h SET ended_at = now() - r.n * interval '10 minutes'
		FROM (SELECT hold_id, row_number() OVER (ORDER BY hold_id) AS n FROM holds WHERE user_id = $1 AND event_id = $2) r
		WHERE h.hold_id = r.hold_id`, fan, f.eventID)
	wantRetryAfter(t, wantCode(t, post(), "hold_limit"), 10*time.Minute)
	// A sixth, 5 minutes ago: the five most recent are 5 to 40 minutes old,
	// so the wait is 20 minutes (the oldest would say 10, the newest 55).
	endedHolds(t, tx, fan, f.eventID, 1, "expired", 5*time.Minute)
	wantRetryAfter(t, wantCode(t, post(), "hold_limit"), 20*time.Minute)
	// The 40 and 50 minute ones out of the hour: 4 left, a hold may start.
	exec(t, tx, `UPDATE holds SET ended_at = now() - interval '61 minutes' WHERE user_id = $1 AND event_id = $2 AND ended_at < now() - interval '35 minutes'`, fan, f.eventID)
	if err := post(); err != nil {
		t.Errorf("4 left in the hour: %v; want a hold", err)
	}
}

// Paid holds never count; a sixth ended unpaid hold does.
func TestSpinLimitCountsOnlyUnpaidHolds(t *testing.T) {
	tx := testTx(t)
	f := newFixture(t, tx, 1)
	s := newTestService(t, tx)
	fan := f.user(t, tx, "fan")
	endedHolds(t, tx, fan, f.eventID, 4, "released", time.Minute)
	endedHolds(t, tx, fan, f.eventID, 3, "converted", time.Minute)
	endedHolds(t, tx, fan, f.eventID, 2, "expired", 2*time.Hour)
	h, err := s.CreateHold(context.Background(), CreateHoldInput{UserID: fan, EventID: f.eventID, TicketIDs: f.tickets})
	if err != nil {
		t.Fatalf("4 unpaid, 3 paid, 2 too old: %v; want a hold", err)
	}
	if err := s.ReleaseHold(context.Background(), fan, h.ID); err != nil {
		t.Fatal(err)
	}
	_, err = s.CreateHold(context.Background(), CreateHoldInput{UserID: fan, EventID: f.eventID, TicketIDs: f.tickets})
	wantCode(t, err, "hold_limit")
}

// The fan's stale hold is expired before the count, so it counts (the
// owner's reminder, 2026-12-03): 4 ended + the stale one → refused. And an
// active hold still running answers hold_exists first (step 3 before 4).
func TestSpinLimitAfterTheStaleHold(t *testing.T) {
	tx := testTx(t)
	ctx := context.Background()
	f := newFixture(t, tx, 2)
	s := newTestService(t, tx)
	fan := f.user(t, tx, "fan")
	endedHolds(t, tx, fan, f.eventID, 4, "released", time.Minute)
	stale := rawHold(t, tx, fan, f.eventID, -time.Second, f.tickets[0])
	_, err := s.CreateHold(ctx, CreateHoldInput{UserID: fan, EventID: f.eventID, TicketIDs: f.tickets[1:]})
	wantCode(t, err, "hold_limit")
	if st, _ := holdStatus(t, tx, stale); st != statusExpired {
		t.Errorf("the stale hold is %s; want expired (then counted)", st)
	}

	fan2 := f.user(t, tx, "fan2")
	endedHolds(t, tx, fan2, f.eventID, 5, "released", time.Minute)
	running := rawHold(t, tx, fan2, f.eventID, time.Hour, f.tickets[0])
	_, err = s.CreateHold(ctx, CreateHoldInput{UserID: fan2, EventID: f.eventID, TicketIDs: f.tickets[1:]})
	if e := wantCode(t, err, "hold_exists"); e.Details["hold_id"] != running {
		t.Errorf("hold_exists names %v; want %d", e.Details["hold_id"], running)
	}
	// A change to the running hold is never refused for it: the same hold.
	if _, err := s.UpdateHold(ctx, UpdateHoldInput{UserID: fan2, HoldID: running, Add: f.tickets[1:]}); err != nil {
		t.Errorf("PATCH with 5 ended holds: %v; want 200", err)
	}
}

// presaleSetup is a fixture of 3 tickets: the first two in a presale
// release (code SECRET), the third in a public one; and a service whose
// presale lockout store the test can read.
func presaleSetup(t *testing.T) (f fixture, s *Service, store ratelimit.Lockout, conn db.DBTX, presale int64) {
	t.Helper()
	tx := testTx(t)
	f = newFixture(t, tx, 3)
	presale = f.moveToRelease(t, tx, f.tickets[:2], "presale:SECRET")
	store = newPresaleStore()
	s, err := NewService(NewRepository(tx), nil, nil, store, testPolicy)
	if err != nil {
		t.Fatal(err)
	}
	return f, s, store, tx, presale
}

// presaleCount is the lockout's count for the fan, event and presale
// release.
func presaleCount(t *testing.T, store ratelimit.Lockout, s *Service, userID, eventID, releaseID int64) int {
	t.Helper()
	a, err := store.Peek(context.Background(), s.presaleRule, itoa(userID)+":"+itoa(eventID)+":"+itoa(releaseID))
	if err != nil {
		t.Fatal(err)
	}
	return a.Count
}

// The presale lockout (Step 4 design 4.1, 7A): 5 wrong codes per fan,
// event and presale release within 15 minutes; the fifth already answers
// 429 presale_code_locked, Retry-After the window's end; then even the
// right code, and no code, are refused. Another fan is not.
func TestPresaleLockout(t *testing.T) {
	f, s, store, conn, presale := presaleSetup(t)
	ctx := context.Background()
	fan := f.user(t, conn, "guesser")
	post := func(userID int64, code string) error {
		t.Helper()
		_, err := s.CreateHold(ctx, CreateHoldInput{UserID: userID, EventID: f.eventID, TicketIDs: f.tickets[:1], PresaleCode: code})
		return err
	}
	for i := range 4 {
		wantCode(t, post(fan, "GUESS"+itoa(int64(i))), "wrong_presale_code")
	}
	e := wantCode(t, post(fan, "GUESS4"), "presale_code_locked")
	if e.Kind != apperr.KindTooManyRequests {
		t.Errorf("kind %v; want 429", e.Kind)
	}
	wantRetryAfter(t, e, 15*time.Minute)
	wantCode(t, post(fan, "secret"), "presale_code_locked")
	wantCode(t, post(fan, ""), "presale_code_locked")
	wantCode(t, post(fan, "   "), "presale_code_locked")
	if n := presaleCount(t, store, s, fan, f.eventID, presale); n != 6 {
		t.Errorf("count %d; want 6 (5 wrong, the right one while locked; no code never counts)", n)
	}

	// Another fan has a count of their own.
	if err := post(f.user(t, conn, "fan"), " Secret "); err != nil {
		t.Errorf("another fan with the right code: %v; want a hold", err)
	}
}

// A right code resets the release's count, like a right password (decided
// 2026-12-10, after review); no code isn't counted (403
// presale_code_required); a code sent for tickets whose release has a
// public window open is ignored; PATCH counts in the same place as POST.
func TestPresaleLockoutResetsOnARightCode(t *testing.T) {
	f, s, store, conn, presale := presaleSetup(t)
	ctx := context.Background()
	fan := f.user(t, conn, "fan")
	post := func(tickets []int64, code string) (Hold, error) {
		t.Helper()
		return s.CreateHold(ctx, CreateHoldInput{UserID: fan, EventID: f.eventID, TicketIDs: tickets, PresaleCode: code})
	}
	count := func() int { t.Helper(); return presaleCount(t, store, s, fan, f.eventID, presale) }

	for range 3 {
		_, err := post(f.tickets[:1], "WRONG")
		wantCode(t, err, "wrong_presale_code")
	}
	_, err := post(f.tickets[:1], "")
	wantCode(t, err, "presale_code_required")
	if n := count(); n != 3 {
		t.Errorf("after 3 wrong and none: count %d; want 3", n)
	}
	h, err := post(f.tickets[:1], "SECRET")
	if err != nil {
		t.Fatal(err)
	}
	if n := count(); n != 0 {
		t.Errorf("after a right code: count %d; want 0 (reset)", n)
	}
	if err := s.ReleaseHold(ctx, fan, h.ID); err != nil {
		t.Fatal(err)
	}
	if h, err = post(f.tickets[2:], "WRONG"); err != nil { // the public release: ignored
		t.Fatalf("a code with a public ticket: %v; want a hold", err)
	}
	if n := count(); n != 0 {
		t.Errorf("a code sent for a public ticket: count %d; want 0, not counted", n)
	}
	for i := range 5 {
		_, err = s.UpdateHold(ctx, UpdateHoldInput{UserID: fan, HoldID: h.ID, Add: f.tickets[:1], PresaleCode: "WRONG"})
		if i < 4 {
			wantCode(t, err, "wrong_presale_code")
		} else {
			wantCode(t, err, "presale_code_locked")
		}
	}
	_, err = s.UpdateHold(ctx, UpdateHoldInput{UserID: fan, HoldID: h.ID, Add: f.tickets[:1], PresaleCode: "SECRET"})
	wantCode(t, err, "presale_code_locked")
}

// 4 wrong codes, then two requests with the right code at once: the fan is
// not locked afterwards (the review's case, 2026-12-10). The store holds
// both attempts until both are counted (5 and 6), so the race happens
// every time: the 6th is refused as locked, and the right code then resets
// the count. With an attempt given back instead of a reset, the count
// would stay at 5, the limit: the fan locked by their own right codes.
// Committed, on the pool, so the two run at once.
func TestPresaleRightCodesAtOnceLeaveNoLock(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	f := committedFixture(t, pool, 2)
	presale := f.moveToRelease(t, pool, f.tickets, "presale:SECRET")
	store := &meetingLockout{Lockout: newPresaleStore()}
	s, err := NewService(NewRepository(pool), nil, nil, store, testPolicy)
	if err != nil {
		t.Fatal(err)
	}
	fan := f.user(t, pool, "fan")
	for range 4 {
		_, err := s.CreateHold(ctx, CreateHoldInput{UserID: fan, EventID: f.eventID, TicketIDs: f.tickets[:1], PresaleCode: "WRONG"})
		wantCode(t, err, "wrong_presale_code")
	}
	store.meet(2)
	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i := range 2 {
		wg.Go(func() {
			// Different tickets, so neither waits on the other's claim.
			_, errs[i] = s.CreateHold(ctx, CreateHoldInput{UserID: fan, EventID: f.eventID, TicketIDs: f.tickets[i : i+1], PresaleCode: "SECRET"})
		})
	}
	wg.Wait()
	locked := 0
	for _, err := range errs {
		if e, ok := apperr.As(err); ok && e.Code == "presale_code_locked" {
			locked++
		}
	}
	if locked != 1 {
		t.Errorf("the two right codes: %v; want one refused as locked (the race happened)", errs)
	}
	a, err := store.Peek(ctx, s.presaleRule, itoa(fan)+":"+itoa(f.eventID)+":"+itoa(presale))
	if err != nil {
		t.Fatal(err)
	}
	if a.Exhausted(s.presaleRule) {
		t.Errorf("count %d after the right codes; want the fan not locked", a.Count)
	}
}

// meetingLockout is a lockout store that, once meet(n) is called, holds
// each Attempt after counting it until n of them are counted (at most 5 s),
// so n requests all count before any compares.
type meetingLockout struct {
	ratelimit.Lockout
	mu      sync.Mutex
	waiting int
	all     chan struct{}
}

func (l *meetingLockout) meet(n int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.waiting, l.all = n, make(chan struct{})
}

func (l *meetingLockout) Attempt(ctx context.Context, rule ratelimit.LockoutRule, key string) (ratelimit.Attempt, error) {
	a, err := l.Lockout.Attempt(ctx, rule, key)
	l.mu.Lock()
	all := l.all
	if all != nil {
		l.waiting--
		if l.waiting == 0 {
			close(all)
			l.all = nil
		}
	}
	l.mu.Unlock()
	if all != nil {
		select {
		case <-all:
		case <-time.After(5 * time.Second):
		}
	}
	return a, err
}

// Two presales with different codes (decided 2026-12-10, after review):
// each has its own count. A code matching some of the request's presale
// releases but not all answers 403 wrong_presale_code naming the releases
// it failed for, and counts nothing; one matching none counts for each.
// Knowing one presale's code can't wipe the guesses at the other's: its
// reset touches only its own release. Tickets of the other presale are
// added with PATCH and that presale's code.
func TestPresaleLockoutPerRelease(t *testing.T) {
	tx := testTx(t)
	ctx := context.Background()
	f := newFixture(t, tx, 3)
	vip := f.moveToRelease(t, tx, f.tickets[:1], "presale:SECRET")
	fanClub := f.moveToRelease(t, tx, f.tickets[1:2], "presale:OTHER")
	store := newPresaleStore()
	s, err := NewService(NewRepository(tx), nil, nil, store, testPolicy)
	if err != nil {
		t.Fatal(err)
	}
	fan := f.user(t, tx, "fan")
	counts := func() [2]int {
		t.Helper()
		return [2]int{presaleCount(t, store, s, fan, f.eventID, vip), presaleCount(t, store, s, fan, f.eventID, fanClub)}
	}
	both := f.tickets[:2]
	post := func(tickets []int64, code string) (Hold, error) {
		t.Helper()
		return s.CreateHold(ctx, CreateHoldInput{UserID: fan, EventID: f.eventID, TicketIDs: tickets, PresaleCode: code})
	}

	_, err = post(both, "SECRET")
	e := wantCode(t, err, "wrong_presale_code")
	if ids, _ := e.Details["release_ids"].([]int64); len(ids) != 1 || ids[0] != fanClub {
		t.Errorf("details %v; want release_ids [%d], the one it failed for", e.Details, fanClub)
	}
	if c := counts(); c != [2]int{0, 0} {
		t.Errorf("a code matching one of two: counts %v; want none counted", c)
	}
	_, err = post(both, "NOPE")
	if e := wantCode(t, err, "wrong_presale_code"); e.Details != nil {
		t.Errorf("a code matching none: details %v; want none", e.Details)
	}
	if c := counts(); c != [2]int{1, 1} {
		t.Errorf("a code matching none: counts %v; want one each", c)
	}

	// Guesses at the fan club's code, then the VIP code: only VIP's count
	// is reset.
	for range 3 {
		_, err := post(f.tickets[1:2], "GUESS")
		wantCode(t, err, "wrong_presale_code")
	}
	h, err := post(f.tickets[:1], "SECRET")
	if err != nil {
		t.Fatal(err)
	}
	if c := counts(); c != [2]int{0, 4} {
		t.Errorf("after the VIP code: counts %v; want [0 4]: the fan club's guesses kept", c)
	}
	// The fan club's tickets are added with its own code.
	if _, err := s.UpdateHold(ctx, UpdateHoldInput{UserID: fan, HoldID: h.ID, Add: f.tickets[1:2], PresaleCode: "other"}); err != nil {
		t.Errorf("PATCH adding the fan club's ticket with its code: %v; want 200", err)
	}
	if c := counts(); c != [2]int{0, 0} {
		t.Errorf("after the fan club's code: counts %v; want [0 0]", c)
	}

	// The fan club locked: a request with both presales answers 429, and
	// its attempt on VIP is given back (nothing was compared).
	if err := s.ReleaseHold(ctx, fan, h.ID); err != nil {
		t.Fatal(err)
	}
	for range 5 {
		_, _ = post(f.tickets[1:2], "GUESS")
	}
	_, err = post(both, "SECRET")
	wantCode(t, err, "presale_code_locked")
	if c := counts(); c[0] != 0 {
		t.Errorf("VIP's count after a request refused for the fan club's lock: %d; want 0", c[0])
	}
}

// The transaction compares the code again but never counts it (decided
// 2026-12-04): a code changed by the organizer between the check and the
// transaction answers 403 wrong_presale_code, and the count stays 0 (the
// check before had the right code, reset).
func TestPresaleCodeRecheckIsNotCounted(t *testing.T) {
	f, s, store, conn, presale := presaleSetup(t)
	ctx := context.Background()
	fan := f.user(t, conn, "fan")
	s.setHooks(testHooks{beforeCreate: func() {
		exec(t, conn, `UPDATE release_windows SET presale_code = 'CHANGED' WHERE presale_code = 'SECRET'
			AND release_id IN (SELECT release_id FROM releases WHERE event_id = $1)`, f.eventID)
	}})
	_, err := s.CreateHold(ctx, CreateHoldInput{UserID: fan, EventID: f.eventID, TicketIDs: f.tickets[:1], PresaleCode: "SECRET"})
	wantCode(t, err, "wrong_presale_code")
	if n := presaleCount(t, store, s, fan, f.eventID, presale); n != 0 {
		t.Errorf("count %d; want 0: the transaction's comparison is never counted", n)
	}
}

// The lockout's store failing fails the request (500, not an apperr), with
// a code or without: a lockout silently skipped protects nothing.
func TestPresaleLockoutFailsClosed(t *testing.T) {
	tx := testTx(t)
	f := newFixture(t, tx, 1)
	f.moveToRelease(t, tx, f.tickets, "presale:SECRET")
	down := errors.New("limits store down")
	s, err := NewService(NewRepository(tx), nil, nil, failingLockout{down}, testPolicy)
	if err != nil {
		t.Fatal(err)
	}
	fan := f.user(t, tx, "fan")
	for _, code := range []string{"SECRET", "WRONG", ""} {
		_, err := s.CreateHold(context.Background(), CreateHoldInput{UserID: fan, EventID: f.eventID, TicketIDs: f.tickets, PresaleCode: code})
		if !errors.Is(err, down) {
			t.Errorf("code %q with the store down: %v; want its error", code, err)
		}
		if _, ok := apperr.As(err); ok {
			t.Errorf("code %q: an apperr (%v); want a 500", code, err)
		}
	}
}

// A store failing on the second presale release's count fails the request
// (500) after giving back the first release's attempt, already counted:
// the fan isn't charged for a request that compared nothing (the third
// review of build step 7, 2026-12-10). The second's count, never counted
// by the request, is left alone: it starts at one earlier failure and
// stays there (the fourth review's M11: a refund of it would show).
func TestPresaleStoreFailureRefundsTheCountedKeys(t *testing.T) {
	tx := testTx(t)
	ctx := context.Background()
	f := newFixture(t, tx, 2)
	vip := f.moveToRelease(t, tx, f.tickets[:1], "presale:SECRET")
	fanClub := f.moveToRelease(t, tx, f.tickets[1:], "presale:OTHER")
	down := errors.New("limits store down")
	store := &flakyLockout{Lockout: newPresaleStore(), err: down}
	s, err := NewService(NewRepository(tx), nil, nil, store, testPolicy)
	if err != nil {
		t.Fatal(err)
	}
	fan := f.user(t, tx, "fan")
	for _, ticket := range f.tickets {
		_, err = s.CreateHold(ctx, CreateHoldInput{UserID: fan, EventID: f.eventID, TicketIDs: []int64{ticket}, PresaleCode: "WRONG"})
		wantCode(t, err, "wrong_presale_code")
	}

	store.failAttempt = itoa(fan) + ":" + itoa(f.eventID) + ":" + itoa(fanClub)
	_, err = s.CreateHold(ctx, CreateHoldInput{UserID: fan, EventID: f.eventID, TicketIDs: f.tickets, PresaleCode: "WRONG"})
	if _, ok := apperr.As(err); ok || !errors.Is(err, down) {
		t.Fatalf("the second key failing: %v; want the store's error, a 500", err)
	}
	if n := presaleCount(t, store, s, fan, f.eventID, vip); n != 1 {
		t.Errorf("VIP's count after the request failed on the fan club's: %d; want 1, its attempt given back", n)
	}
	if n := presaleCount(t, store, s, fan, f.eventID, fanClub); n != 1 {
		t.Errorf("the fan club's count, its attempt failed: %d; want 1, unchanged", n)
	}
}

// One refund failing doesn't stop the others (the fourth review's M12):
// three presales, the store failing on the third's count and on the
// first's refund → the second's attempt is still given back; the first
// keeps it (logged).
func TestPresaleRefundFailureRefundsTheOthers(t *testing.T) {
	tx := testTx(t)
	ctx := context.Background()
	f := newFixture(t, tx, 3)
	first := f.moveToRelease(t, tx, f.tickets[:1], "presale:FIRST")
	second := f.moveToRelease(t, tx, f.tickets[1:2], "presale:SECOND")
	third := f.moveToRelease(t, tx, f.tickets[2:], "presale:THIRD")
	down := errors.New("limits store down")
	store := &flakyLockout{Lockout: newPresaleStore(), err: down}
	s, err := NewService(NewRepository(tx), nil, nil, store, testPolicy)
	if err != nil {
		t.Fatal(err)
	}
	fan := f.user(t, tx, "fan")
	key := func(release int64) string { return itoa(fan) + ":" + itoa(f.eventID) + ":" + itoa(release) }
	store.failAttempt, store.failRefund = key(third), key(first)
	_, err = s.CreateHold(ctx, CreateHoldInput{UserID: fan, EventID: f.eventID, TicketIDs: f.tickets, PresaleCode: "WRONG"})
	if !errors.Is(err, down) {
		t.Fatalf("CreateHold: %v; want the store's error", err)
	}
	if n := presaleCount(t, store, s, fan, f.eventID, second); n != 0 {
		t.Errorf("the second's count: %d; want 0, given back despite the first's refund failing", n)
	}
	if n := presaleCount(t, store, s, fan, f.eventID, first); n != 1 {
		t.Errorf("the first's count: %d; want 1, its refund failed", n)
	}
}

// A right code whose reset fails gives its attempt back instead (the third
// review of build step 7, 2026-12-10): 2 wrong, then the right code with
// the reset failing → the hold is made and the count stays 2, never 3.
func TestPresaleResetFailureGivesTheAttemptBack(t *testing.T) {
	tx := testTx(t)
	ctx := context.Background()
	f := newFixture(t, tx, 1)
	presale := f.moveToRelease(t, tx, f.tickets, "presale:SECRET")
	store := &flakyLockout{Lockout: newPresaleStore(), err: errors.New("reset failed"), failReset: true}
	s, err := NewService(NewRepository(tx), nil, nil, store, testPolicy)
	if err != nil {
		t.Fatal(err)
	}
	fan := f.user(t, tx, "fan")
	for range 2 {
		_, err := s.CreateHold(ctx, CreateHoldInput{UserID: fan, EventID: f.eventID, TicketIDs: f.tickets, PresaleCode: "WRONG"})
		wantCode(t, err, "wrong_presale_code")
	}
	if _, err := s.CreateHold(ctx, CreateHoldInput{UserID: fan, EventID: f.eventID, TicketIDs: f.tickets, PresaleCode: "SECRET"}); err != nil {
		t.Fatalf("the right code with the reset failing: %v; want a hold", err)
	}
	if n := presaleCount(t, store, s, fan, f.eventID, presale); n != 2 {
		t.Errorf("count %d after the right code with a failed reset; want 2: its attempt given back", n)
	}
}

// flakyLockout is a lockout store whose Attempt fails for one key
// (failAttempt), whose Refund fails for one key (failRefund), and whose
// Reset fails when failReset is set, with err.
type flakyLockout struct {
	ratelimit.Lockout
	err         error
	failAttempt string
	failRefund  string
	failReset   bool
}

func (l *flakyLockout) Refund(ctx context.Context, rule ratelimit.LockoutRule, key string) error {
	if key == l.failRefund {
		return l.err
	}
	return l.Lockout.Refund(ctx, rule, key)
}

func (l *flakyLockout) Attempt(ctx context.Context, rule ratelimit.LockoutRule, key string) (ratelimit.Attempt, error) {
	if key == l.failAttempt {
		return ratelimit.Attempt{}, l.err
	}
	return l.Lockout.Attempt(ctx, rule, key)
}

func (l *flakyLockout) Reset(ctx context.Context, rule ratelimit.LockoutRule, key string) error {
	if l.failReset {
		return l.err
	}
	return l.Lockout.Reset(ctx, rule, key)
}

// failingLockout is a lockout store whose every call fails.
type failingLockout struct{ err error }

func (l failingLockout) Attempt(context.Context, ratelimit.LockoutRule, string) (ratelimit.Attempt, error) {
	return ratelimit.Attempt{}, l.err
}

func (l failingLockout) Peek(context.Context, ratelimit.LockoutRule, string) (ratelimit.Attempt, error) {
	return ratelimit.Attempt{}, l.err
}

func (l failingLockout) Refund(context.Context, ratelimit.LockoutRule, string) error { return l.err }
func (l failingLockout) Reset(context.Context, ratelimit.LockoutRule, string) error  { return l.err }
