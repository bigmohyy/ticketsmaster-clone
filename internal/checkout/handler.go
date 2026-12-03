package checkout

import (
	"net/http"
	"strconv"
	"time"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"

	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/apperr"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/httpx"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/reqctx"
)

// errUnauthenticated is the answer without a logged-in fan. The routes are
// behind RequireUser, which answers it first; the handlers check again
// only to guard against a route mounted without it. The same code and
// message as RequireUser's.
var errUnauthenticated = apperr.Unauthorized("unauthenticated", "You need to log in.")

// errInvalidHoldID: the hold_id in the path isn't a positive whole number.
var errInvalidHoldID = apperr.Invalid("invalid_hold_id", "hold_id must be a positive whole number")

// maxTicketsPerRequest bounds ticket_ids before any query. Every event's
// ticket_limit is checked by the service; this only keeps a huge list from
// reaching Postgres.
const maxTicketsPerRequest = 50

// maxPresaleCodeLength bounds presale_code: longer can't match any code.
const maxPresaleCodeLength = 100

// Handler serves the holds endpoints. Every route needs a logged-in fan.
type Handler struct {
	service *Service
}

// NewHandler returns a holds handler.
func NewHandler(service *Service) *Handler {
	return &Handler{service: service}
}

// createHoldRequest is the body of POST /holds.
type createHoldRequest struct {
	EventID     int64   `json:"event_id"`
	TicketIDs   []int64 `json:"ticket_ids"`
	PresaleCode *string `json:"presale_code"`
}

// Validate checks the request's shape: an event, 1 to
// maxTicketsPerRequest positive ticket IDs without duplicates, and a
// presale code, when sent, that isn't empty or too long. Every problem is
// reported together.
func (r createHoldRequest) Validate() error {
	problems := map[string]string{}
	if r.EventID <= 0 {
		problems["event_id"] = "is required and must be a positive whole number"
	}
	if p := ticketIDsProblem(r.TicketIDs); p != "" {
		problems["ticket_ids"] = p
	}
	if r.PresaleCode != nil {
		if n := utf8.RuneCountInString(*r.PresaleCode); n == 0 || n > maxPresaleCodeLength {
			problems["presale_code"] = "must be 1 to " + strconv.Itoa(maxPresaleCodeLength) + " characters (leave it out when there is none)"
		}
	}
	if len(problems) > 0 {
		return apperr.InvalidFields(problems)
	}
	return nil
}

// ticketIDsProblem says what is wrong with a list of ticket IDs, or "".
func ticketIDsProblem(ids []int64) string {
	switch {
	case len(ids) == 0:
		return "must list at least one ticket"
	case len(ids) > maxTicketsPerRequest:
		return "must list at most " + strconv.Itoa(maxTicketsPerRequest) + " tickets"
	}
	seen := make(map[int64]bool, len(ids))
	for _, id := range ids {
		if id <= 0 {
			return "must contain only positive whole numbers"
		}
		if seen[id] {
			return "must not list a ticket twice"
		}
		seen[id] = true
	}
	return ""
}

// CreateHold handles POST /api/v1/holds: 201 with the hold, and its URL in
// Location.
func (h *Handler) CreateHold(w http.ResponseWriter, r *http.Request) {
	userID, ok := reqctx.UserID(r.Context())
	if !ok {
		httpx.WriteError(w, r, errUnauthenticated)
		return
	}
	req, err := httpx.DecodeJSON[createHoldRequest](w, r)
	if err != nil {
		httpx.WriteError(w, r, err)
		return
	}
	in := CreateHoldInput{UserID: userID, EventID: req.EventID, TicketIDs: req.TicketIDs}
	if req.PresaleCode != nil {
		in.PresaleCode = *req.PresaleCode
	}
	hold, err := h.service.CreateHold(r.Context(), in)
	if err != nil {
		httpx.WriteError(w, r, err)
		return
	}
	w.Header().Set("Location", "/api/v1/holds/"+strconv.FormatInt(hold.ID, 10))
	httpx.WriteJSON(w, r, http.StatusCreated, newHoldResponse(hold))
}

// GetHold handles GET /api/v1/holds/{hold_id}: 200 with the hold while it
// is active; 404 for another fan's; 410 once it has ended.
func (h *Handler) GetHold(w http.ResponseWriter, r *http.Request) {
	userID, ok := reqctx.UserID(r.Context())
	if !ok {
		httpx.WriteError(w, r, errUnauthenticated)
		return
	}
	holdID, ok := pathID(r, "hold_id")
	if !ok {
		httpx.WriteError(w, r, errInvalidHoldID)
		return
	}
	hold, err := h.service.GetHold(r.Context(), userID, holdID)
	if err != nil {
		httpx.WriteError(w, r, err)
		return
	}
	httpx.WriteJSON(w, r, http.StatusOK, newHoldResponse(hold))
}

// ReleaseHold handles DELETE /api/v1/holds/{hold_id}: 204, also for a hold
// that had already ended, so repeating is safe; 404 for another fan's.
func (h *Handler) ReleaseHold(w http.ResponseWriter, r *http.Request) {
	userID, ok := reqctx.UserID(r.Context())
	if !ok {
		httpx.WriteError(w, r, errUnauthenticated)
		return
	}
	holdID, ok := pathID(r, "hold_id")
	if !ok {
		httpx.WriteError(w, r, errInvalidHoldID)
		return
	}
	if err := h.service.ReleaseHold(r.Context(), userID, holdID); err != nil {
		httpx.WriteError(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// pathID reads a positive ID from the URL path.
func pathID(r *http.Request, name string) (int64, bool) {
	id, err := strconv.ParseInt(chi.URLParam(r, name), 10, 64)
	if err != nil || id <= 0 {
		return 0, false
	}
	return id, true
}

// ---- Response shapes ----
//
// These structs are the API contract, kept apart from the service's types
// so renaming something inside the code never changes the API by accident.
// Field names follow the catalog's ticket list.

type holdResponse struct {
	HoldID    int64                `json:"hold_id"`
	EventID   int64                `json:"event_id"`
	Status    string               `json:"status"`
	ExpiresAt time.Time            `json:"expires_at"`
	Currency  string               `json:"currency"`
	Total     int64                `json:"total"` // cents
	Tickets   []holdTicketResponse `json:"tickets"`
}

type holdTicketResponse struct {
	TicketID int64           `json:"ticket_id"`
	Section  sectionResponse `json:"section"`
	Row      string          `json:"row"`
	Number   string          `json:"number"`
	Price    int64           `json:"price"` // cents, copied when held
	Release  releaseResponse `json:"release"`
}

type sectionResponse struct {
	SectionID int64  `json:"section_id"`
	Name      string `json:"name"`
}

type releaseResponse struct {
	ReleaseID int64  `json:"release_id"`
	Name      string `json:"name"`
	Type      string `json:"type"`
}

func newHoldResponse(h Hold) holdResponse {
	resp := holdResponse{
		HoldID:    h.ID,
		EventID:   h.EventID,
		Status:    h.Status,
		ExpiresAt: h.ExpiresAt.UTC(),
		Currency:  Currency,
		Total:     h.TotalCents(),
		Tickets:   make([]holdTicketResponse, len(h.Tickets)),
	}
	for i, t := range h.Tickets {
		resp.Tickets[i] = holdTicketResponse{
			TicketID: t.TicketID,
			Section:  sectionResponse{SectionID: t.SectionID, Name: t.SectionName},
			Row:      t.Row,
			Number:   t.Number,
			Price:    t.PriceCents,
			Release:  releaseResponse{ReleaseID: t.ReleaseID, Name: t.ReleaseName, Type: t.ReleaseType},
		}
	}
	return resp
}
