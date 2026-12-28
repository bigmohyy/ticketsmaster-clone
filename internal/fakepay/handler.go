package fakepay

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"go.opentelemetry.io/otel/trace"

	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/apperr"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/httpx"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/routing"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/tracing"
)

// Limits of a request.
const (
	maxAmountCents = 100_000_000_00 // $100,000,000
	maxKnobSeconds = 3600           // webhook_delay_seconds, hold_back_seconds
	// maxFailFirst keeps a real attempt inside the retry window: five
	// simulated failures take 1+2+4+8+16 = 31 s of backoff.
	maxFailFirst = 5
	maxBodyBytes = 4 << 10
)

var (
	referencePattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,100}$`)
	currencyPattern  = regexp.MustCompile(`^[A-Z]{3}$`)
	errInvalidAPIKey = apperr.Unauthorized("invalid_api_key", "A valid API key is required: Authorization: Bearer <key>.")
)

// Pinger checks the database for /readyz.
type Pinger interface {
	Ping(ctx context.Context) error
}

// merchantRoutes are the routes behind the API key, which only our API
// (and tests) call: "METHOD pattern". NewRouter puts the key check on
// exactly these, and only these continue a caller's trace, and only when
// the request carries the key (3c fixes, T1).
var merchantRoutes = []string{
	"POST /sessions",
	"POST /sessions/{id}/refund",
	"POST /endpoint/enable",
	"POST /events/{id}/resend",
}

// NewRouter returns fakepay's HTTP API (decided 2026-12-14, (b) and (c);
// the last two routes added in review), its requests traced through tp
// (step 3c):
//
//	POST /sessions                 create (the API key; idempotent by reference)
//	GET  /sessions/{id}            read (open: the fan's payment page reads it)
//	POST /sessions/{id}/complete   the fan pays or is declined (open), with the test knobs
//	POST /sessions/{id}/refund     refund a paid session (the API key)
//	POST /endpoint/enable          enable the webhook endpoint again (the API key)
//	POST /events/{id}/resend       send a delivered or exhausted event again (the API key)
//	GET  /healthz, /readyz
func NewRouter(service *Service, apiKey string, db Pinger, tp trace.TracerProvider) http.Handler {
	r := chi.NewRouter()
	// The span after RequestID, so it carries the ID, and around the log
	// line, so the line carries the trace. A caller's trace is continued
	// only on a merchant route with the API key (our API); every other
	// request, which anyone can send, only links it.
	r.Use(httpx.RequestID,
		tracing.Middleware(tp, traceIncoming(r, apiKey), "/healthz", "/readyz"),
		httpx.LogRequests("/healthz", "/readyz"), httpx.Recover)
	r.Get("/healthz", func(w http.ResponseWriter, r *http.Request) {
		httpx.WriteJSON(w, r, http.StatusOK, map[string]string{"status": "ok"})
	})
	r.Get("/readyz", func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
		defer cancel()
		if err := db.Ping(ctx); err != nil {
			httpx.WriteJSON(w, r, http.StatusServiceUnavailable, map[string]string{"status": "unavailable"})
			return
		}
		httpx.WriteJSON(w, r, http.StatusOK, map[string]string{"status": "ok"})
	})
	h := handler{service: service}
	r.Get("/sessions/{id}", h.get)
	r.Post("/sessions/{id}/complete", h.complete)
	merchant := requireAPIKey(apiKey)
	handlers := map[string]http.HandlerFunc{
		"POST /sessions":             h.create,
		"POST /sessions/{id}/refund": h.refund,
		"POST /endpoint/enable":      h.enableEndpoint,
		"POST /events/{id}/resend":   h.resend,
	}
	for _, route := range merchantRoutes {
		method, pattern, _ := strings.Cut(route, " ")
		handle, ok := handlers[route]
		if !ok {
			panic("fakepay.NewRouter: no handler for " + route) // a bug in this file
		}
		r.With(merchant).Method(method, pattern, handle)
	}
	return r
}

// traceIncoming continues a caller's trace only on a merchant route (looked
// up in router before routing) whose request carries the API key: the
// tracing middleware runs before requireAPIKey, so without this check
// anyone could pick fakepay's trace IDs and its sampling through a request
// the key check then refuses. Every other request links the caller's trace.
func traceIncoming(router chi.Routes, apiKey string) tracing.IncomingPolicy {
	hasKey := apiKeyChecker(apiKey)
	return func(r *http.Request) tracing.Incoming {
		if slices.Contains(merchantRoutes, routing.Method(r.Method)+" "+routing.Find(router, r)) && hasKey(r) {
			return tracing.ContinueIncoming
		}
		return tracing.LinkIncoming
	}
}

// requireAPIKey lets through only requests with the API key
// (apiKeyChecker).
func requireAPIKey(key string) func(http.Handler) http.Handler {
	hasKey := apiKeyChecker(key)
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !hasKey(r) {
				httpx.WriteError(w, r, errInvalidAPIKey)
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

// apiKeyChecker reports whether a request carries "Authorization: Bearer
// <key>" (the scheme in any case, as RFC 9110 has it), the key compared in
// constant time (both sides hashed first, so the lengths don't show
// either).
func apiKeyChecker(key string) func(*http.Request) bool {
	want := sha256.Sum256([]byte(key))
	return func(r *http.Request) bool {
		scheme, given, found := strings.Cut(r.Header.Get("Authorization"), " ")
		ok := found && strings.EqualFold(scheme, "Bearer")
		sum := sha256.Sum256([]byte(given))
		return subtle.ConstantTimeCompare(sum[:], want[:]) == 1 && ok
	}
}

type handler struct {
	service *Service
}

type createSessionRequest struct {
	Reference   string    `json:"reference"`
	AmountCents int64     `json:"amount_cents"`
	Currency    string    `json:"currency"`
	ExpiresAt   time.Time `json:"expires_at"`
}

// Validate checks the request's shape; the service checks the expiry
// against its clock.
func (r createSessionRequest) Validate() error {
	problems := map[string]string{}
	if !referencePattern.MatchString(r.Reference) {
		problems["reference"] = "must be 1 to 100 letters, digits, '_' or '-'"
	}
	if r.AmountCents <= 0 || r.AmountCents > maxAmountCents {
		problems["amount_cents"] = "must be a whole number of cents from 1 to 10000000000"
	}
	if !currencyPattern.MatchString(r.Currency) {
		problems["currency"] = "must be a three-letter upper-case ISO code, like USD"
	}
	if r.ExpiresAt.IsZero() {
		problems["expires_at"] = "is required"
	}
	if len(problems) > 0 {
		return apperr.InvalidFields(problems)
	}
	return nil
}

func (h handler) create(w http.ResponseWriter, r *http.Request) {
	req, err := httpx.DecodeJSONMax[createSessionRequest](w, r, maxBodyBytes)
	if err != nil {
		httpx.WriteError(w, r, err)
		return
	}
	session, created, err := h.service.CreateSession(r.Context(), CreateSessionInput{
		Reference: req.Reference, AmountCents: req.AmountCents, Currency: req.Currency, ExpiresAt: req.ExpiresAt,
	})
	if err != nil {
		httpx.WriteError(w, r, err)
		return
	}
	status := http.StatusOK
	if created {
		status = http.StatusCreated
	}
	httpx.WriteJSON(w, r, status, newSessionResponse(session))
}

func (h handler) get(w http.ResponseWriter, r *http.Request) {
	session, err := h.service.GetSession(r.Context(), chi.URLParam(r, "id"))
	if err != nil {
		httpx.WriteError(w, r, err)
		return
	}
	httpx.WriteJSON(w, r, http.StatusOK, newSessionResponse(session))
}

type completeRequest struct {
	Outcome             string `json:"outcome"`
	WebhookDelaySeconds int64  `json:"webhook_delay_seconds"`
	SendTwice           bool   `json:"send_twice"`
	FailFirstDeliveries int64  `json:"fail_first_deliveries"`
	// HoldBackSeconds keeps the event until a later event of the session
	// has been delivered, at most this long (events out of order: complete
	// with it, then refund).
	HoldBackSeconds int64 `json:"hold_back_seconds"`
}

// Validate checks the knobs as the integers they are, before any becomes
// a duration (so a huge one can't overflow into a small or negative one).
func (r completeRequest) Validate() error {
	problems := map[string]string{}
	if r.Outcome != OutcomeSucceeded && r.Outcome != OutcomeDeclined {
		problems["outcome"] = "must be succeeded or declined"
	}
	if r.WebhookDelaySeconds < 0 || r.WebhookDelaySeconds > maxKnobSeconds {
		problems["webhook_delay_seconds"] = "must be from 0 to 3600"
	}
	if r.HoldBackSeconds < 0 || r.HoldBackSeconds > maxKnobSeconds {
		problems["hold_back_seconds"] = "must be from 0 to 3600"
	}
	if r.FailFirstDeliveries < 0 || r.FailFirstDeliveries > maxFailFirst {
		problems["fail_first_deliveries"] = "must be from 0 to 5"
	}
	if len(problems) > 0 {
		return apperr.InvalidFields(problems)
	}
	return nil
}

func (h handler) complete(w http.ResponseWriter, r *http.Request) {
	req, err := httpx.DecodeJSONMax[completeRequest](w, r, maxBodyBytes)
	if err != nil {
		httpx.WriteError(w, r, err)
		return
	}
	session, err := h.service.CompleteSession(r.Context(), chi.URLParam(r, "id"), req.Outcome, Knobs{
		WebhookDelay: time.Duration(req.WebhookDelaySeconds) * time.Second,
		SendTwice:    req.SendTwice,
		FailFirst:    int(req.FailFirstDeliveries),
		HoldBack:     time.Duration(req.HoldBackSeconds) * time.Second,
	})
	if err != nil {
		httpx.WriteError(w, r, err)
		return
	}
	httpx.WriteJSON(w, r, http.StatusOK, newSessionResponse(session))
}

func (h handler) refund(w http.ResponseWriter, r *http.Request) {
	session, err := h.service.RefundSession(r.Context(), chi.URLParam(r, "id"))
	if err != nil {
		httpx.WriteError(w, r, err)
		return
	}
	httpx.WriteJSON(w, r, http.StatusOK, newSessionResponse(session))
}

func (h handler) enableEndpoint(w http.ResponseWriter, r *http.Request) {
	if err := h.service.EnableEndpoint(r.Context()); err != nil {
		httpx.WriteError(w, r, err)
		return
	}
	httpx.WriteJSON(w, r, http.StatusOK, map[string]any{"endpoint_id": h.service.endpointID, "disabled": false})
}

func (h handler) resend(w http.ResponseWriter, r *http.Request) {
	ev, err := h.service.ResendEvent(r.Context(), chi.URLParam(r, "id"))
	if err != nil {
		httpx.WriteError(w, r, err)
		return
	}
	httpx.WriteJSON(w, r, http.StatusOK, map[string]string{"id": ev.ID, "type": ev.Type, "status": ev.Status})
}

// sessionResponse is a session as the API shows it.
type sessionResponse struct {
	ID          string     `json:"id"`
	Reference   string     `json:"reference"`
	AmountCents int64      `json:"amount_cents"`
	Currency    string     `json:"currency"`
	Status      string     `json:"status"`
	PaidAt      *time.Time `json:"paid_at"`
	ExpiresAt   time.Time  `json:"expires_at"`
	CreatedAt   time.Time  `json:"created_at"`
	URL         string     `json:"url"` // the checkout URL the fan is sent to
}

func newSessionResponse(s Session) sessionResponse {
	resp := sessionResponse{
		ID: s.ID, Reference: s.Reference, AmountCents: s.AmountCents, Currency: s.Currency, Status: s.Status,
		ExpiresAt: s.ExpiresAt.UTC(), CreatedAt: s.CreatedAt.UTC(), URL: s.URL,
	}
	if s.PaidAt != nil {
		paid := s.PaidAt.UTC()
		resp.PaidAt = &paid
	}
	return resp
}
