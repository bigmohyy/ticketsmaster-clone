package orders

import (
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/apperr"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/httpx"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/reqctx"
)

var (
	errUnauthenticated = apperr.Unauthorized("unauthenticated", "You need to log in.")
	errInvalidOrderID  = apperr.Invalid("invalid_order_id", "order_id must be a positive whole number")
	errInvalidTicketID = apperr.Invalid("invalid_ticket_id", "ticket_id must be a positive whole number")
)

// listParams are the parameters both lists take.
var listParams = []string{"limit", "cursor"}

// maxUnknownReported is how many unknown parameter names an error lists
// by name (as the catalog's).
const maxUnknownReported = 10

// Handler serves the orders and tickets endpoints. Every route needs a
// logged-in fan (RequireUser); nothing is cached (no-store, the default).
type Handler struct {
	svc *Service
}

// NewHandler returns an orders handler.
func NewHandler(svc *Service) *Handler {
	return &Handler{svc: svc}
}

// ListOrders handles GET /api/v1/orders?limit=&cursor=.
func (h *Handler) ListOrders(w http.ResponseWriter, r *http.Request) {
	userID, p, ok := h.listRequest(w, r)
	if !ok {
		return
	}
	page, err := h.svc.ListOrders(r.Context(), userID, p)
	if err != nil {
		httpx.WriteError(w, r, err)
		return
	}
	resp := orderListResponse{Orders: make([]orderResponse, 0, len(page.Orders)), NextCursor: nextCursor(page.NextCursor)}
	for _, o := range page.Orders {
		resp.Orders = append(resp.Orders, newOrderResponse(o))
	}
	httpx.WriteJSON(w, r, http.StatusOK, resp)
}

// GetOrder handles GET /api/v1/orders/{order_id}: the order with its
// payment's status; 404 for another fan's.
func (h *Handler) GetOrder(w http.ResponseWriter, r *http.Request) {
	userID, orderID, ok := h.itemRequest(w, r, "order_id", errInvalidOrderID)
	if !ok {
		return
	}
	o, err := h.svc.GetOrder(r.Context(), userID, orderID)
	if err != nil {
		httpx.WriteError(w, r, err)
		return
	}
	resp := orderDetailResponse{orderResponse: newOrderResponse(o),
		Payment: paymentRefResponse{PaymentID: o.PaymentID, Status: o.PaymentStatus}}
	httpx.WriteJSON(w, r, http.StatusOK, resp)
}

// ListOrderTickets handles GET /api/v1/orders/{order_id}/tickets: the
// receipt, every ticket as bought, without codes.
func (h *Handler) ListOrderTickets(w http.ResponseWriter, r *http.Request) {
	userID, orderID, ok := h.itemRequest(w, r, "order_id", errInvalidOrderID)
	if !ok {
		return
	}
	lines, err := h.svc.ListOrderTickets(r.Context(), userID, orderID)
	if err != nil {
		httpx.WriteError(w, r, err)
		return
	}
	resp := receiptResponse{OrderID: orderID, Tickets: make([]receiptLineResponse, 0, len(lines))}
	for _, l := range lines {
		resp.Tickets = append(resp.Tickets, receiptLineResponse{
			TicketID: l.TicketID, Section: newSectionResponse(l.Seat), Row: l.Seat.RowLabel, Number: l.Seat.SeatNumber,
			Release: newReleaseResponse(l.Release), Price: l.SalePriceCents,
		})
	}
	httpx.WriteJSON(w, r, http.StatusOK, resp)
}

// ListTickets handles GET /api/v1/tickets?limit=&cursor=: the tickets the
// fan owns, upcoming first.
func (h *Handler) ListTickets(w http.ResponseWriter, r *http.Request) {
	userID, p, ok := h.listRequest(w, r)
	if !ok {
		return
	}
	page, err := h.svc.ListTickets(r.Context(), userID, p)
	if err != nil {
		httpx.WriteError(w, r, err)
		return
	}
	resp := ticketListResponse{Tickets: make([]ticketResponse, 0, len(page.Tickets)), NextCursor: nextCursor(page.NextCursor)}
	for _, t := range page.Tickets {
		resp.Tickets = append(resp.Tickets, newTicketResponse(t))
	}
	httpx.WriteJSON(w, r, http.StatusOK, resp)
}

// GetTicket handles GET /api/v1/tickets/{ticket_id}: the ticket with its
// code (D10: only here); 404 for a ticket the fan doesn't own.
func (h *Handler) GetTicket(w http.ResponseWriter, r *http.Request) {
	userID, ticketID, ok := h.itemRequest(w, r, "ticket_id", errInvalidTicketID)
	if !ok {
		return
	}
	t, err := h.svc.GetTicket(r.Context(), userID, ticketID)
	if err != nil {
		httpx.WriteError(w, r, err)
		return
	}
	httpx.WriteJSON(w, r, http.StatusOK, ticketDetailResponse{ticketResponse: newTicketResponse(t), Code: t.Code})
}

// listRequest reads the fan and the list's parameters, or writes the
// error: unknown or repeated parameters, a bad limit, an empty cursor.
func (h *Handler) listRequest(w http.ResponseWriter, r *http.Request) (int64, ListParams, bool) {
	userID, ok := reqctx.UserID(r.Context())
	if !ok {
		httpx.WriteError(w, r, errUnauthenticated)
		return 0, ListParams{}, false
	}
	problems := map[string]string{}
	q := strictQuery(r, problems)
	var p ListParams
	if q.Has("limit") {
		n, err := strconv.Atoi(q.Get("limit"))
		if err != nil || n < 1 || n > MaxPageSize {
			problems["limit"] = "must be a whole number from 1 to " + strconv.Itoa(MaxPageSize)
		}
		p.Limit = n
	}
	if len(problems) > 0 {
		e := apperr.Invalid("invalid_query", "One or more query parameters are invalid.")
		e.Fields = problems
		httpx.WriteError(w, r, e)
		return 0, ListParams{}, false
	}
	if q.Has("cursor") && q.Get("cursor") == "" {
		httpx.WriteError(w, r, errInvalidCursor)
		return 0, ListParams{}, false
	}
	p.Cursor = q.Get("cursor")
	return userID, p, true
}

// itemRequest reads the fan and the ID in the path, or writes the error.
func (h *Handler) itemRequest(w http.ResponseWriter, r *http.Request, name string, invalid error) (int64, int64, bool) {
	userID, ok := reqctx.UserID(r.Context())
	if !ok {
		httpx.WriteError(w, r, errUnauthenticated)
		return 0, 0, false
	}
	id, err := strconv.ParseInt(chi.URLParam(r, name), 10, 64)
	if err != nil || id <= 0 {
		httpx.WriteError(w, r, invalid)
		return 0, 0, false
	}
	return userID, id, true
}

// strictQuery parses the query string and checks it holds only limit and
// cursor, each at most once (the catalog's decision 14).
func strictQuery(r *http.Request, problems map[string]string) url.Values {
	values, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		problems["query"] = "is not a valid query string"
		return url.Values{}
	}
	unknown := 0
	for _, name := range slices.Sorted(maps.Keys(values)) {
		switch {
		case !slices.Contains(listParams, name):
			unknown++
			if unknown <= maxUnknownReported {
				problems[name] = "is not a recognised parameter"
			}
		case len(values[name]) > 1:
			problems[name] = "must be given only once"
		}
	}
	if unknown > maxUnknownReported {
		problems["query"] = "has " + strconv.Itoa(unknown-maxUnknownReported) + " more unrecognised parameters"
	}
	return values
}

// nextCursor is null on the last page.
func nextCursor(c string) *string {
	if c == "" {
		return nil
	}
	return &c
}

// ---- Response shapes ----
//
// These structs are the API contract, kept apart from the service's types.
// Money is in cents with its currency, as everywhere.

type eventSummaryResponse struct {
	EventID   int64     `json:"event_id"`
	Name      string    `json:"name"`
	Status    string    `json:"status"`
	StartsAt  time.Time `json:"starts_at"`
	EndsAt    time.Time `json:"ends_at"`
	VenueName string    `json:"venue_name"`
}

func newEventSummaryResponse(e EventSummary) eventSummaryResponse {
	return eventSummaryResponse{EventID: e.ID, Name: e.Name, Status: e.Status, StartsAt: e.StartsAt, EndsAt: e.EndsAt, VenueName: e.VenueName}
}

type orderResponse struct {
	OrderID     int64                `json:"order_id"`
	Status      string               `json:"status"`
	Total       int64                `json:"total"` // cents
	Currency    string               `json:"currency"`
	TicketCount int64                `json:"ticket_count"`
	CreatedAt   time.Time            `json:"created_at"`
	Event       eventSummaryResponse `json:"event"`
}

func newOrderResponse(o Order) orderResponse {
	return orderResponse{OrderID: o.ID, Status: o.Status, Total: o.TotalCents, Currency: o.Currency,
		TicketCount: o.TicketCount, CreatedAt: o.CreatedAt, Event: newEventSummaryResponse(o.Event)}
}

type orderListResponse struct {
	Orders     []orderResponse `json:"orders"`
	NextCursor *string         `json:"next_cursor"` // null on the last page
}

// orderDetailResponse adds the payment (decision 6): "paid" with a
// "refunded" payment is an expected state until Phase 4 (5.5e).
type orderDetailResponse struct {
	orderResponse
	Payment paymentRefResponse `json:"payment"`
}

type paymentRefResponse struct {
	PaymentID int64  `json:"payment_id"`
	Status    string `json:"status"`
}

// sectionResponse and releaseResponse are the hold lines' shapes
// (checkout), so a ticket reads the same in a hold, a receipt and a list.
type sectionResponse struct {
	SectionID int64  `json:"section_id"`
	Name      string `json:"name"`
}

func newSectionResponse(s Seat) sectionResponse {
	return sectionResponse{SectionID: s.SectionID, Name: s.SectionName}
}

type releaseResponse struct {
	ReleaseID int64  `json:"release_id"`
	Name      string `json:"name"`
	Type      string `json:"type"`
}

func newReleaseResponse(r Release) releaseResponse {
	return releaseResponse{ReleaseID: r.ID, Name: r.Name, Type: r.Type}
}

type receiptResponse struct {
	OrderID int64                 `json:"order_id"`
	Tickets []receiptLineResponse `json:"tickets"`
}

type receiptLineResponse struct {
	TicketID int64           `json:"ticket_id"`
	Section  sectionResponse `json:"section"`
	Row      string          `json:"row"`
	Number   string          `json:"number"`
	Release  releaseResponse `json:"release"`
	Price    int64           `json:"price"` // cents, as bought
}

type ticketResponse struct {
	TicketID int64                `json:"ticket_id"`
	Status   string               `json:"status"` // valid, event_cancelled
	Past     bool                 `json:"past"`   // the event's end time has passed
	Event    eventSummaryResponse `json:"event"`
	Section  sectionResponse      `json:"section"`
	Row      string               `json:"row"`
	Number   string               `json:"number"`
	Release  releaseResponse      `json:"release"`
	Price    int64                `json:"price"` // cents paid
	Currency string               `json:"currency"`
	OrderID  int64                `json:"order_id"`
}

func newTicketResponse(t Ticket) ticketResponse {
	return ticketResponse{TicketID: t.ID, Status: t.Status, Past: t.Past, Event: newEventSummaryResponse(t.Event),
		Section: newSectionResponse(t.Seat), Row: t.Seat.RowLabel, Number: t.Seat.SeatNumber, Release: newReleaseResponse(t.Release),
		Price: t.PricePaidCents, Currency: t.Currency, OrderID: t.OrderID}
}

type ticketListResponse struct {
	Tickets    []ticketResponse `json:"tickets"`
	NextCursor *string          `json:"next_cursor"` // null on the last page
}

// ticketDetailResponse adds the ticket code (D10), shown as a QR code.
type ticketDetailResponse struct {
	ticketResponse
	Code string `json:"code"`
}
