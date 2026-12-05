package auth

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/httpx"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/reqctx"
)

// countingReader counts the bytes read from it.
type countingReader struct {
	r io.Reader
	n int
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += n
	return n, err
}

// Signup, login and PATCH /me refuse a body over maxBodyBytes (400
// body_too_large) after reading at most maxBodyBytes+1 bytes of it, before
// any of it reaches the service (none is wired here).
func TestAuthBodyLimit(t *testing.T) {
	h := NewHandler(nil)
	huge := `{"password":"` + strings.Repeat("a", 1<<20) + `"}` // 1 MB
	for _, tc := range []struct {
		name    string
		handler http.HandlerFunc
	}{
		{"signup", h.Signup},
		{"login", h.Login},
		{"PATCH /me", h.UpdateMe},
	} {
		body := &countingReader{r: strings.NewReader(huge)}
		req := httptest.NewRequest(http.MethodPost, "/", body)
		req.Header.Set("Content-Type", "application/json")
		req = req.WithContext(reqctx.WithUserID(req.Context(), 1))
		rec := httptest.NewRecorder()
		tc.handler(rec, req)
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "body_too_large") {
			t.Errorf("%s: %d %s; want 400 body_too_large", tc.name, rec.Code, rec.Body)
		}
		if body.n > maxBodyBytes+1 {
			t.Errorf("%s read %d bytes; want at most maxBodyBytes+1 (%d)", tc.name, body.n, maxBodyBytes+1)
		}
	}
}

// The largest valid body fits: PATCH /me with both passwords at
// maxPasswordBytes, every byte escaped in JSON's 6-byte form, the longest
// names in characters escaped at 12 bytes each (U+1F600 as a UTF-16
// pair), and the longest email escaped too.
func TestAuthLargestBodyFits(t *testing.T) {
	bs := string(rune(0x5c))        // a backslash
	escaped := func(n int) string { // n bytes of U+0001, each escaped
		return strings.Repeat(bs+"u0001", n)
	}
	emoji := func(n int) string { // n characters of U+1F600, each escaped as a pair
		return strings.Repeat(bs+"ud83d"+bs+"ude00", n)
	}
	body := `{"first_name": "` + emoji(maxNameLen) + `", "last_name": "` + emoji(maxNameLen) +
		`", "email": "` + escaped(maxEmailLen) + `", "new_password": "` + escaped(maxPasswordBytes) +
		`", "current_password": "` + escaped(maxPasswordBytes) + `"}`
	req := httptest.NewRequest(http.MethodPatch, "/", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	got, err := httpx.DecodeJSONMax[updateMeRequest](httptest.NewRecorder(), req, maxBodyBytes)
	if err != nil {
		t.Fatalf("the largest valid body (%d bytes): %v; want accepted", len(body), err)
	}
	if got.NewPassword == nil || len(*got.NewPassword) != maxPasswordBytes {
		t.Errorf("new_password decoded to the wrong length")
	}
}
