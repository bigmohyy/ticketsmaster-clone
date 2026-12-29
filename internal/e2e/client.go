package e2e

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"
)

// requestTimeout bounds one request, above the API's own budget (14 s
// in these tests, REQUEST_TIMEOUT).
const requestTimeout = 30 * time.Second

// Client talks to one server the way a browser app does: it keeps the
// cookies the server sets and sends them back, and sends the Origin header.
// It is safe for concurrent use.
//
// The session cookies are Secure (HTTPS only), and Go's cookiejar never
// sends a Secure cookie over http://, which the test servers speak; so the
// Client keeps them itself, by name, for its one server.
type Client struct {
	base   string
	origin string
	http   *http.Client
	header http.Header // added to every request (fakepay's API key)

	mu      sync.Mutex
	cookies map[string]string
}

// newClient returns a Client for the server at base, sending origin ("" for
// none) on every request.
func (env *Env) newClient(base, origin string) *Client {
	return &Client{
		base:    base,
		origin:  origin,
		http:    &http.Client{Transport: env.transport, Timeout: requestTimeout},
		header:  http.Header{},
		cookies: map[string]string{},
	}
}

// Anonymous returns a new API client with no session: a visitor.
func (env *Env) Anonymous() *Client {
	return env.newClient(env.APIURL, Origin)
}

// Response is a server's answer, read in full.
type Response struct {
	Status int
	Header http.Header
	Body   []byte
}

// APIError is the error body every failed API request answers with
// (`{"error": {...}}`, CLAUDE.md "API conventions").
type APIError struct {
	Code      string            `json:"code"`
	Message   string            `json:"message"`
	Fields    map[string]string `json:"fields"`
	Details   map[string]any    `json:"details"`
	RequestID string            `json:"request_id"`
}

// Send makes a request and returns the answer, or the error that stopped
// it. body is sent as JSON: a []byte or json.RawMessage as is, anything
// else marshalled; nil sends no body. Unlike Get, Post and the others, it
// doesn't need a *testing.T, so it can be called from any goroutine
// (Together).
func (c *Client) Send(method, path string, body any) (*Response, error) {
	var reader io.Reader
	if body != nil {
		var b []byte
		switch v := body.(type) {
		case []byte:
			b = v
		case json.RawMessage:
			b = v
		default:
			var err error
			if b, err = json.Marshal(v); err != nil {
				return nil, fmt.Errorf("encode the body: %w", err)
			}
		}
		reader = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, c.base+path, reader)
	if err != nil {
		return nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	return c.Do(req)
}

// Do sends req after adding the Client's headers and cookies, and keeps
// the cookies the answer sets. For requests Send can't express (another
// Content-Type, a header of the test's own).
func (c *Client) Do(req *http.Request) (*Response, error) {
	for k, vs := range c.header {
		for _, v := range vs {
			req.Header.Add(k, v)
		}
	}
	if c.origin != "" && req.Header.Get("Origin") == "" {
		req.Header.Set("Origin", c.origin)
	}
	if cookie := c.CookieHeader(); cookie != "" {
		req.Header.Set("Cookie", cookie)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("read the answer: %w", err)
	}
	c.keepCookies(resp)
	return &Response{Status: resp.StatusCode, Header: resp.Header, Body: body}, nil
}

// CookieHeader returns the Cookie header the Client sends ("" when it has
// none), for a test writing a request by hand on a raw connection.
func (c *Client) CookieHeader() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	parts := make([]string, 0, len(c.cookies))
	for name, value := range c.cookies {
		parts = append(parts, name+"="+value)
	}
	return strings.Join(parts, "; ")
}

// keepCookies applies the answer's Set-Cookie headers: a cookie set to
// expire (logout) is forgotten, any other is kept.
func (c *Client) keepCookies(resp *http.Response) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, ck := range resp.Cookies() {
		expired := ck.MaxAge < 0 || (!ck.Expires.IsZero() && ck.Expires.Before(time.Now()))
		if expired || ck.Value == "" {
			delete(c.cookies, ck.Name)
			continue
		}
		c.cookies[ck.Name] = ck.Value
	}
}

// Get sends a GET; the test fails if the request can't be made.
func (c *Client) Get(t testing.TB, path string) *Response {
	t.Helper()
	return c.must(t, http.MethodGet, path, nil)
}

// Post sends a POST with body as JSON (see Send).
func (c *Client) Post(t testing.TB, path string, body any) *Response {
	t.Helper()
	return c.must(t, http.MethodPost, path, body)
}

// Patch sends a PATCH with body as JSON (see Send).
func (c *Client) Patch(t testing.TB, path string, body any) *Response {
	t.Helper()
	return c.must(t, http.MethodPatch, path, body)
}

// Delete sends a DELETE.
func (c *Client) Delete(t testing.TB, path string) *Response {
	t.Helper()
	return c.must(t, http.MethodDelete, path, nil)
}

// must is Send, failing the test on a transport error.
func (c *Client) must(t testing.TB, method, path string, body any) *Response {
	t.Helper()
	r, err := c.Send(method, path, body)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	return r
}

// Expect fails the test unless the answer has the status, showing the
// body; it returns r, so calls chain: fan.Get(t, p).Expect(t, 200).JSON(t, &v).
func (r *Response) Expect(t testing.TB, status int) *Response {
	t.Helper()
	if r.Status != status {
		t.Fatalf("status %d, want %d; body: %s", r.Status, status, r.Body)
	}
	return r
}

// JSON decodes the body into v; the test fails if it isn't JSON of that shape.
func (r *Response) JSON(t testing.TB, v any) {
	t.Helper()
	if err := json.Unmarshal(r.Body, v); err != nil {
		t.Fatalf("decode the body (status %d): %v; body: %s", r.Status, err, r.Body)
	}
}

// Error decodes an error answer's body.
func (r *Response) Error(t testing.TB) APIError {
	t.Helper()
	var body struct {
		Error APIError `json:"error"`
	}
	r.JSON(t, &body)
	if body.Error.Code == "" {
		t.Fatalf("status %d has no error body: %s", r.Status, r.Body)
	}
	return body.Error
}

// ExpectError fails the test unless the answer has the status and the
// error code, and returns the error.
func (r *Response) ExpectError(t testing.TB, status int, code string) APIError {
	t.Helper()
	r.Expect(t, status)
	e := r.Error(t)
	if e.Code != code {
		t.Fatalf("error code %q, want %q; body: %s", e.Code, code, r.Body)
	}
	return e
}
