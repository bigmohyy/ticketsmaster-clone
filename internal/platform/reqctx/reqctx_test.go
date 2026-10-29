package reqctx

import (
	"context"
	"net/netip"
	"testing"
)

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
