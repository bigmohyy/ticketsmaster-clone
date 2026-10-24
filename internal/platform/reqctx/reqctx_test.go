package reqctx

import (
	"context"
	"testing"
)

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
