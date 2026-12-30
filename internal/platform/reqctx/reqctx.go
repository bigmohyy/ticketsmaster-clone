// Package reqctx stores and reads values attached to a single request's
// context, such as its request ID, the client's IP address and the
// logged-in user.
//
// It is a neutral package that imports nothing of ours, so that both the
// HTTP middleware (which sets these values) and the logger (which reads
// them) can use it without importing each other.
package reqctx

import (
	"context"
	"net/netip"
	"sync"
	"sync/atomic"
)

// ctxKey is unexported, so no other package can create a key that clashes
// with ours, even if it uses the same underlying value.
type ctxKey int

const (
	requestIDKey ctxKey = iota
	clientIPKey
	userSlotKey
	outcomeSlotKey
)

// WithRequestID returns a copy of ctx that carries the given request ID.
func WithRequestID(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, requestIDKey, id)
}

// RequestID returns the request ID stored in ctx, or "" if there is none
// (for example in a background job, or before the middleware has run).
func RequestID(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	id, _ := ctx.Value(requestIDKey).(string)
	return id
}

// WithClientIP returns a copy of ctx that carries the client's IP address.
func WithClientIP(ctx context.Context, ip netip.Addr) context.Context {
	return context.WithValue(ctx, clientIPKey, ip)
}

// ClientIP returns the client's IP address stored in ctx. ok is false if
// there is none (outside a request, or before the RealIP middleware ran).
func ClientIP(ctx context.Context) (ip netip.Addr, ok bool) {
	if ctx == nil {
		return netip.Addr{}, false
	}
	ip, ok = ctx.Value(clientIPKey).(netip.Addr)
	return ip, ok && ip.IsValid()
}

// userSlot holds the logged-in user's ID for one request; 0 means none
// (user IDs start at 1). It is a pointer in the context, so a value stored
// by an inner middleware is seen through every context derived from the
// one that holds the slot, outer ones included. Atomic, because a request
// may read it from more than one goroutine.
type userSlot struct{ id atomic.Int64 }

// WithUserSlot returns a copy of ctx with an empty user slot, for
// WithUserID to fill later.
//
// Why a slot: context values only flow inward. The access log line is
// written by a middleware outside the one that finds the session, after
// the inner handlers return, so it would never see a value the session
// middleware adds with context.WithValue. Created by that outer middleware
// before it calls the next handler, the slot is shared: the session
// middleware fills it, and the access line reads it.
func WithUserSlot(ctx context.Context) context.Context {
	return context.WithValue(ctx, userSlotKey, &userSlot{})
}

// WithUserID records id as the request's logged-in user and returns the
// context to pass on. Only the session middleware calls it, once per
// request. If ctx has a user slot (see WithUserSlot), the slot is filled
// and ctx itself is returned; otherwise a copy of ctx with a new, filled
// slot is. User IDs start at 1: an id of 0 or less is a bug, and panics
// (0 would silently read as "not logged in", and a negative one would make
// a later real fill panic for the wrong reason).
//
// The slot is filled once only. The slot is shared by the whole request, so
// a second fill would change the identity that RequireUser, the per-user
// limit and the log line see, for everything that runs after it. Filling it
// with a different user is a bug, so it panics (Recover turns that into a
// 500); filling it again with the same user does nothing.
func WithUserID(ctx context.Context, id int64) context.Context {
	if id <= 0 {
		panic("reqctx: user IDs start at 1")
	}
	if slot, ok := ctx.Value(userSlotKey).(*userSlot); ok {
		if !slot.id.CompareAndSwap(0, id) && slot.id.Load() != id {
			panic("reqctx: the request's user is already set to another user")
		}
		return ctx
	}
	slot := &userSlot{}
	slot.id.Store(id)
	return context.WithValue(ctx, userSlotKey, slot)
}

// UserID returns the logged-in user's ID stored in ctx. ok is false if the
// request isn't logged in, or ctx has no user slot (outside a request).
func UserID(ctx context.Context) (id int64, ok bool) {
	if ctx == nil {
		return 0, false
	}
	slot, found := ctx.Value(userSlotKey).(*userSlot)
	if !found {
		return 0, false
	}
	id = slot.id.Load()
	if id <= 0 {
		return 0, false
	}
	return id, true
}

// outcomeSlot holds how a request was refused, for the metrics middleware
// that created it (Phase 2 step 3, build step 3b): the API error code it
// was answered with, and the rate limit rule that refused it. A pointer in
// the context, like userSlot, so the handler's or an inner middleware's
// value is seen by the outer middleware that reads it after the answer.
type outcomeSlot struct {
	mu       sync.Mutex
	code     string
	rule     string
	expected bool
}

// WithOutcomeSlot returns a copy of ctx with an empty outcome slot, which
// SetErrorCode and SetLimitRule fill and Outcome reads, or ctx itself when
// it has one already: the tracing middleware creates it, else the metrics
// middleware, else LogRequests, before every layer that fills it, and all
// of them read the same one.
func WithOutcomeSlot(ctx context.Context) context.Context {
	if _, ok := ctx.Value(outcomeSlotKey).(*outcomeSlot); ok {
		return ctx
	}
	return context.WithValue(ctx, outcomeSlotKey, &outcomeSlot{})
}

// SetErrorCode records the API error code the request was answered with
// (httpx's error writers call it). Without a slot it does nothing; the
// last code set wins.
func SetErrorCode(ctx context.Context, code string) {
	if slot, ok := ctx.Value(outcomeSlotKey).(*outcomeSlot); ok {
		slot.mu.Lock()
		slot.code = code
		slot.mu.Unlock()
	}
}

// SetLimitRule records the name of the rate limit rule that refused the
// request (httpx's limits call it). Without a slot it does nothing.
func SetLimitRule(ctx context.Context, rule string) {
	if slot, ok := ctx.Value(outcomeSlotKey).(*outcomeSlot); ok {
		slot.mu.Lock()
		slot.rule = rule
		slot.mu.Unlock()
	}
}

// SetExpectedOutage records that the request's 503 is an answer the
// program gives by design while a dependency is down (apperr's
// ExpectedOutage, /readyz's 503), so LogRequests logs it at WARN, not
// ERROR. Without a slot it does nothing.
func SetExpectedOutage(ctx context.Context) {
	if slot, ok := ctx.Value(outcomeSlotKey).(*outcomeSlot); ok {
		slot.mu.Lock()
		slot.expected = true
		slot.mu.Unlock()
	}
}

// ExpectedOutage reports whether SetExpectedOutage was called for the
// request (false without a slot).
func ExpectedOutage(ctx context.Context) bool {
	slot, ok := ctx.Value(outcomeSlotKey).(*outcomeSlot)
	if !ok {
		return false
	}
	slot.mu.Lock()
	defer slot.mu.Unlock()
	return slot.expected
}

// Outcome returns the error code and the refusing rule recorded for the
// request ("" for each when none was, or without a slot).
func Outcome(ctx context.Context) (code, rule string) {
	slot, ok := ctx.Value(outcomeSlotKey).(*outcomeSlot)
	if !ok {
		return "", ""
	}
	slot.mu.Lock()
	defer slot.mu.Unlock()
	return slot.code, slot.rule
}
