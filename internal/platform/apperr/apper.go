package apperr

import (
	"errors"
	"fmt"
	"maps"
	"time"
)

// Kind classifies an error. The HTTP layer maps each kind to a status code.
type Kind int

const (
	// KindInternal is an unexpected failure (a bug, the database being down).
	// It is the zero value, so an error with no kind is treated as internal,
	// which is the safe default: its details are never shown to the client.
	KindInternal Kind = iota

	// KindInvalid: the request itself is wrong (bad input, broken rule).
	KindInvalid

	// KindUnauthorized: the caller is not signed in, or the token is invalid.
	KindUnauthorized

	// KindForbidden: the caller is signed in but not allowed to do this at
	// all, e.g. a fan calling an organizer endpoint.
	KindForbidden

	// KindNotFound: the resource doesn't exist, or belongs to someone else.
	KindNotFound

	// KindConflict: the request clashes with the current state,
	// e.g. a seat that was just taken, or a duplicate email.
	KindConflict

	// KindGone: the resource existed but is no longer usable, e.g. an expired hold.
	KindGone

	// KindTooManyRequests: the caller hit a rate limit or lockout. The
	// error's RetryAfter says when to try again.
	KindTooManyRequests

	// KindUnsupportedMediaType: the request body isn't in a format the
	// endpoint accepts (every JSON endpoint refuses anything but
	// application/json, so a plain HTML form from another site can't post).
	KindUnsupportedMediaType

	// KindUnavailable: the work couldn't be done in time right now, but
	// the request was fine and a retry may work, e.g. a shared load that
	// ran past its own limit. The error's RetryAfter says when to try again.
	KindUnavailable
)

func (k Kind) String() string {
	switch k {
	case KindInternal:
		return "internal"
	case KindInvalid:
		return "invalid"
	case KindUnauthorized:
		return "unauthorized"
	case KindForbidden:
		return "forbidden"
	case KindNotFound:
		return "not_found"
	case KindConflict:
		return "conflict"
	case KindGone:
		return "gone"
	case KindTooManyRequests:
		return "too_many_requests"
	case KindUnsupportedMediaType:
		return "unsupported_media_type"
	case KindUnavailable:
		return "unavailable"
	default:
		return fmt.Sprintf("kind(%d)", int(k))
	}
}

type Error struct {
	Kind Kind

	Code string

	Message string

	Fields map[string]string

	// Details carries facts the client acts on, beyond the code: the
	// existing hold's ID (hold_exists), the tickets someone else got
	// (tickets_unavailable). Sent as the error body's "details"; nil sends
	// none. Its values must encode as JSON.
	Details map[string]any

	// RetryAfter is set on KindTooManyRequests and KindUnavailable errors,
	// and on a conflict that ends on its own (the organizer's
	// sales_in_progress): how long the caller should wait. The HTTP layer
	// sends it as the Retry-After header, whatever the kind.
	RetryAfter time.Duration

	// ExpectedOutage marks a 503 the program answers by design while a
	// dependency is down, its cause already logged at WARN (the payment
	// provider unreachable, payment_provider_unavailable): the request's
	// own log line is WARN too, not ERROR, so ERROR keeps meaning
	// "something is broken" (owner's decision (b), 2026-12-30). Alerts come
	// from the metrics, which count it either way.
	ExpectedOutage bool

	Cause error
}

func (e *Error) Error() string {
	if e.Cause != nil {
		return fmt.Sprintf("%s: %s: %v", e.Code, e.Message, e.Cause)
	}
	return fmt.Sprintf("%s: %s", e.Code, e.Message)
}

// Unwrap lets errors.Is and errors.As see the cause.
func (e *Error) Unwrap() error {
	return e.Cause
}

func (e *Error) WithCause(cause error) *Error {
	c := *e
	c.Fields = maps.Clone(e.Fields)
	c.Details = maps.Clone(e.Details)
	c.Cause = cause
	return &c
}

// WithDetails returns a copy of e carrying details (see Error.Details), so
// a shared error value like a package's errHoldExists is never changed.
func (e *Error) WithDetails(details map[string]any) *Error {
	c := *e
	c.Fields = maps.Clone(e.Fields)
	c.Details = maps.Clone(details)
	return &c
}

// New creates an error of the given kind.
func New(kind Kind, code, message string) *Error {
	return &Error{Kind: kind, Code: code, Message: message}
}

func Invalid(code, message string) *Error {
	return New(KindInvalid, code, message)
}

func InvalidFields(fields map[string]string) *Error {
	e := New(KindInvalid, "validation_failed", "One or more fields are invalid")
	e.Fields = maps.Clone(fields)
	return e
}

func Unauthorized(code, message string) *Error {
	return New(KindUnauthorized, code, message)
}

func Forbidden(code, message string) *Error {
	return New(KindForbidden, code, message)
}

func NotFound(code, message string) *Error {
	return New(KindNotFound, code, message)
}

func Conflict(code, message string) *Error {
	return New(KindConflict, code, message)
}

func Gone(code, message string) *Error {
	return New(KindGone, code, message)
}

// TooManyRequests creates a rate limit error that tells the caller to wait
// retryAfter before trying again.
func TooManyRequests(code, message string, retryAfter time.Duration) *Error {
	e := New(KindTooManyRequests, code, message)
	e.RetryAfter = retryAfter
	return e
}

// Unavailable creates an error for work that couldn't be done in time
// right now, telling the caller to try again after retryAfter.
func Unavailable(code, message string, retryAfter time.Duration) *Error {
	e := New(KindUnavailable, code, message)
	e.RetryAfter = retryAfter
	return e
}

// UnsupportedMediaType returns an error for a request body in a format the
// endpoint doesn't accept.
func UnsupportedMediaType(code, message string) *Error {
	return New(KindUnsupportedMediaType, code, message)
}

// As finds the first *Error in err's chain, even when it has been wrapped
// with fmt.Errorf("...: %w", err).
func As(err error) (*Error, bool) {
	var e *Error
	if errors.As(err, &e) {
		return e, true
	}
	return nil, false
}

// KindOf returns the kind of err. Errors that are not application errors,
// and nil, are reported as KindInternal.
func KindOf(err error) Kind {
	if e, ok := As(err); ok {
		return e.Kind
	}
	return KindInternal
}

// IsKind reports whether err is an application error of the given kind.
func IsKind(err error, kind Kind) bool {
	e, ok := As(err)
	return ok && e.Kind == kind
}
func (e *Error) Is(target error) bool {
	t, ok := target.(*Error)
	return ok && t != nil && e.Kind == t.Kind && e.Code == t.Code
}
