package apperr

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestConstructorsSetKind(t *testing.T) {
	tests := []struct {
		name string
		err  *Error
		want Kind
	}{
		{"Invalid", Invalid("c", "m"), KindInvalid},
		{"InvalidFields", InvalidFields(map[string]string{"f": "bad"}), KindInvalid},
		{"Unauthorized", Unauthorized("c", "m"), KindUnauthorized},
		{"Forbidden", Forbidden("c", "m"), KindForbidden},
		{"NotFound", NotFound("c", "m"), KindNotFound},
		{"Conflict", Conflict("c", "m"), KindConflict},
		{"Gone", Gone("c", "m"), KindGone},
		{"TooManyRequests", TooManyRequests("c", "m", time.Second), KindTooManyRequests},
		{"UnsupportedMediaType", UnsupportedMediaType("c", "m"), KindUnsupportedMediaType},
		{"Unavailable", Unavailable("c", "m", time.Second), KindUnavailable},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.err.Kind != tt.want {
				t.Errorf("Kind = %s, want %s", tt.err.Kind, tt.want)
			}
		})
	}
}

func TestKindOfFindsWrappedErrors(t *testing.T) {
	// Errors pass up through several layers, each adding context with %w.
	err := fmt.Errorf("create hold: %w", Conflict("seat_taken", "This seat was just taken"))

	if got := KindOf(err); got != KindConflict {
		t.Errorf("KindOf = %s, want conflict", got)
	}
	if !IsKind(err, KindConflict) {
		t.Error("IsKind should find the wrapped conflict")
	}
}

func TestUnknownErrorsAreInternal(t *testing.T) {
	if got := KindOf(errors.New("connection refused")); got != KindInternal {
		t.Errorf("plain error: KindOf = %s, want internal", got)
	}
	if got := KindOf(nil); got != KindInternal {
		t.Errorf("nil: KindOf = %s, want internal", got)
	}
}

func TestWithCauseKeepsOriginalUnchanged(t *testing.T) {
	base := NotFound("order_not_found", "Order not found")
	cause := errors.New("no rows in result set")

	wrapped := base.WithCause(cause)

	if base.Cause != nil {
		t.Error("WithCause must not modify the original error")
	}
	if !errors.Is(wrapped, cause) {
		t.Error("errors.Is should find the cause through Unwrap")
	}
	if !strings.Contains(wrapped.Error(), "no rows") {
		t.Errorf("Error() should include the cause for logs, got %q", wrapped.Error())
	}
}

func TestInvalidFieldsCopiesTheMap(t *testing.T) {
	fields := map[string]string{"end_date": "must not be before start_date"}
	err := InvalidFields(fields)

	fields["end_date"] = "changed later"

	if err.Fields["end_date"] != "must not be before start_date" {
		t.Error("InvalidFields must copy the map, so later changes don't leak in")
	}
}

func TestWithDetailsCopies(t *testing.T) {
	base := Conflict("hold_exists", "You already hold tickets for this event")
	details := map[string]any{"hold_id": int64(7)}

	err := base.WithDetails(details)
	details["hold_id"] = int64(8)

	if base.Details != nil {
		t.Error("WithDetails must not modify the original error")
	}
	if err.Details["hold_id"] != int64(7) {
		t.Errorf("Details = %v; want the map as it was passed (copied)", err.Details)
	}
	if !errors.Is(err, base) {
		t.Error("an error with details still matches its base error")
	}
	if c := err.WithCause(errors.New("x")); c.Details["hold_id"] != int64(7) {
		t.Errorf("WithCause dropped the details: %v", c.Details)
	}
}

func TestKindString(t *testing.T) {
	if got := KindGone.String(); got != "gone" {
		t.Errorf("String = %q, want %q", got, "gone")
	}
	if got := KindTooManyRequests.String(); got != "too_many_requests" {
		t.Errorf("String = %q, want %q", got, "too_many_requests")
	}
	if got := TooManyRequests("c", "m", 3*time.Second).RetryAfter; got != 3*time.Second {
		t.Errorf("RetryAfter = %v, want 3s", got)
	}
	if got := Kind(99).String(); got != "kind(99)" {
		t.Errorf("unknown kind String = %q, want %q", got, "kind(99)")
	}
}
func TestIsMatchesByKindAndCode(t *testing.T) {
	sentinel := Gone("hold_expired", "This hold has expired")
	err := fmt.Errorf("pay: %w", sentinel.WithCause(errors.New("db down")))

	if !errors.Is(err, sentinel) {
		t.Error("errors.Is should match by kind and code after WithCause")
	}
	if errors.Is(err, Gone("other_code", "x")) {
		t.Error("a different code must not match")
	}

	var nilErr *Error
	if errors.Is(err, nilErr) {
		t.Error("a nil target must not match, and must not panic")
	}
}
