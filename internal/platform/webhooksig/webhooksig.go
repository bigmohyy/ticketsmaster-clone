// Package webhooksig signs and verifies webhook bodies the way payment
// providers do (Stripe style; decided 2026-12-13, docs/api-design.md
// "Step 5 design" D3): an HMAC-SHA256 over "timestamp.raw_body" with a
// shared secret, sent in one header as "t=<unix seconds>,v1=<hex>". The
// timestamp is signed too, so an old delivery can't be replayed past the
// tolerance. fakepay signs (at send time, a fresh timestamp on every
// attempt); our payment webhook verifies the raw bytes before parsing
// them. It holds no business rules.
package webhooksig

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// Header is the name of the signature header.
const Header = "Fakepay-Signature"

// Tolerance is how far a signature's timestamp may be from the receiver's
// clock (decided 2026-12-13: older than 5 minutes is refused).
const Tolerance = 5 * time.Minute

// Errors Verify returns. None of them carries the secret, the signature or
// the body.
var (
	// ErrMissing: no signature header.
	ErrMissing = errors.New("webhook signature missing")
	// ErrMalformed: the header isn't "t=…,v1=…".
	ErrMalformed = errors.New("webhook signature malformed")
	// ErrTimestamp: the signed time is more than Tolerance from now, in
	// either direction (a replay, or a sender's clock far off).
	ErrTimestamp = errors.New("webhook signature timestamp outside the tolerance")
	// ErrMismatch: no v1 signature matches the body.
	ErrMismatch = errors.New("webhook signature does not match")
)

// Sign returns the header value for body sent at time at: "t=<unix>,v1=<hex
// HMAC-SHA256 of "<unix>.<body>">".
func Sign(secret []byte, at time.Time, body []byte) string {
	ts := strconv.FormatInt(at.Unix(), 10)
	return "t=" + ts + ",v1=" + hex.EncodeToString(mac(secret, ts, body))
}

// Verify checks header against body, received at time now: the timestamp
// within tolerance of now, and one of the header's v1 signatures (a sender
// rotating its secret may send two) equal to the body's, compared in
// constant time. body must be the raw bytes received, before any parsing.
func Verify(secret []byte, header string, body []byte, now time.Time, tolerance time.Duration) error {
	if header == "" {
		return ErrMissing
	}
	var ts string
	var sigs [][]byte
	for _, part := range strings.Split(header, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue // a trailing (or doubled) comma: nothing there
		}
		key, value, ok := strings.Cut(part, "=")
		if !ok {
			return ErrMalformed
		}
		switch key {
		case "t":
			if ts != "" {
				return ErrMalformed
			}
			ts = value
		case "v1":
			sig, err := hex.DecodeString(value)
			if err != nil || len(sig) != sha256.Size {
				return ErrMalformed
			}
			sigs = append(sigs, sig)
		}
		// Other schemes (v0, a future v2) are ignored, as Stripe does.
	}
	if ts == "" || len(sigs) == 0 {
		return ErrMalformed
	}
	unix, err := strconv.ParseInt(ts, 10, 64)
	if err != nil {
		return ErrMalformed
	}
	if age := now.Sub(time.Unix(unix, 0)); age > tolerance || age < -tolerance {
		return ErrTimestamp
	}
	want := mac(secret, ts, body)
	match := false
	for _, sig := range sigs {
		match = hmac.Equal(sig, want) || match // every one compared: the time doesn't say which matched
	}
	if !match {
		return ErrMismatch
	}
	return nil
}

// mac is the HMAC-SHA256 of "ts.body" with secret.
func mac(secret []byte, ts string, body []byte) []byte {
	h := hmac.New(sha256.New, secret)
	h.Write([]byte(ts))
	h.Write([]byte{'.'})
	h.Write(body)
	return h.Sum(nil)
}

// MinSecretBytes is a secret's minimum length once decoded: 256 bits, as
// long as the HMAC-SHA256 key.
const MinSecretBytes = 32

// DecodeSecret decodes a webhook secret as configured (base64, standard or
// URL alphabet, padded or not) into the HMAC key, at least MinSecretBytes.
// fakepay decodes FAKEPAY_SECRET with it and our API PAYMENT_WEBHOOK_SECRET,
// so the two agree on the key. Its errors never contain the secret; they
// read after the setting's name ("FAKEPAY_SECRET is required: …").
func DecodeSecret(raw string) ([]byte, error) {
	if raw == "" {
		return nil, errors.New("is required: base64 of at least 32 random bytes")
	}
	for _, enc := range []*base64.Encoding{base64.StdEncoding, base64.RawStdEncoding, base64.URLEncoding, base64.RawURLEncoding} {
		if key, err := enc.DecodeString(raw); err == nil {
			if len(key) < MinSecretBytes {
				return nil, fmt.Errorf("must decode to at least %d bytes", MinSecretBytes)
			}
			return key, nil
		}
	}
	return nil, errors.New("must be base64 of at least 32 random bytes")
}
