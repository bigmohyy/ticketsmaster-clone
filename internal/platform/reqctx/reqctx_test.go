package reqctx

import (
	"context"
	"net/netip"
	"sync"
	"testing"
)

func TestUserIDRoundTrip(t *testing.T) {
	for name, ctx := range map[string]context.Context{
		"with a slot":    WithUserSlot(context.Background()),
		"without a slot": context.Background(),
	} {
		got, ok := UserID(WithUserID(ctx, 42))
		if !ok || got != 42 {
			t.Errorf("%s: UserID = %d, %v; want 42, true", name, got, ok)
		}
	}
}

func TestUserIDMissing(t *testing.T) {
	var nilCtx context.Context
	for name, ctx := range map[string]context.Context{
		"no slot":       context.Background(),
		"an empty slot": WithUserSlot(context.Background()),
		"nil context":   nilCtx,
	} {
		if id, ok := UserID(ctx); ok {
			t.Errorf("%s: UserID = %d, true; want false", name, id)
		}
	}
}

// The reason for the slot: a context made further in (as the session
// middleware's is) fills the slot, and the outer context, which never sees
// inner context values, reads the ID all the same.
func TestUserIDIsSeenFromTheOuterContext(t *testing.T) {
	outer := WithUserSlot(context.Background())
	inner, cancel := context.WithCancel(outer) // a derived context, as later middleware make
	defer cancel()

	if got := WithUserID(inner, 7); got != inner {
		t.Error("WithUserID made a new context although inner has a slot")
	}
	if id, ok := UserID(outer); !ok || id != 7 {
		t.Errorf("UserID(outer) = %d, %v; want 7, true", id, ok)
	}
}

// Without a slot, WithUserID adds a new one: the ID reaches the returned
// context only, never the one passed in.
func TestUserIDWithoutASlotStaysInside(t *testing.T) {
	outer := context.Background()
	inner := WithUserID(outer, 7)
	if _, ok := UserID(outer); ok {
		t.Error("the ID leaked into the context passed in")
	}
	if id, ok := UserID(inner); !ok || id != 7 {
		t.Errorf("UserID(inner) = %d, %v; want 7, true", id, ok)
	}
}

// Reads and a write at the same time: run with -race.
func TestUserIDConcurrentReads(t *testing.T) {
	ctx := WithUserSlot(context.Background())
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			for range 100 {
				if id, ok := UserID(ctx); ok && id != 9 {
					t.Errorf("UserID = %d, want 9 or none", id)
				}
			}
		})
	}
	WithUserID(ctx, 9)
	wg.Wait()
	if id, ok := UserID(ctx); !ok || id != 9 {
		t.Errorf("UserID = %d, %v; want 9, true", id, ok)
	}
}

func TestClientIPRoundTrip(t *testing.T) {
	want := netip.MustParseAddr("203.0.113.7")
	ctx := WithClientIP(context.Background(), want)

	got, ok := ClientIP(ctx)
	if !ok || got != want {
		t.Errorf("ClientIP = %v, %v; want %v, true", got, ok, want)
	}
}

func TestClientIPMissing(t *testing.T) {
	var nilCtx context.Context
	for name, ctx := range map[string]context.Context{
		"no value":    context.Background(),
		"nil context": nilCtx,
		"zero value":  WithClientIP(context.Background(), netip.Addr{}),
	} {
		if ip, ok := ClientIP(ctx); ok {
			t.Errorf("%s: ClientIP = %v, true; want false", name, ip)
		}
	}
}

func TestRequestIDRoundTrip(t *testing.T) {
	ctx := WithRequestID(context.Background(), "abc-123")

	if got := RequestID(ctx); got != "abc-123" {
		t.Errorf("RequestID = %q, want abc-123", got)
	}
}

func TestRequestIDMissingIsEmpty(t *testing.T) {
	if got := RequestID(context.Background()); got != "" {
		t.Errorf("RequestID = %q, want empty", got)
	}
}

func TestRequestIDNilContextIsEmpty(t *testing.T) {
	var ctx context.Context // nil: must not panic

	if got := RequestID(ctx); got != "" {
		t.Errorf("RequestID = %q, want empty", got)
	}
}

// otherKey has the same underlying type and value as our key, but is a
// different type, as another package's key would be.
type otherKey int

func TestRequestIDIgnoresOtherPackagesKeys(t *testing.T) {
	ctx := context.WithValue(context.Background(), otherKey(0), "not ours")

	if got := RequestID(ctx); got != "" {
		t.Errorf("RequestID = %q, want empty", got)
	}
}

// The slot is filled once: the same user again changes nothing, another
// user is a bug (it would swap the identity for the rest of the request).
func TestUserIDIsFilledOnce(t *testing.T) {
	ctx := WithUserID(WithUserSlot(context.Background()), 7)
	WithUserID(ctx, 7)
	if id, _ := UserID(ctx); id != 7 {
		t.Fatalf("UserID = %d after filling it again with 7", id)
	}
	defer func() {
		if recover() == nil {
			t.Error("filling the slot with another user didn't panic")
		}
		if id, _ := UserID(ctx); id != 7 {
			t.Errorf("UserID = %d after the refused fill, want 7", id)
		}
	}()
	WithUserID(ctx, 8)
}

// User IDs start at 1: filling the slot with 0 or a negative ID is a bug.
func TestUserIDMustBePositive(t *testing.T) {
	for _, id := range []int64{0, -1} {
		func() {
			defer func() {
				if recover() == nil {
					t.Errorf("WithUserID(%d) didn't panic", id)
				}
			}()
			WithUserID(WithUserSlot(context.Background()), id)
		}()
	}
}

// The outcome slot: what an inner layer records is read through the
// context the slot was created in; without a slot, setting does nothing.
func TestOutcomeSlot(t *testing.T) {
	ctx := WithOutcomeSlot(context.Background())
	inner := context.WithValue(ctx, ctxKey(99), "a derived context")
	SetErrorCode(inner, "tickets_unavailable")
	SetLimitRule(inner, "holds")
	if code, rule := Outcome(ctx); code != "tickets_unavailable" || rule != "holds" {
		t.Errorf("Outcome = %q, %q; want the inner layer's values", code, rule)
	}
	SetErrorCode(inner, "rate_limited")
	if code, _ := Outcome(ctx); code != "rate_limited" {
		t.Errorf("the last code set should win, got %q", code)
	}

	bare := context.Background()
	SetErrorCode(bare, "x")
	SetLimitRule(bare, "y")
	if code, rule := Outcome(bare); code != "" || rule != "" {
		t.Errorf("without a slot: %q, %q; want nothing", code, rule)
	}
}

// A second WithOutcomeSlot keeps the first slot (the tracing middleware
// creates it, the metrics middleware inside it asks again): both read what
// the handler set.
func TestOutcomeSlotCreatedOnce(t *testing.T) {
	outer := WithOutcomeSlot(context.Background())
	inner := WithOutcomeSlot(outer)
	if inner != outer {
		t.Error("a second WithOutcomeSlot made a new context")
	}
	SetErrorCode(inner, "hold_exists")
	if code, _ := Outcome(outer); code != "hold_exists" {
		t.Errorf("outer slot reads %q, want the inner layer's code", code)
	}
}
