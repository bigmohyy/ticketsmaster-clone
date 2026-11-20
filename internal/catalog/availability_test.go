package catalog

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/apperr"
)

// fakeAvailability returns fixed results and records the last query.
type fakeAvailability struct {
	sections    []SectionAvailability
	tickets     []BuyableTicket
	err         error
	lastSummary AvailabilityQuery
	lastPage    TicketPageQuery
}

func (f *fakeAvailability) SectionAvailability(_ context.Context, q AvailabilityQuery) ([]SectionAvailability, error) {
	f.lastSummary = q
	return f.sections, f.err
}

func (f *fakeAvailability) BuyableTickets(_ context.Context, q TicketPageQuery) ([]BuyableTicket, error) {
	f.lastPage = q
	tickets := f.tickets
	if len(tickets) > q.Limit {
		tickets = tickets[:q.Limit]
	}
	return tickets, f.err
}

func availabilityService(sales EventSales, avail *fakeAvailability) *Service {
	store := &fakeStore{sales: sales}
	return NewService(Sources{Sales: store, Availability: avail}, func() time.Time { return now })
}

var publishedEvent = EventSales{EventID: 1, Status: "published", LayoutID: 7, TicketLimit: 6}

func ticket(id, price int64, rating *int) BuyableTicket {
	return BuyableTicket{TicketID: id, PriceCents: price, Rating: rating}
}

// ---- Service ----

func TestSectionsSummaryPassesTheLayoutTimeAndFilters(t *testing.T) {
	avail := &fakeAvailability{sections: []SectionAvailability{{SectionID: 1, Name: "Floor", AvailableTickets: 3}}}
	lowest := int64(10000)
	f := TicketFilters{MinPriceCents: &lowest, Quantity: 2, ReleaseType: "vip"}

	got, err := availabilityService(publishedEvent, avail).SectionsSummary(context.Background(), 1, f)
	if err != nil {
		t.Fatalf("SectionsSummary: %v", err)
	}
	if got.EventID != 1 || len(got.Sections) != 1 {
		t.Errorf("summary = %+v", got)
	}
	q := avail.lastSummary
	if q.EventID != 1 || q.LayoutID != 7 || !q.Now.Equal(now) || q.Filters.Quantity != 2 || q.Filters.ReleaseType != "vip" {
		t.Errorf("query = %+v", q)
	}
}

func TestAvailabilityRules(t *testing.T) {
	tests := []struct {
		name     string
		sales    EventSales
		salesErr error
		quantity int
		wantCode string
	}{
		{"draft looks missing", EventSales{Status: "draft", TicketLimit: 6}, nil, 0, "event_not_found"},
		{"missing event", EventSales{}, errEventNotFound, 0, "event_not_found"},
		{"quantity above the ticket limit", publishedEvent, nil, 7, "quantity_above_limit"},
		{"quantity at the limit is fine", publishedEvent, nil, 6, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store := &fakeStore{sales: tt.sales, salesErr: tt.salesErr}
			svc := NewService(Sources{Sales: store, Availability: &fakeAvailability{}}, func() time.Time { return now })
			f := TicketFilters{Quantity: tt.quantity}

			_, sumErr := svc.SectionsSummary(context.Background(), 1, f)
			_, listErr := svc.TicketList(context.Background(), 1, TicketListQuery{Filters: f, Sort: SortPrice, Limit: 20})
			for name, err := range map[string]error{"summary": sumErr, "list": listErr} {
				e, _ := apperr.As(err)
				switch {
				case tt.wantCode == "" && err != nil:
					t.Errorf("%s: unexpected error %v", name, err)
				case tt.wantCode != "" && (e == nil || e.Code != tt.wantCode):
					t.Errorf("%s: err = %v, want code %s", name, err, tt.wantCode)
				}
			}
		})
	}
}

func TestTicketListPagesWithACursor(t *testing.T) {
	avail := &fakeAvailability{tickets: []BuyableTicket{
		ticket(1, 100, nil), ticket(2, 200, rating(4)), ticket(3, 300, nil),
	}}
	svc := availabilityService(publishedEvent, avail)

	page, err := svc.TicketList(context.Background(), 1, TicketListQuery{Sort: SortBest, Limit: 2})
	if err != nil {
		t.Fatalf("TicketList: %v", err)
	}
	// It asks for one more than the page, to know whether there is a next one.
	if avail.lastPage.Limit != 3 || avail.lastPage.After != nil {
		t.Errorf("first page query = %+v", avail.lastPage)
	}
	if len(page.Tickets) != 2 || page.NextCursor == "" {
		t.Fatalf("page = %+v, want 2 tickets and a cursor", page)
	}

	// The cursor carries the last ticket's sort keys back to the repository.
	if _, err := svc.TicketList(context.Background(), 1, TicketListQuery{Sort: SortBest, Limit: 2, Cursor: page.NextCursor}); err != nil {
		t.Fatalf("second page: %v", err)
	}
	after := avail.lastPage.After
	if after == nil || after.TicketID != 2 || after.PriceCents != 200 || after.RatingKey != 4 || after.Sort != SortBest {
		t.Errorf("after = %+v, want ticket 2's keys", after)
	}
}

func TestTicketListLastPageHasNoCursor(t *testing.T) {
	avail := &fakeAvailability{tickets: []BuyableTicket{ticket(1, 100, nil), ticket(2, 200, nil)}}
	page, err := availabilityService(publishedEvent, avail).TicketList(context.Background(), 1, TicketListQuery{Sort: SortPrice, Limit: 2})
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Tickets) != 2 || page.NextCursor != "" {
		t.Errorf("page = %+v, want 2 tickets and no cursor", page)
	}
}

func TestTicketListRefusesAForeignCursor(t *testing.T) {
	svc := availabilityService(publishedEvent, &fakeAvailability{})
	tests := map[string]string{
		"garbage":       "not-a-cursor",
		"another sort":  ticketCursor{EventID: 1, Sort: SortPriceDesc, PriceCents: 100, TicketID: 5}.encode(),
		"another event": ticketCursor{EventID: 2, Sort: SortPrice, PriceCents: 100, TicketID: 5}.encode(),
		"no IDs":        ticketCursor{Sort: SortPrice}.encode(),
	}
	for name, cursor := range tests {
		_, err := svc.TicketList(context.Background(), 1, TicketListQuery{Sort: SortPrice, Limit: 20, Cursor: cursor})
		if !errors.Is(err, errInvalidCursor) {
			t.Errorf("%s: err = %v, want errInvalidCursor", name, err)
		}
	}
}

func TestCursorRoundTrip(t *testing.T) {
	c := ticketCursor{EventID: 1, Sort: SortBest, PriceCents: 19900, RatingKey: 4, TicketID: 25}
	s := c.encode()
	if strings.ContainsAny(s, "+/=") {
		t.Errorf("cursor %q is not URL-safe", s)
	}
	got, err := decodeCursor(s)
	if err != nil || got != c {
		t.Errorf("decode(encode(c)) = %+v, %v; want %+v", got, err, c)
	}
	if _, err := decodeCursor(strings.Repeat("a", maxCursorLength+1)); err == nil {
		t.Error("an over-long cursor was accepted")
	}
}

// ---- Handlers: query parameters ----

func serveAvailability(t *testing.T, avail *fakeAvailability, path string) *httptest.ResponseRecorder {
	t.Helper()
	r := chi.NewRouter()
	h := NewHandler(availabilityService(publishedEvent, avail))
	r.Get("/events/{event_id}/sections", h.ListSections)
	r.Get("/events/{event_id}/tickets", h.ListTickets)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
	return rec
}

// queryFields returns the code and fields of an error response.
func queryFields(t *testing.T, rec *httptest.ResponseRecorder) (string, map[string]string) {
	t.Helper()
	var body struct {
		Error struct {
			Code   string            `json:"code"`
			Fields map[string]string `json:"fields"`
		} `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("response is not JSON: %v (%s)", err, rec.Body.String())
	}
	return body.Error.Code, body.Error.Fields
}

func TestAvailabilityQueryParamsAreStrict(t *testing.T) {
	tests := []struct {
		path      string
		badFields []string
	}{
		{"/events/1/sections?colour=red", []string{"colour"}},
		{"/events/1/sections?min_prise=100", []string{"min_prise"}},
		{"/events/1/sections?quantity=2&quantity=3", []string{"quantity"}},
		{"/events/1/sections?min_price=abc&max_price=-1", []string{"min_price", "max_price"}},
		{"/events/1/sections?min_price=500&max_price=100", []string{"min_price"}},
		{"/events/1/sections?quantity=0", []string{"quantity"}},
		{"/events/1/sections?release_type=gold", []string{"release_type"}},
		{"/events/1/sections?min_price=", []string{"min_price"}},
		{"/events/1/sections?sort=price", []string{"sort"}}, // the summary has no sort
		{"/events/1/tickets?sort=cheapest&limit=500", []string{"sort", "limit"}},
		{"/events/1/tickets?limit=0", []string{"limit"}},
		{"/events/1/sections?quantity=99999999999", []string{"quantity"}}, // beyond any ticket_limit the schema can hold
		{"/events/1/sections?min_price=%zz", []string{"query"}},
	}
	for _, tt := range tests {
		rec := serveAvailability(t, &fakeAvailability{}, tt.path)
		code, fields := queryFields(t, rec)
		if rec.Code != http.StatusBadRequest || code != "invalid_query" {
			t.Errorf("%s: %d %s, want 400 invalid_query", tt.path, rec.Code, code)
			continue
		}
		for _, f := range tt.badFields {
			if fields[f] == "" {
				t.Errorf("%s: fields = %v, want a message for %q", tt.path, fields, f)
			}
		}
	}
}

func TestAvailabilityQueryParamsAreParsed(t *testing.T) {
	avail := &fakeAvailability{}
	rec := serveAvailability(t, avail, "/events/1/tickets?min_price=1000&max_price=50000&quantity=2&release_type=vip&sort=-price&limit=5")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d (%s)", rec.Code, rec.Body.String())
	}
	q := avail.lastPage
	if *q.Filters.MinPriceCents != 1000 || *q.Filters.MaxPriceCents != 50000 || q.Filters.Quantity != 2 ||
		q.Filters.ReleaseType != "vip" || q.Sort != SortPriceDesc || q.Limit != 6 {
		t.Errorf("query = %+v (limit is the page size + 1)", q)
	}

	// Defaults: sort by price, 20 per page, no filters.
	serveAvailability(t, avail, "/events/1/tickets")
	if q := avail.lastPage; q.Sort != SortPrice || q.Limit != 21 || q.Filters != (TicketFilters{}) {
		t.Errorf("default query = %+v", q)
	}
}

func TestListSectionsResponse(t *testing.T) {
	lowest, highest := int64(19900), int64(45000)
	avail := &fakeAvailability{sections: []SectionAvailability{
		{SectionID: 1, Name: "Floor", AvailableTickets: 7, PresaleTickets: 3, MinPriceCents: &lowest, MaxPriceCents: &highest},
		{SectionID: 2, Name: "Lower Level 111"},
	}}
	rec := serveAvailability(t, avail, "/events/1/sections")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d (%s)", rec.Code, rec.Body.String())
	}
	var body struct {
		EventID  int64            `json:"event_id"`
		Currency string           `json:"currency"`
		Sections []map[string]any `json:"sections"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body.EventID != 1 || body.Currency != "USD" || len(body.Sections) != 2 {
		t.Fatalf("body = %+v", body)
	}
	floor, empty := body.Sections[0], body.Sections[1]
	if floor["available_tickets"] != float64(7) || floor["presale_tickets"] != float64(3) || floor["min_price"] != float64(19900) {
		t.Errorf("Floor = %v", floor)
	}
	// An empty section is still listed, with 0 and null prices.
	if empty["available_tickets"] != float64(0) || empty["min_price"] != nil {
		t.Errorf("empty section = %v", empty)
	}
	if _, present := empty["min_price"]; !present {
		t.Error("min_price should be present as null")
	}
}

func TestListTicketsResponse(t *testing.T) {
	avail := &fakeAvailability{tickets: []BuyableTicket{
		{TicketID: 25, SectionID: 1, SectionName: "Floor", Row: "C", Number: "4", Rating: rating(4),
			PriceCents: 19900, Presale: true, Release: Release{ID: 2, Name: "Floor Reserved", Type: "standard"}},
	}}
	rec := serveAvailability(t, avail, "/events/1/tickets")
	var body struct {
		Tickets []struct {
			TicketID int64 `json:"ticket_id"`
			Section  struct {
				SectionID int64  `json:"section_id"`
				Name      string `json:"name"`
			} `json:"section"`
			Row     string `json:"row"`
			Number  string `json:"number"`
			Rating  *int   `json:"rating"`
			Price   int64  `json:"price"`
			Presale bool   `json:"presale"`
			Release struct {
				ReleaseID int64  `json:"release_id"`
				Type      string `json:"type"`
			} `json:"release"`
		} `json:"tickets"`
		NextCursor *string `json:"next_cursor"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if len(body.Tickets) != 1 || body.NextCursor != nil {
		t.Fatalf("body = %+v, want 1 ticket and next_cursor null", body)
	}
	tk := body.Tickets[0]
	if tk.TicketID != 25 || tk.Section.Name != "Floor" || tk.Row != "C" || tk.Number != "4" ||
		*tk.Rating != 4 || tk.Price != 19900 || !tk.Presale || tk.Release.ReleaseID != 2 {
		t.Errorf("ticket = %+v", tk)
	}
}

// The query pages correctly only for the sorts it knows, so the repository
// refuses any other before reaching the database (it has none here).
func TestBuyableTicketsRefusesAnUnknownSort(t *testing.T) {
	for _, sort := range []TicketSort{"", "rating", "PRICE"} {
		if _, err := NewRepository(nil).BuyableTickets(context.Background(), TicketPageQuery{Sort: sort, Limit: 5}); err == nil {
			t.Errorf("sort %q: want an error", sort)
		}
	}
}

// A cursor is either one the service made or invalid_cursor; an empty or
// over-long one is no exception.
func TestBadCursorsAreInvalidCursor(t *testing.T) {
	for _, path := range []string{
		"/events/1/tickets?cursor=",
		"/events/1/tickets?cursor=" + strings.Repeat("a", maxCursorLength+1),
		"/events/1/tickets?cursor=not-a-cursor",
	} {
		rec := serveAvailability(t, &fakeAvailability{}, path)
		if code, _ := queryFields(t, rec); rec.Code != http.StatusBadRequest || code != "invalid_cursor" {
			t.Errorf("%.60s: %d %s, want 400 invalid_cursor", path, rec.Code, code)
		}
	}
}

// The real quantity limit is the event's ticket_limit, whatever it is: a
// big one is checked by the service, not refused as a bad parameter.
func TestQuantityIsLimitedByTheEventOnly(t *testing.T) {
	rec := serveAvailability(t, &fakeAvailability{}, "/events/1/sections?quantity=500")
	if code, _ := queryFields(t, rec); code != "quantity_above_limit" {
		t.Errorf("quantity=500 with ticket_limit 6: %d %s, want quantity_above_limit", rec.Code, code)
	}

	big := &fakeStore{sales: EventSales{EventID: 1, Status: "published", LayoutID: 7, TicketLimit: 500}}
	svc := NewService(Sources{Sales: big, Availability: &fakeAvailability{}}, func() time.Time { return now })
	if _, err := svc.SectionsSummary(context.Background(), 1, TicketFilters{Quantity: 500}); err != nil {
		t.Errorf("quantity=500 with ticket_limit 500: %v, want it allowed", err)
	}
}

func TestTicketListRefusesALimitBelowOne(t *testing.T) {
	svc := NewService(Sources{Sales: &fakeStore{sales: publishedEvent}, Availability: &fakeAvailability{
		tickets: []BuyableTicket{ticket(1, 100, nil)},
	}}, func() time.Time { return now })

	_, err := svc.TicketList(context.Background(), 1, TicketListQuery{Sort: SortPrice, Limit: 0})
	if err == nil {
		t.Fatal("want an error for limit 0")
	}
	if _, isAppErr := apperr.As(err); isAppErr {
		t.Errorf("err = %v is an apperr; want a plain error (our bug, a 500)", err)
	}
}

func TestTicketListAsksOnlyForTheEventsLayout(t *testing.T) {
	avail := &fakeAvailability{}
	svc := NewService(Sources{Sales: &fakeStore{sales: publishedEvent}, Availability: avail}, func() time.Time { return now })

	if _, err := svc.TicketList(context.Background(), 1, TicketListQuery{Sort: SortPrice, Limit: 5}); err != nil {
		t.Fatal(err)
	}
	if avail.lastPage.LayoutID != publishedEvent.LayoutID {
		t.Errorf("LayoutID = %d, want the event's layout %d", avail.lastPage.LayoutID, publishedEvent.LayoutID)
	}
}

func TestUnknownParametersAreReportedUpToALimit(t *testing.T) {
	path := "/events/1/sections?"
	for i := range 50 {
		path += "junk" + strconv.Itoa(i) + "=1&"
	}
	rec := serveAvailability(t, &fakeAvailability{}, path)
	code, fields := queryFields(t, rec)
	if rec.Code != http.StatusBadRequest || code != "invalid_query" {
		t.Fatalf("%d %s, want 400 invalid_query", rec.Code, code)
	}
	// 10 names, plus one entry counting the other 40.
	if len(fields) != maxUnknownReported+1 || !strings.Contains(fields["query"], "40 more") {
		t.Errorf("%d fields (query: %q); want %d names and a count of the rest", len(fields), fields["query"], maxUnknownReported)
	}
}
