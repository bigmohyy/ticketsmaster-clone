package catalog

import (
	"net/http"
	"strconv"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/apperr"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/httpx"
)

// Handler serves the catalog's HTTP endpoints. It only speaks HTTP: it
// reads the request, calls the service and writes the response.
type Handler struct {
	svc *Service
}

// NewHandler returns a Handler using svc.
func NewHandler(svc *Service) *Handler {
	return &Handler{svc: svc}
}

// GetEvent serves GET /api/v1/events/{event_id}: the event page.
func (h *Handler) GetEvent(w http.ResponseWriter, r *http.Request) {
	eventID, ok := eventIDParam(w, r)
	if !ok {
		return
	}

	page, err := h.svc.EventPage(r.Context(), eventID)
	if err != nil {
		httpx.WriteError(w, r, err)
		return
	}
	httpx.WriteJSON(w, r, http.StatusOK, newEventResponse(page))
}

// layoutMaxAge is how long browsers and CDNs may reuse a layout without
// asking again. Layouts almost never change; after an edit, a client may
// show the old map for up to this long.
const layoutMaxAge = time.Hour

// GetLayout serves GET /api/v1/layouts/{layout_id}: the seat map drawing,
// with every section, row and seat. The response may be cached (see
// httpx.WriteCacheableJSON).
func (h *Handler) GetLayout(w http.ResponseWriter, r *http.Request) {
	layoutID, ok := pathID(r, "layout_id")
	if !ok {
		httpx.WriteError(w, r, apperr.Invalid("invalid_layout_id", "layout_id must be a positive whole number"))
		return
	}

	layout, err := h.svc.Layout(r.Context(), layoutID)
	if err != nil {
		httpx.WriteError(w, r, err)
		return
	}
	httpx.WriteCacheableJSON(w, r, newLayoutResponse(layout), layoutMaxAge)
}

// GetSection serves GET /api/v1/events/{event_id}/sections/{section_id}:
// every seat of the section with its status for this event. Statuses change
// all the time, so it keeps the default Cache-Control: no-store.
func (h *Handler) GetSection(w http.ResponseWriter, r *http.Request) {
	eventID, ok := eventIDParam(w, r)
	if !ok {
		return
	}
	sectionID, ok := pathID(r, "section_id")
	if !ok {
		httpx.WriteError(w, r, apperr.Invalid("invalid_section_id", "section_id must be a positive whole number"))
		return
	}

	page, err := h.svc.SectionPage(r.Context(), eventID, sectionID)
	if err != nil {
		httpx.WriteError(w, r, err)
		return
	}
	httpx.WriteJSON(w, r, http.StatusOK, newSectionResponse(page))
}

// ListSections serves GET /api/v1/events/{event_id}/sections: every section
// of the event's map with how many matching tickets are buyable now.
// Filters: min_price, max_price (cents), quantity, release_type.
func (h *Handler) ListSections(w http.ResponseWriter, r *http.Request) {
	eventID, ok := eventIDParam(w, r)
	if !ok {
		return
	}
	problems := queryProblems{}
	q := strictQuery(r, filterParams, problems)
	filters := parseFilters(q, problems)
	if err := problems.err(); err != nil {
		httpx.WriteError(w, r, err)
		return
	}

	summary, err := h.svc.SectionsSummary(r.Context(), eventID, filters)
	if err != nil {
		httpx.WriteError(w, r, err)
		return
	}
	httpx.WriteJSON(w, r, http.StatusOK, newSectionsSummaryResponse(summary))
}

// ListTickets serves GET /api/v1/events/{event_id}/tickets: the tickets
// buyable now, one page at a time. Filters as ListSections, plus sort
// (price, -price, best), limit (1 to 100, default 20) and cursor.
func (h *Handler) ListTickets(w http.ResponseWriter, r *http.Request) {
	eventID, ok := eventIDParam(w, r)
	if !ok {
		return
	}
	problems := queryProblems{}
	q := strictQuery(r, append([]string{"sort", "limit", "cursor"}, filterParams...), problems)
	filters := parseFilters(q, problems)
	sort, limit, cursor := parseListParams(q, problems)
	if err := problems.err(); err != nil {
		httpx.WriteError(w, r, err)
		return
	}
	// "cursor=" with no value is a bad cursor, not "the first page": the
	// first page is asked for by leaving cursor out.
	if q.Has("cursor") && cursor == "" {
		httpx.WriteError(w, r, errInvalidCursor)
		return
	}

	list, err := h.svc.TicketList(r.Context(), eventID, TicketListQuery{
		Filters: filters, Sort: sort, Limit: limit, Cursor: cursor,
	})
	if err != nil {
		httpx.WriteError(w, r, err)
		return
	}
	httpx.WriteJSON(w, r, http.StatusOK, newTicketListResponse(list))
}

// eventIDParam reads the event_id path parameter. When it isn't a positive
// whole number, it writes the 400 itself and returns false, and the handler
// just returns.
func eventIDParam(w http.ResponseWriter, r *http.Request) (int64, bool) {
	id, ok := pathID(r, "event_id")
	if !ok {
		httpx.WriteError(w, r, apperr.Invalid("invalid_event_id", "event_id must be a positive whole number"))
		return 0, false
	}
	return id, true
}

// pathID reads a positive int64 from the URL path parameter name.
func pathID(r *http.Request, name string) (int64, bool) {
	id, err := strconv.ParseInt(chi.URLParam(r, name), 10, 64)
	if err != nil || id <= 0 {
		return 0, false
	}
	return id, true
}

// ---- Response shapes ----
//
// These structs are the API contract: field names and JSON tags here are
// what clients see. They are kept apart from the service's types, so
// renaming something inside the code never changes the API by accident.

type eventResponse struct {
	EventID     int64               `json:"event_id"`
	Name        string              `json:"name"`
	Status      string              `json:"status"`
	StartsAt    time.Time           `json:"starts_at"`
	EndsAt      time.Time           `json:"ends_at"`
	TicketLimit int                 `json:"ticket_limit"`
	LayoutID    int64               `json:"layout_id"`
	Venue       venueResponse       `json:"venue"`
	Category    categoryResponse    `json:"category"`
	Subcategory subcategoryResponse `json:"subcategory"`
	Performers  []performerResponse `json:"performers"`
	Matches     []matchResponse     `json:"matches"`
	SaleStatus  SaleStatus          `json:"sale_status"`
	OnSaleAt    *time.Time          `json:"on_sale_at"`
	PresaleAt   *time.Time          `json:"presale_at"`
	Currency    string              `json:"currency"`
	MinPrice    *int64              `json:"min_price"` // cents
	MaxPrice    *int64              `json:"max_price"` // cents
	// Rush and HoldDurationSeconds: how a hold created now would be (4.2);
	// null when the lookup failed.
	Rush                *bool `json:"rush"`
	HoldDurationSeconds *int  `json:"hold_duration_seconds"`
}

type venueResponse struct {
	VenueID int64  `json:"venue_id"`
	Name    string `json:"name"`
	City    string `json:"city"`
	Country string `json:"country"`
}

type categoryResponse struct {
	CategoryID int64  `json:"category_id"`
	Name       string `json:"name"`
}

type subcategoryResponse struct {
	SubcategoryID int64  `json:"subcategory_id"`
	Name          string `json:"name"`
}

type performerResponse struct {
	ArtistID int64  `json:"artist_id"`
	Name     string `json:"name"`
}

type matchResponse struct {
	MatchID  int64        `json:"match_id"`
	StartsAt time.Time    `json:"starts_at"`
	EndsAt   time.Time    `json:"ends_at"`
	Team1    teamResponse `json:"team1"`
	Team2    teamResponse `json:"team2"`
}

type teamResponse struct {
	TeamID int64  `json:"team_id"`
	Name   string `json:"name"`
}

func newEventResponse(p EventPage) eventResponse {
	e := p.Event
	resp := eventResponse{
		EventID:     e.ID,
		Name:        e.Name,
		Status:      e.Status,
		StartsAt:    e.StartsAt,
		EndsAt:      e.EndsAt,
		TicketLimit: e.TicketLimit,
		LayoutID:    e.LayoutID,
		Venue: venueResponse{
			VenueID: e.Venue.ID,
			Name:    e.Venue.Name,
			City:    e.Venue.City,
			Country: e.Venue.Country,
		},
		Category:    categoryResponse{CategoryID: e.Category.ID, Name: e.Category.Name},
		Subcategory: subcategoryResponse{SubcategoryID: e.Subcategory.ID, Name: e.Subcategory.Name},
		// Empty, not nil, so they are sent as [] rather than null.
		Performers: make([]performerResponse, 0, len(p.Performers)),
		Matches:    make([]matchResponse, 0, len(p.Matches)),
		SaleStatus: p.SaleStatus,
		OnSaleAt:   p.OnSaleAt,
		PresaleAt:  p.PresaleAt,
		Currency:   Currency,
		MinPrice:   p.MinPriceCents,
		MaxPrice:   p.MaxPriceCents,
	}
	if p.HoldTerms != nil { // copies: the page's data is shared (micro-cache)
		rush, seconds := p.HoldTerms.Rush, int(p.HoldTerms.Duration/time.Second)
		resp.Rush, resp.HoldDurationSeconds = &rush, &seconds
	}
	for _, a := range p.Performers {
		resp.Performers = append(resp.Performers, performerResponse{ArtistID: a.ID, Name: a.Name})
	}
	for _, m := range p.Matches {
		resp.Matches = append(resp.Matches, matchResponse{
			MatchID:  m.ID,
			StartsAt: m.StartsAt,
			EndsAt:   m.EndsAt,
			Team1:    teamResponse{TeamID: m.Team1.ID, Name: m.Team1.Name},
			Team2:    teamResponse{TeamID: m.Team2.ID, Name: m.Team2.Name},
		})
	}
	return resp
}

type sectionsSummaryResponse struct {
	EventID  int64                    `json:"event_id"`
	Currency string                   `json:"currency"`
	Sections []sectionSummaryResponse `json:"sections"`
}

type sectionSummaryResponse struct {
	SectionID        int64  `json:"section_id"`
	Name             string `json:"name"`
	AvailableTickets int64  `json:"available_tickets"`
	PresaleTickets   int64  `json:"presale_tickets"`
	MinPrice         *int64 `json:"min_price"` // cents; null when there are none
	MaxPrice         *int64 `json:"max_price"`
}

func newSectionsSummaryResponse(s SectionsSummary) sectionsSummaryResponse {
	resp := sectionsSummaryResponse{
		EventID:  s.EventID,
		Currency: Currency,
		Sections: make([]sectionSummaryResponse, 0, len(s.Sections)),
	}
	for _, sec := range s.Sections {
		resp.Sections = append(resp.Sections, sectionSummaryResponse{
			SectionID:        sec.SectionID,
			Name:             sec.Name,
			AvailableTickets: sec.AvailableTickets,
			PresaleTickets:   sec.PresaleTickets,
			MinPrice:         sec.MinPriceCents,
			MaxPrice:         sec.MaxPriceCents,
		})
	}
	return resp
}

type ticketListResponse struct {
	EventID    int64                `json:"event_id"`
	Currency   string               `json:"currency"`
	Tickets    []ticketItemResponse `json:"tickets"`
	NextCursor *string              `json:"next_cursor"` // null on the last page
}

type ticketItemResponse struct {
	TicketID int64              `json:"ticket_id"`
	Section  sectionRefResponse `json:"section"`
	Row      string             `json:"row"`
	Number   string             `json:"number"`
	Rating   *int               `json:"rating"`
	Price    int64              `json:"price"` // cents
	Presale  bool               `json:"presale"`
	Release  releaseResponse    `json:"release"`
}

type sectionRefResponse struct {
	SectionID int64  `json:"section_id"`
	Name      string `json:"name"`
}

func newTicketListResponse(l TicketList) ticketListResponse {
	resp := ticketListResponse{
		EventID:  l.EventID,
		Currency: Currency,
		Tickets:  make([]ticketItemResponse, 0, len(l.Tickets)),
	}
	if l.NextCursor != "" {
		resp.NextCursor = &l.NextCursor
	}
	for _, t := range l.Tickets {
		resp.Tickets = append(resp.Tickets, ticketItemResponse{
			TicketID: t.TicketID,
			Section:  sectionRefResponse{SectionID: t.SectionID, Name: t.SectionName},
			Row:      t.Row,
			Number:   t.Number,
			Rating:   t.Rating,
			Price:    t.PriceCents,
			Presale:  t.Presale,
			Release:  releaseResponse{ReleaseID: t.Release.ID, Name: t.Release.Name, Type: t.Release.Type},
		})
	}
	return resp
}

type sectionResponse struct {
	EventID   int64          `json:"event_id"`
	SectionID int64          `json:"section_id"`
	Name      string         `json:"name"`
	Currency  string         `json:"currency"`
	Seats     []seatResponse `json:"seats"`
}

// seatResponse is one seat. The fields after status appear only when the
// status allows them (see SeatView); for "unavailable" they are all left
// out, so nothing hints at why.
type seatResponse struct {
	SeatID   int64            `json:"seat_id"`
	Row      string           `json:"row"`
	Number   string           `json:"number"`
	Rating   *int             `json:"rating"` // null when the seat has no rating
	Status   SeatStatus       `json:"status"`
	TicketID *int64           `json:"ticket_id,omitempty"`
	OnSaleAt *time.Time       `json:"on_sale_at,omitempty"`
	Price    *int64           `json:"price,omitempty"` // cents
	Release  *releaseResponse `json:"release,omitempty"`
}

type releaseResponse struct {
	ReleaseID int64  `json:"release_id"`
	Name      string `json:"name"`
	Type      string `json:"type"`
}

func newSectionResponse(p SectionPage) sectionResponse {
	resp := sectionResponse{
		EventID:   p.EventID,
		SectionID: p.SectionID,
		Name:      p.Name,
		Currency:  Currency,
		Seats:     make([]seatResponse, 0, len(p.Seats)),
	}
	for _, s := range p.Seats {
		seat := seatResponse{
			SeatID:   s.SeatID,
			Row:      s.Row,
			Number:   s.Number,
			Rating:   s.Rating,
			Status:   s.Status,
			TicketID: s.TicketID,
			OnSaleAt: s.OnSaleAt,
			Price:    s.PriceCents,
		}
		if s.Release != nil {
			seat.Release = &releaseResponse{ReleaseID: s.Release.ID, Name: s.Release.Name, Type: s.Release.Type}
		}
		resp.Seats = append(resp.Seats, seat)
	}
	return resp
}

type layoutResponse struct {
	LayoutID  int64                   `json:"layout_id"`
	Name      string                  `json:"name"`
	VenueID   int64                   `json:"venue_id"`
	ImagePath string                  `json:"image_path"`
	Sections  []layoutSectionResponse `json:"sections"`
}

type layoutSectionResponse struct {
	SectionID int64               `json:"section_id"`
	Name      string              `json:"name"`
	Rows      []layoutRowResponse `json:"rows"`
}

type layoutRowResponse struct {
	Label string               `json:"label"`
	Seats []layoutSeatResponse `json:"seats"`
}

type layoutSeatResponse struct {
	SeatID int64  `json:"seat_id"`
	Number string `json:"number"`
	Rating *int   `json:"rating"` // null when the seat has no rating
}

func newLayoutResponse(l Layout) layoutResponse {
	resp := layoutResponse{
		LayoutID:  l.ID,
		Name:      l.Name,
		VenueID:   l.VenueID,
		ImagePath: l.ImagePath,
		Sections:  make([]layoutSectionResponse, 0, len(l.Sections)),
	}
	for _, s := range l.Sections {
		section := layoutSectionResponse{
			SectionID: s.ID,
			Name:      s.Name,
			Rows:      make([]layoutRowResponse, 0, len(s.Rows)),
		}
		for _, row := range s.Rows {
			seats := make([]layoutSeatResponse, 0, len(row.Seats))
			for _, seat := range row.Seats {
				seats = append(seats, layoutSeatResponse{SeatID: seat.ID, Number: seat.Number, Rating: seat.Rating})
			}
			section.Rows = append(section.Rows, layoutRowResponse{Label: row.Label, Seats: seats})
		}
		resp.Sections = append(resp.Sections, section)
	}
	return resp
}

// LayoutBody is a layout as GET /layouts/{layout_id} sends it. The
// organizer side sends its own layouts in the same shape
// (docs/api-design.md 6.5, decision 5).
func LayoutBody(l Layout) any {
	return newLayoutResponse(l)
}
