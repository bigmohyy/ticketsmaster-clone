package catalog

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/apperr"
)

func TestSeatStatus(t *testing.T) {
	open := windowState{publicOpen: true, any: true}
	tests := []struct {
		name         string
		eventStatus  string
		hasTicket    bool
		ticketStatus string
		st           windowState
		want         SeatStatus
	}{
		{"public window open", "published", true, "available", open, SeatAvailable},
		{"public and presale open: public wins", "published", true, "available",
			windowState{publicOpen: true, presaleOpen: true, any: true}, SeatAvailable},
		{"only presale open", "published", true, "available", windowState{presaleOpen: true, any: true}, SeatPresale},
		{"opens later", "published", true, "available", windowState{later: true, any: true}, SeatNotYetOnSale},
		{"presale open, public later: presale now", "published", true, "available",
			windowState{presaleOpen: true, later: true, any: true}, SeatPresale},
		{"every window closed", "published", true, "available", windowState{any: true}, SeatUnavailable},
		{"no window at all (held back)", "published", true, "available", windowState{}, SeatUnavailable},
		{"held", "published", true, "held", open, SeatUnavailable},
		{"sold", "published", true, "sold", open, SeatUnavailable},
		{"no ticket for this seat", "published", false, "", windowState{}, SeatUnavailable},
		{"event cancelled", "cancelled", true, "available", open, SeatUnavailable},
		{"event postponed: sells nothing (6.8)", "postponed", true, "available", open, SeatUnavailable},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := seatStatus(tt.eventStatus, tt.hasTicket, tt.ticketStatus, tt.st); got != tt.want {
				t.Errorf("seatStatus = %q, want %q", got, tt.want)
			}
		})
	}
}

// sectionFixture is like seed event 1's Floor section: release 1 is VIP
// (presale open now, public in 5 days), release 2 is on sale, release 3
// opens in 7 days, release 4 is held back. Seats: A1 VIP, A2 VIP but held,
// B1 on sale, B2 opens later, B3 held back, B4 no ticket.
func sectionFixture() *fakeStore {
	return &fakeStore{
		sales: EventSales{
			EventID: 1, Status: "published", LayoutID: 1,
			Releases: []Release{
				{ID: 1, Name: "Floor VIP Package", Type: "vip", PriceCents: 45000},
				{ID: 2, Name: "Floor Reserved", Type: "standard", PriceCents: 19900},
				{ID: 3, Name: "Lower Level", Type: "standard", PriceCents: 12950},
				{ID: 4, Name: "Production Hold", Type: "standard", PriceCents: 12950},
			},
			Windows: []SaleWindow{
				presale(1, days(-2), days(5)),
				public(1, days(5), days(90)),
				public(2, days(-1), days(90)),
				public(3, days(7), days(90)),
			},
		},
		layout: Layout{ID: 1, Sections: []LayoutSection{
			{ID: 1, Name: "Floor", Rows: []LayoutRow{
				{Label: "A", Seats: []LayoutSeat{{ID: 1, Number: "1", Rating: rating(5)}, {ID: 2, Number: "2", Rating: rating(5)}}},
				{Label: "B", Seats: []LayoutSeat{{ID: 3, Number: "1"}, {ID: 4, Number: "2"}, {ID: 5, Number: "3"}, {ID: 6, Number: "4"}}},
			}},
			{ID: 2, Name: "Lower Level 111", Rows: []LayoutRow{}},
		}},
		tickets: []SectionTicket{
			{TicketID: 11, SeatID: 1, ReleaseID: 1, Status: "available"},
			{TicketID: 12, SeatID: 2, ReleaseID: 1, Status: "held"},
			{TicketID: 13, SeatID: 3, ReleaseID: 2, Status: "available"},
			{TicketID: 14, SeatID: 4, ReleaseID: 3, Status: "available"},
			{TicketID: 15, SeatID: 5, ReleaseID: 4, Status: "available"},
			// seat 6 has no ticket
		},
	}
}

func sectionService(store *fakeStore) *Service {
	return NewService(Sources{Layouts: store, Sections: store, Sales: store, Tickets: store}, func() time.Time { return now })
}

func TestSectionPageShowsEachSeatWithWhatItsStatusAllows(t *testing.T) {
	page, err := sectionService(sectionFixture()).SectionPage(context.Background(), 1, 1)
	if err != nil {
		t.Fatalf("SectionPage: %v", err)
	}
	if page.Name != "Floor" || len(page.Seats) != 6 {
		t.Fatalf("page = %+v", page)
	}

	want := []struct {
		row, number string
		status      SeatStatus
		ticketID    int64 // 0 = must be nil
		price       int64 // 0 = must be nil
	}{
		{"A", "1", SeatPresale, 11, 45000},
		{"A", "2", SeatUnavailable, 0, 0}, // held: looks like any other unavailable seat
		{"B", "1", SeatAvailable, 13, 19900},
		{"B", "2", SeatNotYetOnSale, 0, 12950},
		{"B", "3", SeatUnavailable, 0, 0}, // held back
		{"B", "4", SeatUnavailable, 0, 0}, // no ticket
	}
	for i, w := range want {
		s := page.Seats[i]
		if s.Row != w.row || s.Number != w.number || s.Status != w.status {
			t.Errorf("seat %d = %s%s %s, want %s%s %s", i, s.Row, s.Number, s.Status, w.row, w.number, w.status)
		}
		if (w.ticketID == 0) != (s.TicketID == nil) || (s.TicketID != nil && *s.TicketID != w.ticketID) {
			t.Errorf("seat %s%s ticket_id = %v, want %d", w.row, w.number, s.TicketID, w.ticketID)
		}
		if (w.price == 0) != (s.PriceCents == nil) || (s.PriceCents != nil && *s.PriceCents != w.price) {
			t.Errorf("seat %s%s price = %v, want %d", w.row, w.number, s.PriceCents, w.price)
		}
		if w.status == SeatUnavailable && (s.Release != nil || s.OnSaleAt != nil) {
			t.Errorf("unavailable seat %s%s shows a release or on_sale_at", w.row, w.number)
		}
	}

	// not_yet_on_sale says when its sale opens.
	if s := page.Seats[3]; s.OnSaleAt == nil || !s.OnSaleAt.Equal(days(7)) {
		t.Errorf("B2 on_sale_at = %v, want %v", s.OnSaleAt, days(7))
	}
	if s := page.Seats[0]; s.Release == nil || s.Release.Type != "vip" || s.OnSaleAt != nil {
		t.Errorf("A1 release = %+v, on_sale_at = %v", s.Release, s.OnSaleAt)
	}
}

func TestSectionPageNextStartIsTheEarliestLaterWindow(t *testing.T) {
	store := sectionFixture()
	// Release 3 gets an earlier presale too: it opens (as presale) in 3 days.
	store.sales.Windows = append(store.sales.Windows, presale(3, days(3), days(7)))

	page, err := sectionService(store).SectionPage(context.Background(), 1, 1)
	if err != nil {
		t.Fatal(err)
	}
	if s := page.Seats[3]; s.OnSaleAt == nil || !s.OnSaleAt.Equal(days(3)) {
		t.Errorf("on_sale_at = %v, want the earlier window %v", s.OnSaleAt, days(3))
	}
}

func TestSectionPageCancelledEventHasNothingForSale(t *testing.T) {
	store := sectionFixture()
	store.sales.Status = "cancelled"

	page, err := sectionService(store).SectionPage(context.Background(), 1, 1)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range page.Seats {
		if s.Status != SeatUnavailable {
			t.Errorf("seat %s%s = %s, want unavailable", s.Row, s.Number, s.Status)
		}
	}
}

func TestSectionPageErrors(t *testing.T) {
	dbErr := errors.New("connection refused")
	tests := []struct {
		name      string
		change    func(*fakeStore)
		sectionID int64
		wantErr   error // checked with errors.Is
		wantKind  apperr.Kind
		internal  bool // not an apperr: a 500
	}{
		{"missing event", func(f *fakeStore) { f.salesErr = errEventNotFound }, 1, errEventNotFound, apperr.KindNotFound, false},
		{"draft looks missing", func(f *fakeStore) { f.sales.Status = "draft" }, 1, errEventNotFound, apperr.KindNotFound, false},
		{"section of another layout", func(*fakeStore) {}, 99, errSectionNotFound, apperr.KindNotFound, false},
		{"database down", func(f *fakeStore) { f.ticketsErr = dbErr }, 1, dbErr, 0, true},
		{"seats can't be read", func(f *fakeStore) { f.layoutErr = dbErr }, 1, dbErr, 0, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store := sectionFixture()
			tt.change(store)
			_, err := sectionService(store).SectionPage(context.Background(), 1, tt.sectionID)
			if err == nil {
				t.Fatal("want an error")
			}
			if tt.wantErr != nil && !errors.Is(err, tt.wantErr) {
				t.Errorf("err = %v, want %v", err, tt.wantErr)
			}
			if _, isAppErr := apperr.As(err); tt.internal && isAppErr {
				t.Errorf("err = %v is an apperr; want a plain error (500)", err)
			} else if !tt.internal && !apperr.IsKind(err, tt.wantKind) {
				t.Errorf("err = %v, want kind %v", err, tt.wantKind)
			}
		})
	}
}

func TestSectionPageDoesNotLoadTicketsForAWrongSection(t *testing.T) {
	store := sectionFixture()
	_, _ = sectionService(store).SectionPage(context.Background(), 1, 99)
	if store.calls["SectionTickets"] != 0 {
		t.Error("tickets were loaded for a section that isn't in the event's layout")
	}
}

func TestSectionPageLoadsOnlyItsSection(t *testing.T) {
	store := sectionFixture()
	if _, err := sectionService(store).SectionPage(context.Background(), 1, 1); err != nil {
		t.Fatalf("SectionPage: %v", err)
	}
	if store.calls["Layout"] != 0 || store.calls["LayoutSection"] != 1 {
		t.Errorf("calls = %v; want one LayoutSection and no whole Layout", store.calls)
	}
}

// serveSection sends GET path through a router holding only the section
// route.
func serveSection(t *testing.T, store *fakeStore, path string) *httptest.ResponseRecorder {
	t.Helper()
	r := chi.NewRouter()
	r.Get("/events/{event_id}/sections/{section_id}", NewHandler(sectionService(store)).GetSection)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
	return rec
}

func TestGetSectionRejectsBadIDs(t *testing.T) {
	tests := []struct{ path, code string }{
		{"/events/abc/sections/1", "invalid_event_id"},
		{"/events/0/sections/1", "invalid_event_id"},
		{"/events/1/sections/x", "invalid_section_id"},
		{"/events/1/sections/-3", "invalid_section_id"},
	}
	for _, tt := range tests {
		rec := serveSection(t, sectionFixture(), tt.path)
		if rec.Code != http.StatusBadRequest || errorCode(t, rec) != tt.code {
			t.Errorf("%s: %d %s, want 400 %s", tt.path, rec.Code, rec.Body.String(), tt.code)
		}
	}
}

func TestGetSectionResponse(t *testing.T) {
	rec := serveSection(t, sectionFixture(), "/events/1/sections/1")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d (%s)", rec.Code, rec.Body.String())
	}
	// The handler sets no Cache-Control, so the security middleware's
	// default "no-store" applies (checked in the Postman collection).
	if got := rec.Header().Get("Cache-Control"); got != "" {
		t.Errorf("Cache-Control = %q: statuses must not be cached by browsers", got)
	}

	var body struct {
		EventID   int64            `json:"event_id"`
		SectionID int64            `json:"section_id"`
		Name      string           `json:"name"`
		Currency  string           `json:"currency"`
		Seats     []map[string]any `json:"seats"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("response is not JSON: %v", err)
	}
	if body.EventID != 1 || body.SectionID != 1 || body.Name != "Floor" || body.Currency != "USD" {
		t.Errorf("section fields = %+v", body)
	}

	// An available seat: everything needed to hold it.
	b1 := body.Seats[2]
	if b1["status"] != "available" || b1["ticket_id"] != float64(13) || b1["price"] != float64(19900) {
		t.Errorf("B1 = %v", b1)
	}
	if rel, _ := b1["release"].(map[string]any); rel["release_id"] != float64(2) || rel["type"] != "standard" {
		t.Errorf("B1 release = %v", b1["release"])
	}
	// An unavailable seat: only the seat itself and its status, nothing else.
	a2 := body.Seats[1]
	for _, key := range []string{"ticket_id", "price", "release", "on_sale_at"} {
		if _, present := a2[key]; present {
			t.Errorf("unavailable seat A2 has %q: %v", key, a2)
		}
	}
	if _, present := a2["rating"]; !present {
		t.Error("rating should always be present (null when unknown)")
	}
	// not_yet_on_sale: price and when, but no ticket ID to hold.
	b2 := body.Seats[3]
	if b2["on_sale_at"] == nil || b2["ticket_id"] != nil {
		t.Errorf("B2 = %v, want on_sale_at and no ticket_id", b2)
	}
}

func TestGetSectionNotFound(t *testing.T) {
	rec := serveSection(t, sectionFixture(), "/events/1/sections/99")
	if rec.Code != http.StatusNotFound || errorCode(t, rec) != "section_not_found" {
		t.Errorf("got %d %s, want 404 section_not_found", rec.Code, rec.Body.String())
	}
}
