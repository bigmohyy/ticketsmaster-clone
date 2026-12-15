package checkout

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// PaymentProvider is the seam to the payment provider (Step 5 design D1,
// option C): an HTTP client for cmd/fakepay in production
// (HTTPProvider), an in-memory fake in the unit tests. Refunds join it
// with the webhook's late payments (build step 5).
type PaymentProvider interface {
	// Name is the provider's row in payment_providers (provider_name).
	Name() string
	// CreateSession opens a checkout session, or returns the one already
	// open for the same reference (the idempotency key, D5): a retry with
	// the same reference gets the same session. Errors wrapping
	// ErrProviderUnavailable are worth retrying; a *ProviderRefusedError
	// is the provider saying no to this session (the payment then fails).
	CreateSession(ctx context.Context, in ProviderSessionInput) (ProviderSession, error)
}

// ProviderRefusedError: the provider answered, and refused the session
// (a 4xx other than 408, 425 and 429): a bad API key, a session ending too soon (a
// hold at its HOLD_MAX_LIFETIME), a reference reused with another amount.
// Not worth retrying with the same payment: POST /payments marks it
// failed (third review, call 1a).
type ProviderRefusedError struct {
	Status int
	Code   string // the provider's error code, never its whole body
}

// Error describes the refusal by status and the provider's error code
// only, so the provider's body never reaches a log line.
func (e *ProviderRefusedError) Error() string {
	return fmt.Sprintf("payment provider refused the session: status %d, code %q", e.Status, e.Code)
}

// ErrProviderUnavailable: the provider couldn't be reached, timed out, or
// answered 408, 425, 429 or 5xx. POST /payments then answers 503
// payment_provider_unavailable, the payment kept pending with its
// reference, so a retry calls again with the same one (D14).
var ErrProviderUnavailable = errors.New("payment provider unavailable")

// ProviderSessionInput is a checkout session request.
type ProviderSessionInput struct {
	Reference   string // pay_<random>, the idempotency key
	AmountCents int64
	Currency    string
	ExpiresAt   time.Time // the extended hold's expiry (D6)
}

// ProviderSession is an open checkout session.
type ProviderSession struct {
	ID        string // cs_…
	URL       string // the checkout page the fan is sent to
	ExpiresAt time.Time
}

// maxProviderAnswer bounds how much of the provider's answer is read.
const maxProviderAnswer = 64 << 10

// HTTPProvider is the PaymentProvider for cmd/fakepay's merchant API:
// POST {baseURL}/sessions with "Authorization: Bearer <API key>"
// (PAYMENT_PROVIDER_API_KEY, the value of fakepay's FAKEPAY_API_KEY).
type HTTPProvider struct {
	name    string
	baseURL string
	apiKey  string
	client  *http.Client
}

// NewHTTPProvider returns the client for the provider named name (its
// payment_providers row) at baseURL. Each call takes at most timeout
// (config.PaymentProviderTimeout: shorter than REQUEST_TIMEOUT, so a slow
// provider becomes a 503 the fan can retry, not a request timeout). It
// follows no redirect.
func NewHTTPProvider(name, baseURL, apiKey string, timeout time.Duration) *HTTPProvider {
	return &HTTPProvider{
		name: name, baseURL: strings.TrimRight(baseURL, "/"), apiKey: apiKey,
		client: &http.Client{
			Timeout:       timeout,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}
}

// Name is the provider's payment_providers row.
func (p *HTTPProvider) Name() string { return p.name }

// CreateSession opens the session (201) or gets the one already open for
// the reference (200).
func (p *HTTPProvider) CreateSession(ctx context.Context, in ProviderSessionInput) (ProviderSession, error) {
	body, err := json.Marshal(map[string]any{
		"reference": in.Reference, "amount_cents": in.AmountCents, "currency": in.Currency, "expires_at": in.ExpiresAt.UTC(),
	})
	if err != nil {
		return ProviderSession{}, fmt.Errorf("encode session request: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.baseURL+"/sessions", bytes.NewReader(body))
	if err != nil {
		return ProviderSession{}, fmt.Errorf("build session request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+p.apiKey)
	resp, err := p.client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return ProviderSession{}, ctx.Err() // the request itself ended: not the provider's fault
		}
		return ProviderSession{}, fmt.Errorf("%w: %v", ErrProviderUnavailable, err)
	}
	defer func() { _ = resp.Body.Close() }()
	answer, err := io.ReadAll(io.LimitReader(resp.Body, maxProviderAnswer))
	if err != nil {
		if ctx.Err() != nil {
			return ProviderSession{}, ctx.Err() // the request itself ended mid-read: not the provider's fault
		}
		return ProviderSession{}, fmt.Errorf("%w: read the answer: %v", ErrProviderUnavailable, err)
	}
	switch code := resp.StatusCode; {
	case code == http.StatusOK || code == http.StatusCreated:
	case code == http.StatusRequestTimeout, code == http.StatusTooEarly,
		code == http.StatusTooManyRequests, code >= 500 && code < 600:
		// Temporary on the provider's side: the payment stays pending
		// and a retry calls again with the same reference.
		return ProviderSession{}, fmt.Errorf("%w: status %d", ErrProviderUnavailable, code)
	case code < 400 || code >= 500:
		// A redirect (not followed) or anything else unexpected: a
		// misconfigured URL, ours to fix.
		return ProviderSession{}, fmt.Errorf("payment provider: unexpected status %d", code)
	default:
		// Any other 4xx: the provider refused this session; not worth
		// retrying.
		// The provider's error code only, never its whole body.
		var e struct {
			Error struct {
				Code string `json:"code"`
			} `json:"error"`
		}
		_ = json.Unmarshal(answer, &e)
		return ProviderSession{}, &ProviderRefusedError{Status: resp.StatusCode, Code: e.Error.Code}
	}
	var s struct {
		ID        string    `json:"id"`
		URL       string    `json:"url"`
		ExpiresAt time.Time `json:"expires_at"`
	}
	if err := json.Unmarshal(answer, &s); err != nil || s.ID == "" || s.URL == "" {
		return ProviderSession{}, fmt.Errorf("payment provider: an unreadable session (status %d)", resp.StatusCode)
	}
	return ProviderSession{ID: s.ID, URL: s.URL, ExpiresAt: s.ExpiresAt}, nil
}
