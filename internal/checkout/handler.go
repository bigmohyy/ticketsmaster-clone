package checkout

import (
	"net/http"
	"slices"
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

// maxBodyBytes bounds the body of POST and PATCH /holds (8 KiB), so an
// oversized one is refused after reading that much, before any of it is
// decoded. The largest valid body is about 3.3 KB without spaces: two lists
// of maxTicketsPerRequest IDs of up to 19 digits (about 2,000 bytes), and a
// presale code of maxPresaleCodeLength characters each escaped as
// \uXXXX\uXXXX (1,200 bytes); 8 KiB leaves room for formatting.
const maxBodyBytes = 8 << 10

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
	if p := presaleCodeProblem(r.PresaleCode); p != "" {
		problems["presale_code"] = p
	}
	if len(problems) > 0 {
		return apperr.InvalidFields(problems)
	}
	return nil
}

// updateHoldRequest is the body of PATCH /holds/{hold_id}.
type updateHoldRequest struct {
	AddTicketIDs    []int64 `json:"add_ticket_ids"`
	RemoveTicketIDs []int64 `json:"remove_ticket_ids"`
	PresaleCode     *string `json:"presale_code"`
}

// Validate checks the request's shape: at least one ticket to add or
// remove, each list at most maxTicketsPerRequest positive IDs without
// duplicates, no ticket in both, and the presale code as in POST. Every
// problem is reported together.
func (r updateHoldRequest) Validate() error {
	problems := map[string]string{}
	if len(r.AddTicketIDs) == 0 && len(r.RemoveTicketIDs) == 0 {
		problems["add_ticket_ids"] = "list tickets to add, to remove, or both"
	}
	for field, ids := range map[string][]int64{"add_ticket_ids": r.AddTicketIDs, "remove_ticket_ids": r.RemoveTicketIDs} {
		if len(ids) == 0 {
			continue
		}
		if p := ticketIDsProblem(ids); p != "" {
			problems[field] = p
		}
	}
	if overlap(r.AddTicketIDs, r.RemoveTicketIDs) {
		// Reported with any other problem of the list, in one message.
		const overlap = "must not list a ticket that add_ticket_ids lists"
		if p := problems["remove_ticket_ids"]; p != "" {
			problems["remove_ticket_ids"] = p + "; " + overlap
		} else {
			problems["remove_ticket_ids"] = overlap
		}
	}
	if p := presaleCodeProblem(r.PresaleCode); p != "" {
		problems["presale_code"] = p
	}
	if len(problems) > 0 {
		return apperr.InvalidFields(problems)
	}
	return nil
}

// overlap reports whether a ticket is in both lists, in one pass over
// each (a set of one list). Lists over maxTicketsPerRequest are already
// refused and not compared: the work stays bounded.
func overlap(add, remove []int64) bool {
	if len(add) == 0 || len(remove) == 0 || len(add) > maxTicketsPerRequest || len(remove) > maxTicketsPerRequest {
		return false
	}
	removed := make(map[int64]bool, len(remove))
	for _, id := range remove {
		removed[id] = true
	}
	return slices.ContainsFunc(add, func(id int64) bool { return removed[id] })
}

// presaleCodeProblem says what is wrong with a presale code, or "" (none
// sent is fine).
func presaleCodeProblem(code *string) string {
	if code == nil {
		return ""
	}
	if n := utf8.RuneCountInString(*code); n == 0 || n > maxPresaleCodeLength {
		return "must be 1 to " + strconv.Itoa(maxPresaleCodeLength) + " characters (leave it out when there is none)"
	}
	return ""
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
	req, err := httpx.DecodeJSONMax[createHoldRequest](w, r, maxBodyBytes)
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

// UpdateHold handles PATCH /api/v1/holds/{hold_id}: 200 with the changed
// hold. The expiry doesn't move.
func (h *Handler) UpdateHold(w http.ResponseWriter, r *http.Request) {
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
	req, err := httpx.DecodeJSONMax[updateHoldRequest](w, r, maxBodyBytes)
	if err != nil {
		httpx.WriteError(w, r, err)
		return
	}
	in := UpdateHoldInput{UserID: userID, HoldID: holdID, Add: req.AddTicketIDs, Remove: req.RemoveTicketIDs}
	if req.PresaleCode != nil {
		in.PresaleCode = *req.PresaleCode
	}
	hold, err := h.service.UpdateHold(r.Context(), in)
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
	Rush      bool                 `json:"rush"` // created in rush: the shorter length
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
		Rush:      h.Rush,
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
