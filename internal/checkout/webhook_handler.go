package checkout

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"time"

	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/apperr"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/httpx"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/logging"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/webhooksig"
)

// maxWebhookBodyBytes bounds the webhook's body (decided 2026-12-15): a
// provider event is well under 1 KiB.
const maxWebhookBodyBytes = 64 << 10

// The webhook's HTTP errors (D16).
var (
	errInvalidSignature  = apperr.Unauthorized("invalid_signature", "The webhook signature is missing, malformed, too old or wrong.")
	errWebhookBodyTooBig = apperr.Invalid("body_too_large", "The webhook body is too large.")
	errWebhookBodyUnread = apperr.Invalid("invalid_body", "The webhook body could not be read.")
	errWebhookJSON       = apperr.Invalid("invalid_json", "The webhook body is not a JSON event.")
	// errWebhookBusy: every WEBHOOK_MAX_CONCURRENT slot is applying an
	// event; the provider retries (follow-up of build step 4, item 1).
	errWebhookBusy = apperr.TooManyRequests("webhook_busy",
		"Too many events are being applied at once. Send this one again shortly.", time.Second)
)

// WebhookHandler serves the payment provider's webhook (POST
// /api/v1/webhooks/fakepay, Step 5 design D3, D16). It needs no session,
// skips the Origin check, the rate limits and the shared in-progress cap
// (tier 0, 3.4): the provider's signature proves where it comes from. It
// has an in-progress cap of its own, WEBHOOK_MAX_CONCURRENT, taken only
// around applying a signed event (follow-up of build step 4, item 1).
type WebhookHandler struct {
	payments *Payments
	secret   []byte // PAYMENT_WEBHOOK_SECRET; empty: every event refused
	// slots holds one token per event being applied (HandleEvent): reading
	// a body and checking its signature take none, so a slow or forged
	// request never keeps a signed event out.
	slots chan struct{}
	// handle applies an event: Payments.HandleEvent (tests replace it).
	handle func(context.Context, ProviderEvent) (EventResult, error)
	now    func() time.Time
	// refusals logs refused signatures, at most one line per 10 s: anyone
	// can call the URL.
	refusals *logging.Throttled
}

// NewWebhookHandler returns the webhook's handler, applying at most
// maxConcurrent events at once (WEBHOOK_MAX_CONCURRENT; it panics below 1:
// a wiring bug). With no secret (allowed outside production, with the
// default provider URL), every event is refused with 401: main warns about
// it at startup.
func NewWebhookHandler(payments *Payments, secret []byte, maxConcurrent int) *WebhookHandler {
	if maxConcurrent < 1 {
		panic("checkout.NewWebhookHandler: maxConcurrent must be at least 1") // a wiring bug in main
	}
	h := &WebhookHandler{
		payments: payments, secret: secret, now: time.Now,
		slots:    make(chan struct{}, maxConcurrent),
		refusals: logging.NewThrottled(logging.ThrottleEvery, time.Now),
	}
	if payments != nil {
		h.handle = payments.HandleEvent
	}
	return h
}

// webhookEvent is the provider's event body (fakepay's (h)): {"id",
// "type", "created", "data": {...}}. Unknown fields are allowed: a
// provider adds fields without asking.
type webhookEvent struct {
	ID   string `json:"id"`
	Type string `json:"type"`
	Data struct {
		Reference   string     `json:"reference"`
		AmountCents int64      `json:"amount_cents"`
		Currency    string     `json:"currency"`
		PaidAt      *time.Time `json:"paid_at"`
	} `json:"data"`
}

// Validate checks the event's shape (review of build step 4, item 9): an
// ID and a type, each at most maxEventField characters, and, for the four
// types we know, our payment's reference (at most as long). An unknown
// type needs no reference: it is answered 2xx and ignored (D16). 400
// invalid_event otherwise. Run after the signature check and the parse;
// what the event means is the service's (Payments.HandleEvent).
func (e webhookEvent) Validate() error {
	switch {
	case e.ID == "" || len(e.ID) > maxEventField:
		return errInvalidEvent("The event needs an id of at most 255 characters.")
	case e.Type == "" || len(e.Type) > maxEventField:
		return errInvalidEvent("The event needs a type of at most 255 characters.")
	case len(e.Data.Reference) > maxEventField || e.Data.Reference == "" && knownEventType(e.Type):
		return errInvalidEvent("The event needs the payment's reference, of at most 255 characters.")
	}
	return nil
}

// webhookResponse is the webhook's 200 body: what the event did. The
// provider only reads the status; the result helps tests and debugging.
type webhookResponse struct {
	Result EventResult `json:"result"`
}

// Receive handles POST /api/v1/webhooks/fakepay (D16): the raw body is
// read (at most 64 KiB, else 400 body_too_large), its signature checked
// over the raw bytes before any parsing (D3: 401 invalid_signature when
// missing, malformed, outside the 5-minute tolerance or wrong), then
// parsed (400 invalid_json), its shape checked (Validate: 400
// invalid_event) and applied (Payments.HandleEvent) in one of the
// WEBHOOK_MAX_CONCURRENT slots, taken without waiting only now: all of it
// before runs outside the cap, so a slow body or a forged signature never
// holds a slot; with none free, 429 webhook_busy with Retry-After.
//
// It reads the raw bytes itself instead of httpx.DecodeJSON: the
// signature covers the exact bytes sent, so they must be kept and checked
// before any parsing; and a provider's body may carry fields we don't
// know (DecodeJSON refuses them) and needn't say Content-Type JSON. 200 when
// processed, already processed, parked or ignored; 400 for an event that
// can't be meant; 429 webhook_busy and 5xx (our own failures) for one the
// provider must send again.
func (h *WebhookHandler) Receive(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxWebhookBodyBytes))
	if err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			httpx.WriteError(w, r, errWebhookBodyTooBig)
			return
		}
		httpx.WriteError(w, r, errWebhookBodyUnread)
		return
	}
	if len(h.secret) == 0 {
		h.refusals.Warn(r.Context(), "payment webhook refused: PAYMENT_WEBHOOK_SECRET is not set")
		httpx.WriteError(w, r, errInvalidSignature)
		return
	}
	if err := webhooksig.Verify(h.secret, r.Header.Get(webhooksig.Header), body, h.now(), webhooksig.Tolerance); err != nil {
		// The reason only: never the header or the body.
		h.refusals.Warn(r.Context(), "payment webhook refused: bad signature", "reason", err.Error())
		httpx.WriteError(w, r, errInvalidSignature)
		return
	}
	var ev webhookEvent
	if err := json.Unmarshal(body, &ev); err != nil {
		httpx.WriteError(w, r, errWebhookJSON)
		return
	}
	if err := ev.Validate(); err != nil {
		httpx.WriteError(w, r, err)
		return
	}
	select {
	case h.slots <- struct{}{}:
		defer func() { <-h.slots }()
	default:
		httpx.WriteError(w, r, errWebhookBusy)
		return
	}
	result, err := h.handle(r.Context(), ProviderEvent{
		ID: ev.ID, Type: ev.Type, Reference: ev.Data.Reference,
		AmountCents: ev.Data.AmountCents, Currency: ev.Data.Currency, PaidAt: ev.Data.PaidAt,
	})
	if err != nil {
		httpx.WriteError(w, r, err)
		return
	}
	httpx.WriteJSON(w, r, http.StatusOK, webhookResponse{Result: result})
}
