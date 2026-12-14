package webhooksig

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"strings"
	"testing"
	"time"
)

var (
	secret = []byte("0123456789abcdef0123456789abcdef")
	body   = []byte(`{"id":"evt_1","type":"payment.succeeded"}`)
	sent   = time.Unix(1_800_000_000, 0)
)

// The signature is HMAC-SHA256 over "<unix>.<body>", hex, in "t=…,v1=…":
// computed here independently, so Sign and Verify can't agree on a wrong
// format between themselves.
func TestSignFormat(t *testing.T) {
	h := hmac.New(sha256.New, secret)
	h.Write([]byte("1800000000." + string(body)))
	want := "t=1800000000,v1=" + hex.EncodeToString(h.Sum(nil))
	if got := Sign(secret, sent, body); got != want {
		t.Errorf("Sign = %q, want %q", got, want)
	}
}

func TestVerify(t *testing.T) {
	good := Sign(secret, sent, body)
	other := Sign([]byte("another secret, 32 bytes long..."), sent, body)
	v1 := func(h string) string { return h[strings.Index(h, "v1="):] }
	tests := []struct {
		name   string
		header string
		body   []byte
		now    time.Time
		want   error
	}{
		{"valid", good, body, sent, nil},
		{"valid, 5 minutes old", good, body, sent.Add(Tolerance), nil},
		{"valid, the clock 5 minutes behind", good, body, sent.Add(-Tolerance), nil},
		{"spaces around the parts", strings.ReplaceAll(good, ",", " , "), body, sent, nil},
		{"two v1 (a rotation), the second matching", "t=1800000000," + v1(other) + "," + v1(good), body, sent, nil},
		{"an unknown scheme ignored", good + ",v0=abc", body, sent, nil},
		{"a trailing comma", good + ",", body, sent, nil},
		{"a doubled comma", strings.Replace(good, ",", ",,", 1), body, sent, nil},
		{"only commas around nothing", ",,", body, sent, ErrMalformed},
		{"older than 5 minutes: a replay", good, body, sent.Add(Tolerance + time.Second), ErrTimestamp},
		{"more than 5 minutes ahead", good, body, sent.Add(-Tolerance - time.Second), ErrTimestamp},
		{"the body changed", good, []byte(`{"id":"evt_1","type":"payment.refunded"}`), sent, ErrMismatch},
		{"the timestamp changed (signed with the body)", strings.Replace(good, "t=1800000000", "t=1800000001", 1), body, sent, ErrMismatch},
		{"another secret", other, body, sent, ErrMismatch},
		{"missing", "", body, sent, ErrMissing},
		{"no timestamp", v1(good), body, sent, ErrMalformed},
		{"no v1", "t=1800000000", body, sent, ErrMalformed},
		{"two timestamps", "t=1800000000,t=1800000000," + v1(good), body, sent, ErrMalformed},
		{"a timestamp that isn't a number", "t=soon," + v1(good), body, sent, ErrMalformed},
		{"v1 not hex", "t=1800000000,v1=zz", body, sent, ErrMalformed},
		{"v1 too short", "t=1800000000,v1=abcd", body, sent, ErrMalformed},
		{"a part without =", "t=1800000000,v1", body, sent, ErrMalformed},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if err := Verify(secret, tt.header, tt.body, tt.now, Tolerance); !errors.Is(err, tt.want) {
				t.Errorf("Verify = %v, want %v", err, tt.want)
			}
		})
	}
}

// The errors never carry the signature or the body.
func TestVerifyErrorsCarryNothing(t *testing.T) {
	err := Verify(secret, Sign([]byte("wrong secret, but 32 bytes long."), sent, body), body, sent, Tolerance)
	if err == nil || strings.Contains(err.Error(), "evt_1") || strings.Contains(err.Error(), "v1=") {
		t.Errorf("error %v; want a bare mismatch", err)
	}
}

// The webhook secret is base64 (any alphabet, padded or not) of at least
// 32 bytes.
func TestDecodeSecret(t *testing.T) {
	key := []byte("0123456789abcdef0123456789abcdef!")
	for _, enc := range []*base64.Encoding{base64.StdEncoding, base64.RawStdEncoding, base64.URLEncoding, base64.RawURLEncoding} {
		if got, err := DecodeSecret(enc.EncodeToString(key)); err != nil || string(got) != string(key) {
			t.Errorf("%v: %q, %v", enc, got, err)
		}
	}
	// A key whose standard base64 has "+", "/" and padding: only the
	// padded standard alphabet reads it as written (M28), and its URL form
	// decodes to the same key.
	padded := append(bytes.Repeat([]byte{0xfb, 0xff, 0xbf}, 10), 0xfb, 0xff)
	std := base64.StdEncoding.EncodeToString(padded)
	if !strings.ContainsAny(std, "+/") || !strings.HasSuffix(std, "=") {
		t.Fatalf("the test key's encoding %q has no + / or padding", std)
	}
	for _, raw := range []string{std, base64.URLEncoding.EncodeToString(padded)} {
		if got, err := DecodeSecret(raw); err != nil || !bytes.Equal(got, padded) {
			t.Errorf("DecodeSecret(%q): %x, %v; want %x", raw, got, err, padded)
		}
	}
	for _, bad := range []string{"", "not base64 at all!", base64.StdEncoding.EncodeToString(make([]byte, 31))} {
		if _, err := DecodeSecret(bad); err == nil {
			t.Errorf("DecodeSecret(%q): no error", bad)
		}
	}
}
