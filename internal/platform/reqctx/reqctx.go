// Package reqctx stores and reads values attached to a single request's
// context, such as its request ID and the client's IP address.
//
// It is a neutral package that imports nothing of ours, so that both the
// HTTP middleware (which sets these values) and the logger (which reads
// them) can use it without importing each other.
package reqctx

import (
	"context"
	"net/netip"
)

// ctxKey is unexported, so no other package can create a key that clashes
// with ours, even if it uses the same underlying value.
type ctxKey int

const (
	requestIDKey ctxKey = iota
	clientIPKey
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
