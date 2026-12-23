package catalog

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
)

// fakeStore is a Store returning fixed data or errors, and counting how
// often each method was called (to check the cache spares the database).
type fakeStore struct {
	layout     Layout
	layoutErr  error
	sales      EventSales
	salesErr   error
	tickets    []SectionTicket
	ticketsErr error
	calls      map[string]int
}

func (f *fakeStore) count(method string) {
	if f.calls == nil {
		f.calls = map[string]int{}
	}
	f.calls[method]++
}

func (f *fakeStore) Layout(context.Context, int64) (Layout, error) {
	f.count("Layout")
	return f.layout, f.layoutErr
}

// LayoutSection picks the section out of f.layout, like the query does
// with its layout_id condition.
func (f *fakeStore) LayoutSection(_ context.Context, _, sectionID int64) (LayoutSection, error) {
	f.count("LayoutSection")
	if f.layoutErr != nil {
		return LayoutSection{}, f.layoutErr
	}
	for _, s := range f.layout.Sections {
		if s.ID == sectionID {
			return s, nil
		}
	}
	return LayoutSection{}, errSectionNotFound
}

func (f *fakeStore) EventSales(context.Context, int64) (EventSales, error) {
	f.count("EventSales")
	return f.sales, f.salesErr
}

func (f *fakeStore) SectionTickets(context.Context, int64, int64) ([]SectionTicket, error) {
	f.count("SectionTickets")
	return f.tickets, f.ticketsErr
}

// fakeCache is an in-memory Cache. getErr and setErr make it act like a
// Redis that is down. setManyErr makes SetMany fail partway: it stores
// every value and still returns the error, the worst case of a pipeline
// whose answer was lost.
type fakeCache struct {
	data         map[string][]byte
	ttls         map[string]time.Duration // time left per key
	getErr       error
	setErr       error
	setManyErr   error
	setCalls     int // calls to Set, failed ones included
	setManyCalls int // round trips used by SetMany
}

func newFakeCache() *fakeCache { return &fakeCache{data: map[string][]byte{}} }

func (c *fakeCache) Get(_ context.Context, key string) ([]byte, bool, error) {
	if c.getErr != nil {
		return nil, false, c.getErr
	}
	v, ok := c.data[key]
	return v, ok, nil
}

func (c *fakeCache) Set(_ context.Context, key string, value []byte, ttl time.Duration) error {
	c.setCalls++
	if c.setErr != nil {
		return c.setErr
	}
	c.data[key] = value
	c.setTTL(key, ttl)
	return nil
}

func (c *fakeCache) SetMany(_ context.Context, values map[string][]byte, ttl time.Duration) error {
	if c.setErr != nil {
		return c.setErr
	}
	c.setManyCalls++
	for k, v := range values {
		c.data[k] = v
		c.setTTL(k, ttl)
	}
	return c.setManyErr
}

// TTL returns the time left as stored by Set/SetMany (or set by a test):
// the fake's clock never moves.
func (c *fakeCache) TTL(_ context.Context, key string) (time.Duration, bool, error) {
	if c.getErr != nil {
		return 0, false, c.getErr
	}
	_, ok := c.data[key]
	return c.ttls[key], ok, nil
}

func (c *fakeCache) setTTL(key string, ttl time.Duration) {
	if c.ttls == nil {
		c.ttls = map[string]time.Duration{}
	}
	c.ttls[key] = ttl
}

func rating(n int) *int { return &n }

// testLayout is a small layout: one section, two rows, a seat with no rating.
func testLayout() Layout {
	return Layout{
		ID: 1, VenueID: 1, Name: "Concert - End Stage", ImagePath: "layouts/x.png", Public: true,
		Sections: []LayoutSection{{
			ID: 1, Name: "Floor",
			Rows: []LayoutRow{
				{Label: "A", Seats: []LayoutSeat{{ID: 1, Number: "1", Rating: rating(5)}, {ID: 2, Number: "2", Rating: rating(5)}}},
				{Label: "B", Seats: []LayoutSeat{{ID: 3, Number: "1", Rating: nil}}},
			},
		}},
	}
}

// serveLayout sends GET path, with an optional If-None-Match, through a
// router holding only the layout route.
func serveLayout(t *testing.T, store *fakeStore, path, ifNoneMatch string) *httptest.ResponseRecorder {
	t.Helper()
	r := chi.NewRouter()
	svc := NewService(Sources{Layouts: store}, func() time.Time { return now })
	r.Get("/layouts/{layout_id}", NewHandler(svc).GetLayout)

	req := httptest.NewRequest(http.MethodGet, path, nil)
	if ifNoneMatch != "" {
		req.Header.Set("If-None-Match", ifNoneMatch)
	}
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	return rec
}

func TestGetLayoutRejectsBadIDs(t *testing.T) {
	for _, id := range []string{"abc", "0", "-1"} {
		rec := serveLayout(t, &fakeStore{}, "/layouts/"+id, "")
		if rec.Code != http.StatusBadRequest || errorCode(t, rec) != "invalid_layout_id" {
			t.Errorf("/layouts/%s: %d %s, want 400 invalid_layout_id", id, rec.Code, rec.Body.String())
		}
	}
}

func TestGetLayoutNotFound(t *testing.T) {
	rec := serveLayout(t, &fakeStore{layoutErr: errLayoutNotFound}, "/layouts/9", "")
	if rec.Code != http.StatusNotFound || errorCode(t, rec) != "layout_not_found" {
		t.Errorf("got %d %s, want 404 layout_not_found", rec.Code, rec.Body.String())
	}
}

func TestGetLayoutResponse(t *testing.T) {
	rec := serveLayout(t, &fakeStore{layout: testLayout()}, "/layouts/1", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d (%s)", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("Cache-Control"); got != "public, max-age=3600" {
		t.Errorf("Cache-Control = %q, want public, max-age=3600", got)
	}

	var body struct {
		LayoutID  int64  `json:"layout_id"`
		Name      string `json:"name"`
		VenueID   int64  `json:"venue_id"`
		ImagePath string `json:"image_path"`
		Sections  []struct {
			SectionID int64  `json:"section_id"`
			Name      string `json:"name"`
			Rows      []struct {
				Label string `json:"label"`
				Seats []struct {
					SeatID int64  `json:"seat_id"`
					Number string `json:"number"`
					Rating *int   `json:"rating"`
				} `json:"seats"`
			} `json:"rows"`
		} `json:"sections"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("response is not JSON: %v", err)
	}
	if body.LayoutID != 1 || body.Name != "Concert - End Stage" || body.VenueID != 1 || body.ImagePath != "layouts/x.png" {
		t.Errorf("layout fields = %+v", body)
	}
	rows := body.Sections[0].Rows
	if len(rows) != 2 || rows[0].Label != "A" || len(rows[0].Seats) != 2 {
		t.Fatalf("rows = %+v", rows)
	}
	if s := rows[0].Seats[1]; s.SeatID != 2 || s.Number != "2" || s.Rating == nil || *s.Rating != 5 {
		t.Errorf("seat A2 = %+v", s)
	}
	if rows[1].Seats[0].Rating != nil {
		t.Errorf("seat B1 rating = %v, want null", *rows[1].Seats[0].Rating)
	}
}

func TestGetLayoutAnswers304ToAnUpToDateClient(t *testing.T) {
	first := serveLayout(t, &fakeStore{layout: testLayout()}, "/layouts/1", "")
	etag := first.Header().Get("ETag")
	if etag == "" {
		t.Fatal("no ETag on the first response")
	}

	again := serveLayout(t, &fakeStore{layout: testLayout()}, "/layouts/1", etag)
	if again.Code != http.StatusNotModified || again.Body.Len() != 0 {
		t.Errorf("got %d with %d bytes, want 304 with no body", again.Code, again.Body.Len())
	}
}

// A layout no event fans can see uses (a draft's, or unused) answers 404,
// like a missing one (docs/api-design.md 6.5, decision 5).
func TestGetLayoutHidesALayoutFansCantSee(t *testing.T) {
	hidden := testLayout()
	hidden.Public = false
	rec := serveLayout(t, &fakeStore{layout: hidden}, "/layouts/1", "")
	if rec.Code != http.StatusNotFound || errorCode(t, rec) != "layout_not_found" {
		t.Errorf("got %d %s, want 404 layout_not_found", rec.Code, rec.Body.String())
	}
}
