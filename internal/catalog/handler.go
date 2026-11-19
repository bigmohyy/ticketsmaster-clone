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
	eventID, ok := pathID(r, "event_id")
	if !ok {
		httpx.WriteError(w, r, apperr.Invalid("invalid_event_id", "event_id must be a positive whole number"))
		return
	}

	page, err := h.svc.EventPage(r.Context(), eventID)
	if err != nil {
		httpx.WriteError(w, r, err)
		return
	}
	httpx.WriteJSON(w, r, http.StatusOK, newEventResponse(page))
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
