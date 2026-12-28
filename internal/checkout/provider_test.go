package checkout

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"go.opentelemetry.io/otel/trace/noop"

	"github.com/bigmohyy/ticketsmaster-clone/internal/fakepay"
)

// HTTPProvider against a stub: the request it sends (POST /sessions, the
// API key as a Bearer token, the session's fields), and how each answer
// maps: 200 and 201 a session; 5xx, 429 and a connection that fails
// ErrProviderUnavailable (worth a retry, D14); any other 4xx a
// *ProviderRefusedError (the payment fails), naming the provider's code
// only; anything else (a redirect, a 200 without a session) an error.
func TestHTTPProvider(t *testing.T) {
	expires := time.Date(2026, 12, 14, 18, 0, 0, 0, time.UTC)
	in := ProviderSessionInput{Reference: "pay_abc", AmountCents: 12950, Currency: "USD", ExpiresAt: expires}
	for _, tc := range []struct {
		name        string
		status      int
		body        string
		unavailable bool
		ok          bool
		refused     bool // a *ProviderRefusedError: the payment fails
	}{
		{"created", 201, `{"id":"cs_1","url":"http://pay/sessions/cs_1","expires_at":"2026-12-14T18:00:00Z"}`, false, true, false},
		{"the same session again", 200, `{"id":"cs_1","url":"http://pay/sessions/cs_1","expires_at":"2026-12-14T18:00:00Z"}`, false, true, false},
		{"5xx", 502, `bad gateway`, true, false, false},
		{"429", 429, `{}`, true, false, false},
		{"408: the provider timed out reading us", 408, `{}`, true, false, false},
		{"425: too early", 425, `{}`, true, false, false},
		{"599, the last 5xx", 599, `{}`, true, false, false},
		{"500", 500, `{}`, true, false, false},
		{"407", 407, `{}`, false, false, true},
		{"424", 424, `{}`, false, false, true},
		{"426", 426, `{}`, false, false, true},
		{"428", 428, `{}`, false, false, true},
		{"430", 430, `{}`, false, false, true},
		{"499", 499, `{}`, false, false, true},
		{"400: a session the provider refuses", 400, `{"error":{"code":"invalid_expires_at"}}`, false, false, true},
		{"401: a wrong API key", 401, `{"error":{"code":"invalid_api_key","message":"secret stuff"}}`, false, false, true},
		{"409: the reference with another amount", 409, `{"error":{"code":"idempotency_conflict"}}`, false, false, true},
		{"200 without a session", 200, `{}`, false, false, false},
		{"a redirect, not followed", 302, ``, false, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var got struct {
				method, path, auth, contentType string
				body                            map[string]any
			}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				got.method, got.path, got.auth, got.contentType = r.Method, r.URL.Path, r.Header.Get("Authorization"), r.Header.Get("Content-Type")
				raw, _ := io.ReadAll(r.Body)
				_ = json.Unmarshal(raw, &got.body)
				if tc.status == http.StatusFound {
					w.Header().Set("Location", "/elsewhere")
				}
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			}))
			defer srv.Close()
			session, err := NewHTTPProvider("fakepay", srv.URL+"/", "the-key", 5*time.Second).CreateSession(context.Background(), in)
			if got.method != http.MethodPost || got.path != "/sessions" || got.auth != "Bearer the-key" || got.contentType != "application/json" ||
				got.body["reference"] != "pay_abc" || got.body["amount_cents"] != float64(12950) || got.body["currency"] != "USD" ||
				got.body["expires_at"] != "2026-12-14T18:00:00Z" {
				t.Errorf("the request: %+v", got)
			}
			if tc.ok != (err == nil) || errors.Is(err, ErrProviderUnavailable) != tc.unavailable {
				t.Fatalf("CreateSession: %+v, %v; want ok %v, unavailable %v", session, err, tc.ok, tc.unavailable)
			}
			var refused *ProviderRefusedError
			if errors.As(err, &refused) != tc.refused {
				t.Errorf("refused: %v; want %v", err, tc.refused)
			}
			if tc.ok && (session.ID != "cs_1" || session.URL != "http://pay/sessions/cs_1" || !session.ExpiresAt.Equal(expires)) {
				t.Errorf("the session: %+v", session)
			}
			if err != nil && strings.Contains(err.Error(), "secret stuff") {
				t.Errorf("the error carries the provider's message: %v", err)
			}
		})
	}

	// Nothing listening: unavailable.
	srv := httptest.NewServer(http.NotFoundHandler())
	url := srv.URL
	srv.Close()
	if _, err := NewHTTPProvider("fakepay", url, "k", 5*time.Second).CreateSession(context.Background(), in); !errors.Is(err, ErrProviderUnavailable) {
		t.Errorf("nothing listening: %v; want ErrProviderUnavailable", err)
	}
	// The request's own end (the fan gave up) is not the provider's fault.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := NewHTTPProvider("fakepay", url, "k", 5*time.Second).CreateSession(ctx, in); !errors.Is(err, context.Canceled) || errors.Is(err, ErrProviderUnavailable) {
		t.Errorf("a cancelled request: %v; want context.Canceled only", err)
	}
	// Cancelled while reading the answer (after its headers): still the
	// request's own end, not the provider being unavailable.
	release := make(chan struct{})
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "1000")
		w.WriteHeader(http.StatusCreated)
		_, _ = io.WriteString(w, `{"id":`)
		w.(http.Flusher).Flush()
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	defer slow.Close()
	defer close(release)
	ctx, cancel = context.WithCancel(context.Background())
	defer cancel()
	stop := time.AfterFunc(200*time.Millisecond, cancel)
	defer stop.Stop()
	if _, err := NewHTTPProvider("fakepay", slow.URL, "k", 5*time.Second).CreateSession(ctx, in); !errors.Is(err, context.Canceled) || errors.Is(err, ErrProviderUnavailable) {
		t.Errorf("cancelled mid-read: %v; want context.Canceled only", err)
	}
}

// RefundSession: POST /sessions/{id}/refund with the key and no body;
// the session's status read from the answer; the classification shared
// with CreateSession (decision 4): 408, 425, 429 and 5xx unavailable, any
// other 4xx refused, a redirect or an unreadable answer ours to fix.
func TestHTTPProviderRefund(t *testing.T) {
	for _, tc := range []struct {
		name        string
		status      int
		body        string
		ok          bool
		unavailable bool
		refused     bool
		want        string
	}{
		{"refunded", 200, `{"id":"cs_1","status":"refunded"}`, true, false, false, ProviderRefunded},
		{"not yet", 200, `{"id":"cs_1","status":"paid"}`, true, false, false, "paid"},
		{"408", 408, `{}`, false, true, false, ""},
		{"425", 425, `{}`, false, true, false, ""},
		{"429", 429, `{}`, false, true, false, ""},
		{"503", 503, `{}`, false, true, false, ""},
		{"409 not paid", 409, `{"error":{"code":"session_not_paid"}}`, false, false, true, ""},
		{"404 unknown", 404, `{"error":{"code":"session_not_found"}}`, false, false, true, ""},
		{"401 a wrong key", 401, `{"error":{"code":"invalid_api_key"}}`, false, false, true, ""},
		{"200 without a status", 200, `{}`, false, false, false, ""},
		{"a redirect", 302, ``, false, false, false, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var method, path, auth string
			var bodyLen int
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				method, path, auth = r.Method, r.URL.EscapedPath(), r.Header.Get("Authorization")
				raw, _ := io.ReadAll(r.Body)
				bodyLen = len(raw)
				if tc.status == http.StatusFound {
					w.Header().Set("Location", "/elsewhere")
				}
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			}))
			defer srv.Close()
			got, err := NewHTTPProvider("fakepay", srv.URL, "the-key", 5*time.Second).RefundSession(context.Background(), "cs_1/x")
			if method != http.MethodPost || path != "/sessions/cs_1%2Fx/refund" || auth != "Bearer the-key" || bodyLen != 0 {
				t.Errorf("the request: %s %s, auth %q, %d body bytes", method, path, auth, bodyLen)
			}
			var refused *ProviderRefusedError
			if tc.ok != (err == nil) || errors.Is(err, ErrProviderUnavailable) != tc.unavailable || errors.As(err, &refused) != tc.refused {
				t.Fatalf("RefundSession: %+v, %v; want ok %v, unavailable %v, refused %v", got, err, tc.ok, tc.unavailable, tc.refused)
			}
			if got.Status != tc.want {
				t.Errorf("status %q; want %q", got.Status, tc.want)
			}
		})
	}
}

// HTTPProvider against the real fakepay router (in process, on the test's
// transaction): the two sides agree on the contract. A session is
// created (its URL and expiry), the same reference returns the same
// session, and a wrong API key is refused as ours to fix.
func TestHTTPProviderAgainstFakepay(t *testing.T) {
	tx := testTx(t)
	ctx := context.Background()
	var endpointID int64
	secret := base64.StdEncoding.EncodeToString([]byte(strings.Repeat("s", 32)))
	if err := tx.QueryRow(ctx, `INSERT INTO fakepay.endpoints (url, secret) VALUES ('http://merchant.test/webhook', $1) RETURNING id`, secret).Scan(&endpointID); err != nil {
		t.Fatalf("fakepay's schema (its migrations applied?): %v", err)
	}
	apiKey := strings.Repeat("k", 32)
	srv := httptest.NewServer(fakepay.NewRouter(fakepay.NewService(tx, endpointID, "http://fakepay.test", 10*time.Minute), apiKey, noPing{}, noop.NewTracerProvider()))
	defer srv.Close()

	expires := time.Now().Add(5 * time.Minute).Truncate(time.Microsecond)
	in := ProviderSessionInput{Reference: newPaymentReference(), AmountCents: 12950, Currency: "USD", ExpiresAt: expires}
	provider := NewHTTPProvider("fakepay", srv.URL, apiKey, 5*time.Second)
	first, err := provider.CreateSession(ctx, in)
	if err != nil || !strings.HasPrefix(first.ID, "cs_") || first.URL != "http://fakepay.test/sessions/"+first.ID || !first.ExpiresAt.Equal(expires) {
		t.Fatalf("CreateSession: %+v, %v", first, err)
	}
	again, err := provider.CreateSession(ctx, in)
	if err != nil || again != first {
		t.Errorf("the same reference again: %+v, %v; want the same session %+v", again, err, first)
	}
	_, err = NewHTTPProvider("fakepay", srv.URL, strings.Repeat("x", 32), 5*time.Second).CreateSession(ctx, in)
	var refused *ProviderRefusedError
	if !errors.As(err, &refused) || refused.Status != http.StatusUnauthorized || refused.Code != "invalid_api_key" || errors.Is(err, ErrProviderUnavailable) {
		t.Errorf("a wrong API key: %v; want refused (401 invalid_api_key), not unavailable", err)
	}
	// A session ending before it opens (a hold at its maximum lifetime):
	// refused too, so the payment fails (third review, call 1a).
	ended := ProviderSessionInput{Reference: newPaymentReference(), AmountCents: 100, Currency: "USD", ExpiresAt: time.Now().Add(-time.Second)}
	if _, err := provider.CreateSession(ctx, ended); !errors.As(err, &refused) || refused.Status != http.StatusBadRequest {
		t.Errorf("a session already over: %v; want refused with 400", err)
	}
	// Refunds (build step 5): an unpaid session is refused (409
	// session_not_paid); a paid one is refunded, and asking again answers
	// it refunded, unchanged.
	if _, err := provider.RefundSession(ctx, first.ID); !errors.As(err, &refused) || refused.Status != http.StatusConflict || refused.Code != "session_not_paid" {
		t.Errorf("refund of an unpaid session: %v; want refused, 409 session_not_paid", err)
	}
	resp, err := http.Post(srv.URL+"/sessions/"+first.ID+"/complete", "application/json", strings.NewReader(`{"outcome":"succeeded"}`))
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("complete: %v, %v", resp, err)
	}
	_ = resp.Body.Close()
	for i := range 2 {
		if got, err := provider.RefundSession(ctx, first.ID); err != nil || got.Status != ProviderRefunded {
			t.Errorf("refund %d of the paid session: %+v, %v; want refunded", i+1, got, err)
		}
	}
}

// noPing is fakepay's readiness check, unused here.
type noPing struct{}

func (noPing) Ping(context.Context) error { return nil }
