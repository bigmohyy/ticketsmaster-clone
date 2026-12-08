package checkout

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/apperr"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/httpx"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/reqctx"
)

func TestCreateHoldRequestValidate(t *testing.T) {
	code := func(s string) *string { return &s }
	many := make([]int64, maxTicketsPerRequest+1)
	for i := range many {
		many[i] = int64(i + 1)
	}
	tests := []struct {
		name string
		req  createHoldRequest
		bad  []string // the fields reported, none when valid
	}{
		{"valid", createHoldRequest{EventID: 1, TicketIDs: []int64{3, 1}}, nil},
		{"valid with a code", createHoldRequest{EventID: 1, TicketIDs: []int64{3}, PresaleCode: code("FANS")}, nil},
		{"the most tickets", createHoldRequest{EventID: 1, TicketIDs: many[:maxTicketsPerRequest]}, nil},
		{"no event", createHoldRequest{TicketIDs: []int64{1}}, []string{"event_id"}},
		{"negative event", createHoldRequest{EventID: -1, TicketIDs: []int64{1}}, []string{"event_id"}},
		{"no tickets", createHoldRequest{EventID: 1}, []string{"ticket_ids"}},
		{"empty tickets", createHoldRequest{EventID: 1, TicketIDs: []int64{}}, []string{"ticket_ids"}},
		{"too many tickets", createHoldRequest{EventID: 1, TicketIDs: many}, []string{"ticket_ids"}},
		{"a zero ticket", createHoldRequest{EventID: 1, TicketIDs: []int64{1, 0}}, []string{"ticket_ids"}},
		{"a duplicate", createHoldRequest{EventID: 1, TicketIDs: []int64{2, 1, 2}}, []string{"ticket_ids"}},
		{"an empty code", createHoldRequest{EventID: 1, TicketIDs: []int64{1}, PresaleCode: code("")}, []string{"presale_code"}},
		{"a code too long", createHoldRequest{EventID: 1, TicketIDs: []int64{1}, PresaleCode: code(strings.Repeat("é", maxPresaleCodeLength+1))}, []string{"presale_code"}},
		{"the longest code", createHoldRequest{EventID: 1, TicketIDs: []int64{1}, PresaleCode: code(strings.Repeat("é", maxPresaleCodeLength))}, nil},
		{"everything wrong, reported together", createHoldRequest{PresaleCode: code("")}, []string{"event_id", "ticket_ids", "presale_code"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.req.Validate()
			if tc.bad == nil {
				if err != nil {
					t.Errorf("Validate() = %v; want nil", err)
				}
				return
			}
			e, ok := apperr.As(err)
			if !ok || e.Code != "validation_failed" || len(e.Fields) != len(tc.bad) {
				t.Fatalf("Validate() = %v; want validation_failed on %v", err, tc.bad)
			}
			for _, f := range tc.bad {
				if e.Fields[f] == "" {
					t.Errorf("fields %v; want %q among them", e.Fields, f)
				}
			}
		})
	}
}

// The endpoints through a router like the server's (RequireUser's part is
// played by putting the fan in the context): the status codes, the
// Location header and the JSON the API promises.
func TestHoldEndpoints(t *testing.T) {
	tx := testTx(t)
	f := newFixture(t, tx, 3)
	fan, other := f.user(t, tx, "fan"), f.user(t, tx, "other")
	h := NewHandler(newTestService(t, tx))
	router := chi.NewRouter()
	router.Post("/api/v1/holds", h.CreateHold)
	router.Get("/api/v1/holds/{hold_id}", h.GetHold)
	router.Delete("/api/v1/holds/{hold_id}", h.ReleaseHold)
	send := func(userID int64, method, path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		if userID != 0 {
			req = req.WithContext(reqctx.WithUserID(req.Context(), userID))
		}
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		return rec
	}
	body := func(ids ...int64) string {
		parts := make([]string, len(ids))
		for i, id := range ids {
			parts[i] = strconv.FormatInt(id, 10)
		}
		return `{"event_id":` + strconv.FormatInt(f.eventID, 10) + `,"ticket_ids":[` + strings.Join(parts, ",") + `]}`
	}

	if rec := send(0, http.MethodPost, "/api/v1/holds", body(f.tickets[0])); rec.Code != http.StatusUnauthorized {
		t.Errorf("POST without a fan: %d; want 401", rec.Code)
	}
	if rec := send(fan, http.MethodPost, "/api/v1/holds", `{"event_id":1,"ticket_ids":[1],"seats":2}`); rec.Code != http.StatusBadRequest {
		t.Errorf("POST with an unknown field: %d; want 400", rec.Code)
	}

	rec := send(fan, http.MethodPost, "/api/v1/holds", body(f.tickets[1], f.tickets[0]))
	if rec.Code != http.StatusCreated {
		t.Fatalf("POST: %d %s; want 201", rec.Code, rec.Body)
	}
	var created holdResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	if loc := rec.Header().Get("Location"); loc != "/api/v1/holds/"+strconv.FormatInt(created.HoldID, 10) {
		t.Errorf("Location = %q; want the hold's URL", loc)
	}
	if created.Status != "active" || created.Currency != "USD" || created.Total != 10000 || len(created.Tickets) != 2 ||
		created.Tickets[0].TicketID != f.tickets[0] || created.Tickets[0].Price != 5000 || created.ExpiresAt.Location().String() != "UTC" {
		t.Errorf("POST body = %s", rec.Body)
	}
	for _, key := range []string{`"hold_id":`, `"event_id":`, `"expires_at":"`, `"rush":false`, `"section":{"section_id":`, `"name":"S"`, `"row":"A"`, `"number":"1"`, `"price":5000`, `"release":{"release_id":`, `"type":"standard"`} {
		if !strings.Contains(rec.Body.String(), key) {
			t.Errorf("POST body %s; want %s in it", rec.Body, key)
		}
	}
	holdPath := "/api/v1/holds/" + strconv.FormatInt(created.HoldID, 10)

	// A second POST: 409 with the hold's ID in details.
	rec = send(fan, http.MethodPost, "/api/v1/holds", body(f.tickets[2]))
	if want := `"details":{"hold_id":` + strconv.FormatInt(created.HoldID, 10) + `}`; rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), want) {
		t.Errorf("a second POST: %d %s; want 409 with %s", rec.Code, rec.Body, want)
	}
	// Another fan, a taken seat: 409 listing it.
	rec = send(other, http.MethodPost, "/api/v1/holds", body(f.tickets[0], f.tickets[2]))
	if want := `"details":{"unavailable_ticket_ids":[` + strconv.FormatInt(f.tickets[0], 10) + `]}`; rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), want) {
		t.Errorf("a taken seat: %d %s; want 409 with %s", rec.Code, rec.Body, want)
	}

	if rec := send(fan, http.MethodGet, holdPath, ""); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"total":10000`) {
		t.Errorf("GET: %d %s; want 200 and the hold", rec.Code, rec.Body)
	}
	if rec := send(other, http.MethodGet, holdPath, ""); rec.Code != http.StatusNotFound {
		t.Errorf("GET by another fan: %d; want 404", rec.Code)
	}
	for _, bad := range []string{"0", "-1", "x", "99999999999999999999"} {
		if rec := send(fan, http.MethodGet, "/api/v1/holds/"+bad, ""); rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "invalid_hold_id") {
			t.Errorf("GET /holds/%s: %d %s; want 400 invalid_hold_id", bad, rec.Code, rec.Body)
		}
	}

	if rec := send(other, http.MethodDelete, holdPath, ""); rec.Code != http.StatusNotFound {
		t.Errorf("DELETE by another fan: %d; want 404", rec.Code)
	}
	for i := range 2 { // the second is a repeat
		if rec := send(fan, http.MethodDelete, holdPath, ""); rec.Code != http.StatusNoContent || rec.Body.Len() != 0 {
			t.Errorf("DELETE #%d: %d %q; want 204, no body", i+1, rec.Code, rec.Body)
		}
	}
	if rec := send(fan, http.MethodGet, holdPath, ""); rec.Code != http.StatusGone || !strings.Contains(rec.Body.String(), "hold_released") {
		t.Errorf("GET after DELETE: %d %s; want 410 hold_released", rec.Code, rec.Body)
	}
	if status, _ := ticketState(t, tx, f.tickets[0]); status != "available" {
		t.Errorf("after DELETE the seat is %s", status)
	}
}

func TestUpdateHoldRequestValidate(t *testing.T) {
	code := func(s string) *string { return &s }
	many := make([]int64, maxTicketsPerRequest+1)
	for i := range many {
		many[i] = int64(i + 1)
	}
	tests := []struct {
		name string
		req  updateHoldRequest
		bad  []string
	}{
		{"add", updateHoldRequest{AddTicketIDs: []int64{1}}, nil},
		{"remove", updateHoldRequest{RemoveTicketIDs: []int64{1}}, nil},
		{"swap with a code", updateHoldRequest{AddTicketIDs: []int64{2}, RemoveTicketIDs: []int64{1}, PresaleCode: code("FANS")}, nil},
		{"nothing", updateHoldRequest{}, []string{"add_ticket_ids"}},
		{"empty lists", updateHoldRequest{AddTicketIDs: []int64{}, RemoveTicketIDs: []int64{}}, []string{"add_ticket_ids"}},
		{"a ticket in both", updateHoldRequest{AddTicketIDs: []int64{1, 2}, RemoveTicketIDs: []int64{3, 2}}, []string{"remove_ticket_ids"}},
		{"a duplicate to add", updateHoldRequest{AddTicketIDs: []int64{1, 1}}, []string{"add_ticket_ids"}},
		{"a zero to remove", updateHoldRequest{RemoveTicketIDs: []int64{0}}, []string{"remove_ticket_ids"}},
		{"too many to add", updateHoldRequest{AddTicketIDs: many}, []string{"add_ticket_ids"}},
		{"an empty code", updateHoldRequest{AddTicketIDs: []int64{1}, PresaleCode: code("")}, []string{"presale_code"}},
		{"all wrong together", updateHoldRequest{AddTicketIDs: []int64{-1}, RemoveTicketIDs: []int64{2, 2}, PresaleCode: code("")}, []string{"add_ticket_ids", "remove_ticket_ids", "presale_code"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.req.Validate()
			if tc.bad == nil {
				if err != nil {
					t.Errorf("Validate() = %v; want nil", err)
				}
				return
			}
			e, ok := apperr.As(err)
			if !ok || e.Code != "validation_failed" || len(e.Fields) != len(tc.bad) {
				t.Fatalf("Validate() = %v; want validation_failed on %v", err, tc.bad)
			}
			for _, f := range tc.bad {
				if e.Fields[f] == "" {
					t.Errorf("fields %v; want %q among them", e.Fields, f)
				}
			}
		})
	}
}

// The add/remove overlap is reported with remove_ticket_ids' other
// problem, in one message, so one round shows both.
func TestUpdateHoldRequestOverlapWithAnotherProblem(t *testing.T) {
	err := updateHoldRequest{AddTicketIDs: []int64{2}, RemoveTicketIDs: []int64{2, 2}}.Validate()
	e, ok := apperr.As(err)
	if !ok || len(e.Fields) != 1 {
		t.Fatalf("Validate() = %v; want one field", err)
	}
	if msg := e.Fields["remove_ticket_ids"]; !strings.Contains(msg, "twice") || !strings.Contains(msg, "add_ticket_ids lists") {
		t.Errorf("remove_ticket_ids = %q; want the duplicate and the overlap both", msg)
	}
}

// Lists over maxTicketsPerRequest are refused for their length, and not
// compared with each other: the overlap check's work stays bounded.
func TestUpdateHoldRequestOverlapOfOversizedLists(t *testing.T) {
	many := make([]int64, maxTicketsPerRequest+1)
	for i := range many {
		many[i] = int64(i + 1)
	}
	e, ok := apperr.As(updateHoldRequest{AddTicketIDs: many, RemoveTicketIDs: many}.Validate())
	if !ok || len(e.Fields) != 2 {
		t.Fatalf("Validate() = %v; want both lists reported", e)
	}
	for _, f := range []string{"add_ticket_ids", "remove_ticket_ids"} {
		if msg := e.Fields[f]; !strings.Contains(msg, "at most") || strings.Contains(msg, "add_ticket_ids lists") {
			t.Errorf("%s = %q; want the length only", f, msg)
		}
	}
	if !overlap(many[:maxTicketsPerRequest], many[maxTicketsPerRequest-1:maxTicketsPerRequest]) {
		t.Error("lists at the most: overlap not found")
	}
}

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

// POST and PATCH refuse a body over maxBodyBytes (400 body_too_large)
// after reading at most maxBodyBytes+1 bytes of it; the largest valid body
// fits.
func TestHoldBodyLimit(t *testing.T) {
	router := chi.NewRouter()
	h := NewHandler(nil) // never reached: the body is refused first
	router.Post("/api/v1/holds", h.CreateHold)
	router.Patch("/api/v1/holds/{hold_id}", h.UpdateHold)
	huge := `{"add_ticket_ids":[` + strings.Repeat("1,", 1<<20) + `1]}` // 2 MB
	for _, tc := range []struct{ method, path string }{
		{http.MethodPost, "/api/v1/holds"},
		{http.MethodPatch, "/api/v1/holds/1"},
	} {
		body := &countingReader{r: strings.NewReader(huge)}
		req := httptest.NewRequest(tc.method, tc.path, body)
		req.Header.Set("Content-Type", "application/json")
		req = req.WithContext(reqctx.WithUserID(req.Context(), 1))
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "body_too_large") {
			t.Errorf("%s: %d %s; want 400 body_too_large", tc.method, rec.Code, rec.Body)
		}
		if body.n > maxBodyBytes+1 { // the one extra byte says it is over
			t.Errorf("%s read %d bytes of the body; want at most maxBodyBytes+1 (%d)", tc.method, body.n, maxBodyBytes+1)
		}
	}

	// The largest valid PATCH: both lists full of 19-digit IDs, and the
	// longest presale code with every character escaped.
	ids := func(start int64) string {
		parts := make([]string, maxTicketsPerRequest)
		for i := range parts {
			parts[i] = strconv.FormatInt(start+int64(i), 10)
		}
		return "[" + strings.Join(parts, ", ") + "]"
	}
	// U+1F39F (a ticket) escaped as a UTF-16 pair: 12 bytes for 1 character.
	escapedTicket := strings.Join([]string{"", "ud83c", "udf9f"}, string(rune(0x5c)))
	largest := `{"add_ticket_ids": ` + ids(1e18) + `, "remove_ticket_ids": ` + ids(2e18) +
		`, "presale_code": "` + strings.Repeat(escapedTicket, maxPresaleCodeLength) + `"}`
	req := httptest.NewRequest(http.MethodPatch, "/", strings.NewReader(largest))
	req.Header.Set("Content-Type", "application/json")
	if _, err := httpx.DecodeJSONMax[updateHoldRequest](httptest.NewRecorder(), req, maxBodyBytes); err != nil {
		t.Errorf("the largest valid body (%d bytes): %v; want accepted", len(largest), err)
	}
}

// A rush hold says so over HTTP: "rush": true in POST's 201 and in GET's
// 200 (the event's window opened just now: the time rule).
func TestHoldEndpointsSayRush(t *testing.T) {
	tx := testTx(t)
	f := newFixture(t, tx, 1)
	f.openWindowAgo(t, tx, time.Second, time.Hour, "")
	fan := f.user(t, tx, "fan")
	h := NewHandler(newTestService(t, tx))
	router := chi.NewRouter()
	router.Post("/api/v1/holds", h.CreateHold)
	router.Get("/api/v1/holds/{hold_id}", h.GetHold)
	send := func(method, path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		req = req.WithContext(reqctx.WithUserID(req.Context(), fan))
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		return rec
	}

	rec := send(http.MethodPost, "/api/v1/holds", `{"event_id":`+strconv.FormatInt(f.eventID, 10)+`,"ticket_ids":[`+strconv.FormatInt(f.tickets[0], 10)+`]}`)
	if rec.Code != http.StatusCreated || !strings.Contains(rec.Body.String(), `"rush":true`) {
		t.Fatalf("POST: %d %s; want 201 with \"rush\":true", rec.Code, rec.Body)
	}
	if rec := send(http.MethodGet, rec.Header().Get("Location"), ""); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"rush":true`) {
		t.Errorf("GET: %d %s; want 200 with \"rush\":true", rec.Code, rec.Body)
	}
}

// PATCH through a router: 200 with the changed hold, 400 for a bad ID or
// body, 404 for another fan's hold, 409 with details.
func TestUpdateHoldEndpoint(t *testing.T) {
	tx := testTx(t)
	f := newFixture(t, tx, 4)
	fan, other := f.user(t, tx, "fan"), f.user(t, tx, "other")
	id := rawHold(t, tx, fan, f.eventID, testDuration, f.tickets[0])
	rawHold(t, tx, other, f.eventID, testDuration, f.tickets[3])
	router := chi.NewRouter()
	router.Patch("/api/v1/holds/{hold_id}", NewHandler(newTestService(t, tx)).UpdateHold)
	path := "/api/v1/holds/" + strconv.FormatInt(id, 10)
	send := func(userID int64, path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPatch, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req = req.WithContext(reqctx.WithUserID(req.Context(), userID))
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		return rec
	}
	ids := func(list ...int64) string {
		parts := make([]string, len(list))
		for i, id := range list {
			parts[i] = strconv.FormatInt(id, 10)
		}
		return "[" + strings.Join(parts, ",") + "]"
	}

	rec := send(fan, path, `{"add_ticket_ids":`+ids(f.tickets[1], f.tickets[2])+`,"remove_ticket_ids":`+ids(f.tickets[0])+`}`)
	var got holdResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil || rec.Code != http.StatusOK || got.HoldID != id || len(got.Tickets) != 2 || got.Total != 10000 {
		t.Errorf("PATCH: %d %s; want 200 with tickets 1 and 2", rec.Code, rec.Body)
	}
	if rec := send(fan, path, `{}`); rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "validation_failed") {
		t.Errorf("an empty PATCH: %d %s; want 400 validation_failed", rec.Code, rec.Body)
	}
	if rec := send(fan, "/api/v1/holds/x", `{"add_ticket_ids":[1]}`); rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "invalid_hold_id") {
		t.Errorf("a bad hold ID: %d %s; want 400 invalid_hold_id", rec.Code, rec.Body)
	}
	if rec := send(other, path, `{"add_ticket_ids":`+ids(f.tickets[0])+`}`); rec.Code != http.StatusNotFound {
		t.Errorf("another fan's hold: %d; want 404", rec.Code)
	}
	rec = send(fan, path, `{"add_ticket_ids":`+ids(f.tickets[3])+`}`)
	if want := `"details":{"unavailable_ticket_ids":` + ids(f.tickets[3]) + `}`; rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), want) {
		t.Errorf("a taken ticket: %d %s; want 409 with %s", rec.Code, rec.Body, want)
	}
}
