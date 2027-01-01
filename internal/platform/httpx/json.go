// Package httpx holds the HTTP helpers every handler uses, so that requests
// are read the same way and responses and errors look the same across the
// whole API.
package httpx

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"mime"
	"net"
	"net/http"
	"reflect"
	"strconv"
	"strings"
	"time"

	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/apperr"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/reqctx"
)

// MaxBodyBytes is the largest request body DecodeJSON accepts (1 MB).
// Endpoints whose bodies are always small set a lower limit with
// DecodeJSONMax.
const MaxBodyBytes = 1 << 20

// StatusClientClosedRequest is the status recorded when the client went
// away before the response was ready. It is not an official HTTP status;
// 499 is nginx's convention, and log tools recognise it. The client never
// sees it, because it has already disconnected.
const StatusClientClosedRequest = 499

// ErrorBody is the shape of every error response:
//
//	{"error": {"code": "hold_expired", "message": "This hold has expired",
//	           "request_id": "0192b5c4-7a3e-7cc1-9f2a-3b8e5d1c0a47"}}
type ErrorBody struct {
	Error ErrorDetail `json:"error"`
}

// ErrorDetail describes one error. Fields is present only for validation
// errors, and maps each invalid field to what is wrong with it. Details is
// present only on errors that carry facts the client acts on, like the
// existing hold's ID on hold_exists (apperr.Error.Details). RequestID
// lets a user quote the failed request in a bug report; it is filled in by
// the Write* functions from the request context.
type ErrorDetail struct {
	Code      string            `json:"code"`
	Message   string            `json:"message"`
	Fields    map[string]string `json:"fields,omitempty"`
	Details   map[string]any    `json:"details,omitempty"`
	RequestID string            `json:"request_id,omitempty"`
}

// WriteJSON sends data as a JSON response with the given status code.
//
// The body is encoded before anything is written, so if encoding fails the
// client gets a clean 500 instead of a half-written response.
func WriteJSON(w http.ResponseWriter, r *http.Request, status int, data any) {
	var buf bytes.Buffer
	if err := json.NewEncoder(&buf).Encode(data); err != nil {
		slog.ErrorContext(r.Context(), "encode JSON response",
			"error", err, "method", r.Method, "path", r.URL.Path)
		writeInternalError(w, r)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	// A write error here means the client has gone away; there is no one
	// left to tell, so it is ignored.
	_, _ = w.Write(buf.Bytes())
}

// cutShort reports whether err is how a call cut short by its context
// reports itself: the context's own error, or the network's timeout that
// pgx returns when the cut lands mid-write or mid-read (see WriteError).
func cutShort(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return true
	}
	var netErr net.Error
	return errors.As(err, &netErr) && netErr.Timeout()
}

// WriteError sends err as an error response.
//
// Application errors (apperr) are sent with their status, code and message.
// If one carries a Cause, the cause is logged as a warning: the client made
// a mistake, but the underlying error may still be worth seeing.
//
// Context errors anywhere in the chain are not bugs, so they are handled
// first:
//   - context.DeadlineExceeded, when the request's own deadline has passed:
//     the request ran out of time (see Timeout). 503 with code "timeout",
//     logged as a warning. A deadline that isn't the request's (pgx's
//     connect timeout, a dependency's own limit) is not a slow request but a
//     failing dependency: it is handled like any unexpected error below, so
//     a database outage shows up at ERROR, not as a slow request at WARN
//     (decided 2026-11-26, after review).
//   - context.Canceled: the client went away. Nobody will read the answer;
//     it is sent with status 499 so the request log shows what happened.
//
// A call the request's context cut short doesn't always say so: when the
// cut lands while pgx is writing a query or reading its answer, pgx returns
// the network's own "i/o timeout" (a net.Error whose Timeout() is true;
// jobs.CancellationError handles the same for the worker). Such an error
// counts as the request's deadline, or the client going away, but only
// when the request's context says that is what happened (cutShort): a
// network timeout on a request still in time is a failing dependency, as
// above (found in the load tests of 2027-01-01, step 4c: a rush's requests
// answered 500 instead of 503).
//
// Anything else is unexpected: it is logged in full as an error, and the
// client only gets a generic message, so internal details never leak.
func WriteError(w http.ResponseWriter, r *http.Request, err error) {
	reqErr := r.Context().Err()
	switch {
	case errors.Is(reqErr, context.DeadlineExceeded) && cutShort(err):
		slog.WarnContext(r.Context(), "request timed out",
			"error", err, "method", r.Method, "path", r.URL.Path)
		writeErrorDetail(w, r, http.StatusServiceUnavailable, ErrorDetail{
			Code:    "timeout",
			Message: "The request took too long. Please try again.",
		})
		return
	case errors.Is(err, context.Canceled) || (errors.Is(reqErr, context.Canceled) && cutShort(err)):
		slog.InfoContext(r.Context(), "client went away",
			"method", r.Method, "path", r.URL.Path)
		writeErrorDetail(w, r, StatusClientClosedRequest, ErrorDetail{
			Code:    "client_closed_request",
			Message: "The client closed the request.",
		})
		return
	}

	e, ok := apperr.As(err)
	if !ok || e.Kind == apperr.KindInternal {
		slog.ErrorContext(r.Context(), "internal error",
			"error", err, "method", r.Method, "path", r.URL.Path)
		writeInternalError(w, r)
		return
	}

	if e.Cause != nil {
		slog.WarnContext(r.Context(), "request failed",
			"kind", e.Kind.String(), "code", e.Code, "cause", e.Cause,
			"method", r.Method, "path", r.URL.Path)
	}

	if e.RetryAfter > 0 {
		setRetryAfter(w, e.RetryAfter)
	}
	if e.ExpectedOutage {
		reqctx.SetExpectedOutage(r.Context())
	}
	writeErrorDetail(w, r, StatusFor(e.Kind), ErrorDetail{
		Code:    e.Code,
		Message: e.Message,
		Fields:  e.Fields,
		Details: e.Details,
	})
}

// setRetryAfter sets the Retry-After header in whole seconds, rounded up so
// a client that obeys it is never early, and at least 1.
func setRetryAfter(w http.ResponseWriter, d time.Duration) {
	w.Header().Set("Retry-After", strconv.Itoa(ceilSeconds(d, 1)))
}

// ceilSeconds rounds d up to whole seconds, but not below min.
func ceilSeconds(d time.Duration, min int) int {
	s := int(math.Ceil(d.Seconds()))
	if s < min {
		return min
	}
	return s
}

// WriteErrorStatus sends an error response with a status that has no apperr
// kind, such as 405 Method Not Allowed or 429 Too Many Requests. Business
// errors should use WriteError with an apperr error instead.
func WriteErrorStatus(w http.ResponseWriter, r *http.Request, status int, code, message string) {
	writeErrorDetail(w, r, status, ErrorDetail{Code: code, Message: message})
}

// writeErrorDetail fills in the request ID and sends the error. Every error
// response goes through here or writeInternalError, so all of them carry it.
//
// It also records the code for the metrics (reqctx.SetErrorCode: the
// requests' code label, Phase 2 step 3).
func writeErrorDetail(w http.ResponseWriter, r *http.Request, status int, d ErrorDetail) {
	reqctx.SetErrorCode(r.Context(), d.Code)
	d.RequestID = reqctx.RequestID(r.Context())
	WriteJSON(w, r, status, ErrorBody{Error: d})
}

// StatusFor returns the HTTP status code for an error kind.
func StatusFor(kind apperr.Kind) int {
	switch kind {
	case apperr.KindInvalid:
		return http.StatusBadRequest // 400
	case apperr.KindUnauthorized:
		return http.StatusUnauthorized // 401
	case apperr.KindForbidden:
		return http.StatusForbidden // 403
	case apperr.KindNotFound:
		return http.StatusNotFound // 404
	case apperr.KindConflict:
		return http.StatusConflict // 409
	case apperr.KindGone:
		return http.StatusGone // 410
	case apperr.KindTooManyRequests:
		return http.StatusTooManyRequests // 429
	case apperr.KindUnsupportedMediaType:
		return http.StatusUnsupportedMediaType // 415
	case apperr.KindUnavailable:
		return http.StatusServiceUnavailable // 503
	default:
		return http.StatusInternalServerError // 500
	}
}

// writeInternalError sends the generic 500 response. It is written by hand
// rather than through WriteJSON, so it can never fail to encode.
//
// The request ID is pasted in as text. That is safe because the RequestID
// middleware only allows letters, digits, '-', '_' and '.', which never
// need escaping in JSON.
func writeInternalError(w http.ResponseWriter, r *http.Request) {
	reqctx.SetErrorCode(r.Context(), "internal_error")
	body := `{"error":{"code":"internal_error","message":"Something went wrong. Please try again later."}}`
	if id := reqctx.RequestID(r.Context()); id != "" {
		body = `{"error":{"code":"internal_error","message":"Something went wrong. Please try again later.","request_id":"` + id + `"}}`
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusInternalServerError)
	_, _ = io.WriteString(w, body+"\n")
}

// Validator is implemented by request types that can check their own
// contents. DecodeJSON calls Validate after a successful decode, so a
// handler never sees a request that fails its own rules.
//
// Validate should return an apperr error, usually apperr.InvalidFields so
// the client learns which fields are wrong:
//
//	func (r CreateHoldRequest) Validate() error {
//		problems := map[string]string{}
//		if r.EventID <= 0 {
//			problems["event_id"] = "is required"
//		}
//		if len(r.TicketIDs) == 0 {
//			problems["ticket_ids"] = "must contain at least one ticket"
//		}
//		if len(problems) > 0 {
//			return apperr.InvalidFields(problems)
//		}
//		return nil
//	}
//
// Validate checks the request's shape only: required fields, formats,
// ranges. Rules that need the database ("is this ticket available?")
// belong in the service.
type Validator interface {
	Validate() error
}

// DecodeJSON reads the request body into a value of type T.
//
// It is strict on purpose:
//   - the body must be declared as JSON (Content-Type: application/json),
//     else 415: an HTML form can only send other types, so a page on
//     another site can't post to us without a CORS preflight, which only
//     allowed origins pass (decided 2026-11-22, docs/api-design.md 3.4);
//   - the body may be at most MaxBodyBytes (DecodeJSONMax sets another
//     limit);
//   - unknown fields are rejected, so a typo like "ticket_idss" is reported
//     instead of being silently ignored;
//   - the body must contain exactly one JSON value;
//   - if T implements Validator, its Validate method must pass.
//
// Every problem is returned as an apperr.Invalid error with a clear message,
// ready to pass to WriteError.
func DecodeJSON[T any](w http.ResponseWriter, r *http.Request) (T, error) {
	return DecodeJSONMax[T](w, r, MaxBodyBytes)
}

// DecodeJSONMax is DecodeJSON with a body limit of maxBytes instead of
// MaxBodyBytes: for endpoints whose bodies are always small. It reads at
// most maxBytes+1 bytes of the body (the one extra byte tells it the body
// is over the limit). A body over the limit is refused with 400
// body_too_large, whether the excess is in the JSON value or after it,
// unless invalid JSON appears first (then 400 invalid_json, as usual).
func DecodeJSONMax[T any](w http.ResponseWriter, r *http.Request, maxBytes int64) (T, error) {
	var dst T

	if !isJSON(r.Header.Get("Content-Type")) {
		return dst, apperr.UnsupportedMediaType("unsupported_media_type", "Request body must be JSON, sent with Content-Type: application/json")
	}

	r.Body = http.MaxBytesReader(w, r.Body, maxBytes)
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()

	if err := dec.Decode(&dst); err != nil {
		return dst, decodeError(err)
	}

	// Decode reads only the first JSON value; anything after it is an error.
	// Past the limit, that is body_too_large (decodeError), whatever the
	// excess is.
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		if tooBig := (*http.MaxBytesError)(nil); errors.As(err, &tooBig) {
			return dst, decodeError(err)
		}
		return dst, apperr.Invalid("invalid_json", "Request body must contain a single JSON value")
	}

	if err := validate(&dst); err != nil {
		return dst, err
	}

	return dst, nil
}

// isJSON reports whether a Content-Type header declares JSON:
// "application/json", with any parameters (like "; charset=utf-8") and in
// any case. "text/plain" or a form type is refused even if the body
// happens to be JSON: what matters is what a browser form can send.
func isJSON(contentType string) bool {
	mediaType, _, err := mime.ParseMediaType(contentType)
	return err == nil && mediaType == "application/json"
}

// validate runs Validate if the decoded value implements Validator.
//
// It checks &dst first, which finds Validate whether it was declared on the
// value (func (r Req) Validate) or on the pointer (func (r *Req) Validate).
// It then checks dst itself, for when T is already a pointer type.
func validate[T any](dst *T) error {
	v, ok := any(dst).(Validator)
	if !ok {
		v, ok = any(*dst).(Validator)
	}
	if !ok {
		return nil
	}

	err := v.Validate()
	if err == nil {
		return nil
	}
	// Validate is meant to return apperr errors. A plain error from it is
	// still a validation failure, not a server fault, so it is sent as a 400
	// rather than becoming a 500.
	if _, isAppErr := apperr.As(err); !isAppErr {
		return apperr.Invalid("validation_failed", err.Error())
	}
	return err
}

// decodeError turns an error from encoding/json into a client-facing apperr.
func decodeError(err error) error {
	var (
		syntaxErr  *json.SyntaxError
		typeErr    *json.UnmarshalTypeError
		tooBigErr  *http.MaxBytesError
		invalidErr *json.InvalidUnmarshalError
		timeErr    *time.ParseError
	)

	switch {
	case errors.As(err, &syntaxErr):
		return apperr.Invalid("invalid_json",
			fmt.Sprintf("Request body contains invalid JSON (at position %d)", syntaxErr.Offset))

	case errors.Is(err, io.ErrUnexpectedEOF):
		return apperr.Invalid("invalid_json", "Request body contains incomplete JSON")

	case errors.As(err, &typeErr):
		if typeErr.Field == "" {
			return apperr.Invalid("invalid_json", "Request body must be "+describeType(typeErr.Type))
		}
		return apperr.InvalidFields(map[string]string{
			typeErr.Field: "must be " + describeType(typeErr.Type),
		})

	case errors.Is(err, io.EOF):
		return apperr.Invalid("empty_body", "Request body must not be empty")

	case strings.HasPrefix(err.Error(), "json: unknown field "):
		// encoding/json has no error type for this, so the message is parsed.
		field := strings.Trim(strings.TrimPrefix(err.Error(), "json: unknown field "), `"`)
		return apperr.InvalidFields(map[string]string{field: "is not a recognised field"})

	case errors.As(err, &timeErr):
		// A string that isn't a time, in a time.Time field: encoding/json
		// passes time's own error through, without the field's name.
		return apperr.Invalid("invalid_json",
			"Request body contains a time that isn't an RFC 3339 string, such as 2027-01-02T15:04:05Z")

	case errors.As(err, &tooBigErr):
		return apperr.Invalid("body_too_large",
			fmt.Sprintf("Request body must not be larger than %d bytes", tooBigErr.Limit))

	case errors.As(err, &invalidErr):
		// Passing a non-pointer to Decode is a bug in our code, not a bad request.
		panic(err)

	default:
		return err // unexpected: WriteError will log it and send a 500
	}
}

// describeType turns a Go type into words a client understands,
// e.g. []int64 -> "an array".
func describeType(t reflect.Type) string {
	switch t.Kind() {
	case reflect.String:
		return "a string"
	case reflect.Bool:
		return "true or false"
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return "a whole number"
	case reflect.Float32, reflect.Float64:
		return "a number"
	case reflect.Slice, reflect.Array:
		return "an array"
	case reflect.Struct, reflect.Map:
		return "an object"
	default:
		return "a " + t.String()
	}
}
