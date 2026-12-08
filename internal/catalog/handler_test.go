package catalog

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
)

// serve sends GET path through a router holding only the event page route,
// so chi fills in {event_id} exactly as in the real server.
func serve(t *testing.T, f fakeEvents, path string) *httptest.ResponseRecorder {
	t.Helper()
	r := chi.NewRouter()
	r.Get("/events/{event_id}", NewHandler(newTestService(f)).GetEvent)

	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
	return rec
}

func TestGetEventRejectsBadIDs(t *testing.T) {
	for _, id := range []string{"abc", "0", "-1", "1.5", "99999999999999999999"} {
		rec := serve(t, fakeEvents{}, "/events/"+id)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("/events/%s: status = %d, want 400", id, rec.Code)
		}
		if code := errorCode(t, rec); code != "invalid_event_id" {
			t.Errorf("/events/%s: code = %q, want invalid_event_id", id, code)
		}
	}
}

func TestGetEventNotFound(t *testing.T) {
	rec := serve(t, fakeEvents{err: errEventNotFound}, "/events/999")

	if rec.Code != http.StatusNotFound {
		t.Errorf("status = %d, want 404", rec.Code)
	}
	if code := errorCode(t, rec); code != "event_not_found" {
		t.Errorf("code = %q, want event_not_found", code)
	}
}

func TestGetEventResponse(t *testing.T) {
	start := time.Date(2027, 1, 30, 0, 30, 0, 0, time.UTC)
	f := fakeEvents{data: EventData{
		Event: Event{
			ID: 1, Name: "Concert", Status: "published", TicketLimit: 6,
			StartsAt: start, EndsAt: start.Add(4 * time.Hour), LayoutID: 1,
			Venue:       Venue{ID: 1, Name: "Arena", City: "City", Country: "Country"},
			Category:    Category{ID: 1, Name: "Concerts"},
			Subcategory: Category{ID: 3, Name: "Heavy Metal"},
		},
		Performers: []Performer{{ID: 1, Name: "Band"}},
		// No matches: must still be sent as [], not null.
		Releases:  []ReleaseStock{stock(1, 12950, 3)},
		Windows:   []SaleWindow{public(1, days(-1), days(30))},
		HoldTerms: &HoldTerms{Rush: true, Duration: 5 * time.Minute},
	}}

	rec := serve(t, f, "/events/1")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (%s)", rec.Code, rec.Body.String())
	}

	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("response is not JSON: %v", err)
	}
	// JSON numbers decode as float64.
	want := map[string]any{
		"event_id":    float64(1),
		"name":        "Concert",
		"status":      "published",
		"sale_status": "on_sale",
		"currency":    "USD",
		"min_price":   float64(12950),
		"max_price":   float64(12950),
		"presale_at":  nil,
		"starts_at":   "2027-01-30T00:30:00Z",
		// How a hold created now would be (4.2).
		"rush":                  true,
		"hold_duration_seconds": float64(300),
	}
	for key, value := range want {
		if body[key] != value {
			t.Errorf("%s = %#v, want %#v", key, body[key], value)
		}
	}
	// Unknown terms (the lookup failed) go out as null.
	f.data.HoldTerms = nil
	rec = serve(t, f, "/events/1")
	var unknown map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &unknown); err != nil || rec.Code != http.StatusOK {
		t.Fatalf("unknown terms: %d, %v", rec.Code, err)
	}
	for _, key := range []string{"rush", "hold_duration_seconds"} {
		if v, ok := unknown[key]; !ok || v != nil {
			t.Errorf("unknown terms: %s = %#v (present %v); want null", key, v, ok)
		}
	}
	if matches, ok := body["matches"].([]any); !ok || len(matches) != 0 {
		t.Errorf("matches = %#v, want an empty array", body["matches"])
	}
	venue, _ := body["venue"].(map[string]any)
	if venue["venue_id"] != float64(1) || venue["name"] != "Arena" {
		t.Errorf("venue = %#v", body["venue"])
	}
}

// errorCode returns the "code" of an error response.
func errorCode(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	var body struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("response is not JSON: %v (%s)", err, rec.Body.String())
	}
	return body.Error.Code
}
