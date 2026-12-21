package orders

import (
	"context"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"

	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/apperr"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/database"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/reqctx"
)

// testTx is a transaction rolled back when the test ends; the test skips
// without DATABASE_URL.
func testTx(t *testing.T) pgx.Tx {
	t.Helper()
	url := os.Getenv("DATABASE_URL")
	if url == "" {
		t.Skip("DATABASE_URL not set; skipping test that needs a database")
	}
	pool, err := database.NewPool(context.Background(), url, database.DefaultOptions())
	if err != nil {
		t.Fatalf("NewPool: %v", err)
	}
	t.Cleanup(pool.Close)
	tx, err := pool.Begin(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
	return tx
}

func exec(t *testing.T, tx pgx.Tx, sql string, args ...any) {
	t.Helper()
	if _, err := tx.Exec(context.Background(), sql, args...); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
}

func queryID(t *testing.T, tx pgx.Tx, sql string, args ...any) int64 {
	t.Helper()
	var id int64
	if err := tx.QueryRow(context.Background(), sql, args...).Scan(&id); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
	return id
}

// world is one organizer, venue and layout (section "S", row A, seats
// 1..n) shared by the test's events, and a fake provider row.
type world struct {
	tag                       string
	orgID, venueID, layoutID  int64
	subcategoryID, providerID int64
	seats                     []int64
	nextSeat                  int
}

func newWorld(t *testing.T, tx pgx.Tx, seats int) *world {
	t.Helper()
	w := &world{tag: "ord" + strconv.FormatInt(time.Now().UnixNano(), 36) + strconv.FormatUint(rand.Uint64(), 36)}
	w.orgID = queryID(t, tx, `INSERT INTO organizations (org_name, org_email, password_hash) VALUES ($1, $1 || '@org.example', 'x') RETURNING org_id`, w.tag)
	city := queryID(t, tx, `INSERT INTO cities (city_name, country) VALUES ($1, 'Testland') RETURNING city_id`, w.tag)
	w.venueID = queryID(t, tx, `INSERT INTO venues (venue_name, city_id) VALUES ($1, $2) RETURNING venue_id`, w.tag+" Arena", city)
	cat := queryID(t, tx, `INSERT INTO categories (category_name) VALUES ($1) RETURNING category_id`, w.tag)
	w.subcategoryID = queryID(t, tx, `INSERT INTO subcategories (category_id, subcategory_name) VALUES ($1, $2) RETURNING subcategory_id`, cat, w.tag)
	w.layoutID = queryID(t, tx, `INSERT INTO layouts (venue_id, layout_name, image_path) VALUES ($1, $2, 'x.png') RETURNING layout_id`, w.venueID, w.tag)
	section := queryID(t, tx, `INSERT INTO sections (layout_id, section_name) VALUES ($1, 'S') RETURNING section_id`, w.layoutID)
	for n := 1; n <= seats; n++ {
		w.seats = append(w.seats, queryID(t, tx, `INSERT INTO seats (section_id, row_label, seat_number) VALUES ($1, 'A', $2) RETURNING seat_id`,
			section, strconv.Itoa(n)))
	}
	w.providerID = queryID(t, tx, `INSERT INTO payment_providers (provider_name) VALUES ($1) RETURNING provider_id`, w.tag)
	return w
}

// seat adds a seat to the world's layout, in a section of that name
// (created on first use).
func (w *world) seat(t *testing.T, tx pgx.Tx, section, row, number string) int64 {
	t.Helper()
	sectionID := queryID(t, tx, `WITH found AS (SELECT section_id FROM sections WHERE layout_id = $1 AND section_name = $2),
		made AS (INSERT INTO sections (layout_id, section_name) SELECT $1, $2 WHERE NOT EXISTS (SELECT 1 FROM found) RETURNING section_id)
		SELECT section_id FROM found UNION ALL SELECT section_id FROM made`, w.layoutID, section)
	return queryID(t, tx, `INSERT INTO seats (section_id, row_label, seat_number) VALUES ($1, $2, $3) RETURNING seat_id`, sectionID, row, number)
}

// fan creates a user.
func (w *world) fan(t *testing.T, tx pgx.Tx, name string) int64 {
	t.Helper()
	return queryID(t, tx, `INSERT INTO users (email, password_hash, first_name, last_name) VALUES ($1, 'x', 'F', 'L') RETURNING user_id`,
		name+"-"+w.tag+"@fan.example")
}

// event creates an event starting at start and lasting length, with one
// $50 release "Standard"; status is its event_status.
func (w *world) event(t *testing.T, tx pgx.Tx, name string, start time.Time, length time.Duration, status string) (eventID, releaseID int64) {
	t.Helper()
	eventID = queryID(t, tx, `INSERT INTO events (org_id, venue_id, layout_id, subcategory_id, event_name, event_status, ticket_limit, starts_at, ends_at)
		VALUES ($1, $2, $3, $4, $5, $6, 8, $7, $8) RETURNING event_id`,
		w.orgID, w.venueID, w.layoutID, w.subcategoryID, name, status, start, start.Add(length))
	releaseID = queryID(t, tx, `INSERT INTO releases (event_id, release_name, price) VALUES ($1, 'Standard', 50.00) RETURNING release_id`, eventID)
	return eventID, releaseID
}

// sale records a finished purchase the way the webhook does: a converted
// hold, a succeeded payment, an order made at orderedAt, and n tickets
// sold to the fan (new seats each time), each with a ticket_orders row
// at its price. It returns the order and its tickets.
func (w *world) sale(t *testing.T, tx pgx.Tx, userID, eventID, releaseID int64, n int, priceCents int64, orderedAt time.Time) (int64, []int64) {
	t.Helper()
	seats := w.seats[w.nextSeat : w.nextSeat+n]
	w.nextSeat += n
	return w.saleOn(t, tx, userID, eventID, releaseID, seats, priceCents, orderedAt)
}

// saleOn is sale on the given seats.
func (w *world) saleOn(t *testing.T, tx pgx.Tx, userID, eventID, releaseID int64, seats []int64, priceCents int64, orderedAt time.Time) (int64, []int64) {
	t.Helper()
	n := len(seats)
	holdID := queryID(t, tx, `INSERT INTO holds (user_id, event_id, hold_status, expires_at, ended_at) VALUES ($1, $2, 'converted', now(), now()) RETURNING hold_id`, userID, eventID)
	paymentID := queryID(t, tx, `INSERT INTO payments (user_id, hold_id, provider_id, provider_payment_id, amount, currency, payment_status)
		VALUES ($1, $2, $3, $4, $5::bigint / 100.0, 'USD', 'succeeded') RETURNING payment_id`,
		userID, holdID, w.providerID, fmt.Sprintf("pay_%d_%s", holdID, w.tag), int64(n)*priceCents)
	orderID := queryID(t, tx, `INSERT INTO orders (user_id, payment_id, total_amount, created_at) VALUES ($1, $2, $3::bigint / 100.0, $4) RETURNING order_id`,
		userID, paymentID, int64(n)*priceCents, orderedAt)
	var tickets []int64
	for _, seat := range seats {
		id := queryID(t, tx, `INSERT INTO tickets (event_id, seat_id, release_id, owner_id, ticket_status, barcode)
			VALUES ($1, $2, $3, $4, 'sold', 'CODE' || $5) RETURNING ticket_id`,
			eventID, seat, releaseID, userID, fmt.Sprintf("%s%d", strings.ToUpper(w.tag), seat))
		exec(t, tx, `INSERT INTO ticket_orders (ticket_id, order_id, from_org_id, sale_price, created_at) VALUES ($1, $2, $3, $4::bigint / 100.0, $5)`,
			id, orderID, w.orgID, priceCents, orderedAt)
		tickets = append(tickets, id)
	}
	return orderID, tickets
}

func wantCode(t *testing.T, err error, code string) {
	t.Helper()
	e, ok := apperr.As(err)
	if !ok || e.Code != code {
		t.Fatalf("err = %v; want code %q", err, code)
	}
}

func TestListOrdersNewestFirstAndPaged(t *testing.T) {
	tx := testTx(t)
	ctx := context.Background()
	w := newWorld(t, tx, 10)
	fan, other := w.fan(t, tx, "fan"), w.fan(t, tx, "other")
	ev, rel := w.event(t, tx, w.tag+" Concert", time.Now().Add(48*time.Hour), 3*time.Hour, "published")
	base := time.Now().Add(-time.Hour).Truncate(time.Microsecond)
	oldest, _ := w.sale(t, tx, fan, ev, rel, 1, 5000, base)
	middle, _ := w.sale(t, tx, fan, ev, rel, 2, 5000, base.Add(time.Minute))
	newest, _ := w.sale(t, tx, fan, ev, rel, 1, 7500, base.Add(2*time.Minute))
	// The same created_at as the newest: order_id breaks the tie.
	tied, _ := w.sale(t, tx, fan, ev, rel, 1, 5000, base.Add(2*time.Minute))
	w.sale(t, tx, other, ev, rel, 1, 5000, base.Add(3*time.Minute))

	s := NewService(NewRepository(tx))
	want := []int64{tied, newest, middle, oldest}
	// Every limit: at 1 the two orders with the same created_at sit on
	// either side of a page edge (build step 6 fixes, item 2).
	for limit := 1; limit <= 5; limit++ {
		var got []int64
		cursor, pages := "", 0
		for {
			pages++
			if pages > 10 {
				t.Fatal("paging never ended")
			}
			page, err := s.ListOrders(ctx, fan, ListParams{Limit: limit, Cursor: cursor})
			if err != nil {
				t.Fatal(err)
			}
			for _, o := range page.Orders {
				got = append(got, o.ID)
			}
			if page.NextCursor == "" {
				break
			}
			cursor = page.NextCursor
		}
		if fmt.Sprint(got) != fmt.Sprint(want) {
			t.Errorf("limit %d: orders %v; want %v (newest first, the other fan's left out)", limit, got, want)
		}
		if wantPages := (len(want) + limit - 1) / limit; pages != wantPages {
			t.Errorf("limit %d: %d pages; want %d (no empty last page)", limit, pages, wantPages)
		}
	}

	page, err := s.ListOrders(ctx, fan, ListParams{})
	if err != nil {
		t.Fatal(err)
	}
	m := page.Orders[2]
	if m.ID != middle || m.Status != "paid" || m.TotalCents != 10000 || m.Currency != "USD" || m.TicketCount != 2 ||
		m.Event.ID != ev || m.Event.Name != w.tag+" Concert" || m.Event.VenueName != w.tag+" Arena" || m.PaymentStatus != "" {
		t.Errorf("an order in the list: %+v", m)
	}
}

// decision 6: a payment refunded on the provider's side after the order
// exists keeps the order paid; GetOrder shows both (an expected state
// until Phase 4, not a bug).
func TestGetOrder(t *testing.T) {
	tx := testTx(t)
	ctx := context.Background()
	w := newWorld(t, tx, 4)
	fan, other := w.fan(t, tx, "fan"), w.fan(t, tx, "other")
	ev, rel := w.event(t, tx, w.tag+" Show", time.Now().Add(24*time.Hour), 2*time.Hour, "published")
	orderID, _ := w.sale(t, tx, fan, ev, rel, 2, 5000, time.Now())
	s := NewService(NewRepository(tx))

	o, err := s.GetOrder(ctx, fan, orderID)
	if err != nil || o.ID != orderID || o.Status != "paid" || o.PaymentStatus != "succeeded" || o.PaymentID == 0 || o.TicketCount != 2 || o.TotalCents != 10000 {
		t.Fatalf("GetOrder: %+v, %v", o, err)
	}
	exec(t, tx, `UPDATE payments SET payment_status = 'refunded' WHERE payment_id = $1`, o.PaymentID)
	if o, err = s.GetOrder(ctx, fan, orderID); err != nil || o.Status != "paid" || o.PaymentStatus != "refunded" {
		t.Errorf("GetOrder after a provider-side refund: %+v, %v; want paid with a refunded payment", o, err)
	}
	_, err = s.GetOrder(ctx, other, orderID)
	wantCode(t, err, "order_not_found")
	_, err = s.GetOrder(ctx, fan, orderID+1_000_000)
	wantCode(t, err, "order_not_found")
}

// decision 5: the receipt lists every ticket as bought (the price paid),
// even one the fan no longer owns, sorted by section, row and seat, each
// shorter first ("S2" before "S10", row A before B, seat 9 before 10);
// another fan's order is 404.
func TestListOrderTickets(t *testing.T) {
	tx := testTx(t)
	ctx := context.Background()
	w := newWorld(t, tx, 0)
	fan, other := w.fan(t, tx, "fan"), w.fan(t, tx, "other")
	ev, rel := w.event(t, tx, w.tag+" Gig", time.Now().Add(24*time.Hour), 2*time.Hour, "published")
	type place struct{ section, row, number string }
	want := []place{{"S2", "A", "9"}, {"S2", "A", "10"}, {"S2", "B", "1"}, {"S10", "A", "1"}}
	// Created in another order than the receipt's.
	byPlace := map[place]int64{}
	var seats []int64
	for _, i := range []int{3, 1, 2, 0} {
		id := w.seat(t, tx, want[i].section, want[i].row, want[i].number)
		byPlace[want[i]] = id
		seats = append(seats, id)
	}
	orderID, tickets := w.saleOn(t, tx, fan, ev, rel, seats, 4250, time.Now())
	// One of them now belongs to someone else (Phase 4's transfers).
	exec(t, tx, `UPDATE tickets SET owner_id = $1 WHERE ticket_id = $2`, other, tickets[0])

	s := NewService(NewRepository(tx))
	lines, err := s.ListOrderTickets(ctx, fan, orderID)
	if err != nil || len(lines) != len(want) {
		t.Fatalf("ListOrderTickets: %+v, %v; want %d lines", lines, err, len(want))
	}
	for i, l := range lines {
		got := place{l.Seat.SectionName, l.Seat.RowLabel, l.Seat.SeatNumber}
		if got != want[i] || l.Seat.SectionID == 0 || l.Release.ID != rel || l.Release.Name != "Standard" ||
			l.Release.Type != "standard" || l.SalePriceCents != 4250 {
			t.Errorf("line %d: %+v; want %+v", i, l, want[i])
		}
	}
	_, err = s.ListOrderTickets(ctx, other, orderID)
	wantCode(t, err, "order_not_found")
}

// A resold ticket (Phase 4; inserted by hand here) shows the current
// owner's sale, its latest ticket_orders row: that sale's price and order,
// in the list and alone (build step 6 fixes, item 2). The first buyer
// keeps it on their receipt.
func TestResoldTicketShowsTheCurrentSale(t *testing.T) {
	tx := testTx(t)
	ctx := context.Background()
	w := newWorld(t, tx, 2)
	seller, buyer := w.fan(t, tx, "seller"), w.fan(t, tx, "buyer")
	ev, rel := w.event(t, tx, w.tag+" Resale", time.Now().Add(24*time.Hour), 2*time.Hour, "published")
	firstOrder, tickets := w.sale(t, tx, seller, ev, rel, 1, 5000, time.Now().Add(-time.Hour))
	hold := queryID(t, tx, `INSERT INTO holds (user_id, event_id, hold_status, expires_at, ended_at) VALUES ($1, $2, 'converted', now(), now()) RETURNING hold_id`, buyer, ev)
	payment := queryID(t, tx, `INSERT INTO payments (user_id, hold_id, provider_id, provider_payment_id, amount, currency, payment_status)
		VALUES ($1, $2, $3, $4, 80.00, 'USD', 'succeeded') RETURNING payment_id`, buyer, hold, w.providerID, "resale_"+w.tag)
	resale := queryID(t, tx, `INSERT INTO orders (user_id, payment_id, total_amount) VALUES ($1, $2, 80.00) RETURNING order_id`, buyer, payment)
	exec(t, tx, `INSERT INTO ticket_orders (ticket_id, order_id, from_user_id, sale_price) VALUES ($1, $2, $3, 80.00)`, tickets[0], resale, seller)
	exec(t, tx, `UPDATE tickets SET owner_id = $1 WHERE ticket_id = $2`, buyer, tickets[0])

	s := NewService(NewRepository(tx))
	page, err := s.ListTickets(ctx, buyer, ListParams{})
	if err != nil || len(page.Tickets) != 1 || page.Tickets[0].OrderID != resale || page.Tickets[0].PricePaidCents != 8000 {
		t.Errorf("the buyer's list: %+v, %v; want the ticket at 80.00 from order %d", page.Tickets, err, resale)
	}
	if tk, err := s.GetTicket(ctx, buyer, tickets[0]); err != nil || tk.OrderID != resale || tk.PricePaidCents != 8000 {
		t.Errorf("the buyer's ticket: %+v, %v; want 80.00 from order %d", tk, err, resale)
	}
	if page, err := s.ListTickets(ctx, seller, ListParams{}); err != nil || len(page.Tickets) != 0 {
		t.Errorf("the seller's list: %+v, %v; want empty", page.Tickets, err)
	}
	if lines, err := s.ListOrderTickets(ctx, seller, firstOrder); err != nil || len(lines) != 1 || lines[0].SalePriceCents != 5000 {
		t.Errorf("the seller's receipt: %+v, %v; want the ticket at 50.00", lines, err)
	}
}

// decision 3: every ticket the fan owns, the upcoming ones first (the
// event's end time not passed: one under way counts), the soonest first;
// then the past ones, the most recent first. Paging one at a time walks
// the same order with nothing skipped or repeated.
func TestListTicketsUpcomingThenPast(t *testing.T) {
	tx := testTx(t)
	ctx := context.Background()
	w := newWorld(t, tx, 12)
	fan, other := w.fan(t, tx, "fan"), w.fan(t, tx, "other")
	now := time.Now()
	evFar, relFar := w.event(t, tx, w.tag+" far", now.Add(30*24*time.Hour), 3*time.Hour, "published")
	evSoon, relSoon := w.event(t, tx, w.tag+" soon", now.Add(2*24*time.Hour), 3*time.Hour, "cancelled")
	evNow, relNow := w.event(t, tx, w.tag+" now", now.Add(-time.Hour), 3*time.Hour, "published")
	evYesterday, relYesterday := w.event(t, tx, w.tag+" yesterday", now.Add(-26*time.Hour), 3*time.Hour, "published")
	evLastMonth, relLastMonth := w.event(t, tx, w.tag+" last month", now.Add(-30*24*time.Hour), 3*time.Hour, "published")
	_, far := w.sale(t, tx, fan, evFar, relFar, 1, 5000, now)
	_, soon := w.sale(t, tx, fan, evSoon, relSoon, 2, 5000, now)
	_, current := w.sale(t, tx, fan, evNow, relNow, 1, 5000, now)
	_, yesterday := w.sale(t, tx, fan, evYesterday, relYesterday, 2, 5000, now)
	_, lastMonth := w.sale(t, tx, fan, evLastMonth, relLastMonth, 1, 5000, now)
	w.sale(t, tx, other, evFar, relFar, 1, 5000, now)

	want := []int64{current[0], soon[0], soon[1], far[0], yesterday[1], yesterday[0], lastMonth[0]}
	s := NewService(NewRepository(tx))
	for _, limit := range []int{1, 2, 3, 100} {
		var got []int64
		var all []Ticket
		cursor := ""
		for pages := 0; ; pages++ {
			if pages > 10 {
				t.Fatal("paging never ended")
			}
			page, err := s.ListTickets(ctx, fan, ListParams{Limit: limit, Cursor: cursor})
			if err != nil {
				t.Fatal(err)
			}
			for _, tk := range page.Tickets {
				got = append(got, tk.ID)
				all = append(all, tk)
			}
			if page.NextCursor == "" {
				break
			}
			cursor = page.NextCursor
		}
		if fmt.Sprint(got) != fmt.Sprint(want) {
			t.Errorf("limit %d: tickets %v; want %v", limit, got, want)
			continue
		}
		for i, tk := range all {
			wantPast := i >= 4
			wantStatus := TicketValid
			if tk.Event.ID == evSoon {
				wantStatus = TicketEventCancelled
			}
			if tk.Past != wantPast || tk.Status != wantStatus || tk.Code != "" || tk.PricePaidCents != 5000 || tk.Currency != "USD" || tk.OrderID == 0 {
				t.Errorf("limit %d, ticket %d: %+v; want past %v, status %s, no code", limit, i, tk, wantPast, wantStatus)
			}
		}
	}
}

func TestGetTicket(t *testing.T) {
	tx := testTx(t)
	ctx := context.Background()
	w := newWorld(t, tx, 4)
	fan, other := w.fan(t, tx, "fan"), w.fan(t, tx, "other")
	ev, rel := w.event(t, tx, w.tag+" Match", time.Now().Add(24*time.Hour), 2*time.Hour, "published")
	orderID, tickets := w.sale(t, tx, fan, ev, rel, 1, 6000, time.Now())
	s := NewService(NewRepository(tx))

	tk, err := s.GetTicket(ctx, fan, tickets[0])
	if err != nil || tk.ID != tickets[0] || !strings.HasPrefix(tk.Code, "CODE") || tk.OrderID != orderID || tk.PricePaidCents != 6000 ||
		tk.Status != TicketValid || tk.Past || tk.Seat.SeatNumber != "1" {
		t.Fatalf("GetTicket: %+v, %v", tk, err)
	}
	_, err = s.GetTicket(ctx, other, tickets[0])
	wantCode(t, err, "ticket_not_found")
	// An unsold ticket of the event: nobody's.
	free := queryID(t, tx, `INSERT INTO tickets (event_id, seat_id, release_id) VALUES ($1, $2, $3) RETURNING ticket_id`, ev, w.seats[3], rel)
	_, err = s.GetTicket(ctx, fan, free)
	wantCode(t, err, "ticket_not_found")
}

func TestCursors(t *testing.T) {
	s := NewService(NewRepository(nil))
	ordersCursor := cursor{Kind: kindOrders, At: 1, ID: 1}.encode()
	ticketsCursor := cursor{Kind: kindTickets, At: 1, ID: 1}.encode()
	for name, tc := range map[string]struct {
		cursor string
		list   string
	}{
		"not base64":            {"!!!", kindOrders},
		"not json":              {"bm90IGpzb24", kindOrders},
		"too long":              {ordersCursor + strings.Repeat("A", maxCursorLength), kindOrders},
		"year 0":                {cursor{Kind: kindOrders, At: minCursorAt - 1, ID: 1}.encode(), kindOrders},
		"year 10000":            {cursor{Kind: kindTickets, At: maxCursorAt + 1, ID: 1}.encode(), kindTickets},
		"far past":              {cursor{Kind: kindTickets, Past: true, At: -1 << 62, ID: 1}.encode(), kindTickets},
		"a tickets cursor":      {ticketsCursor, kindOrders},
		"an orders cursor":      {ordersCursor, kindTickets},
		"no ID":                 {cursor{Kind: kindTickets, At: 1}.encode(), kindTickets},
		"an orders cursor past": {cursor{Kind: kindOrders, Past: true, At: 1, ID: 1}.encode(), kindOrders},
	} {
		t.Run(name, func(t *testing.T) {
			var err error
			if tc.list == kindOrders {
				_, err = s.ListOrders(context.Background(), 1, ListParams{Cursor: tc.cursor})
			} else {
				_, err = s.ListTickets(context.Background(), 1, ListParams{Cursor: tc.cursor})
			}
			wantCode(t, err, "invalid_cursor")
		})
	}
	c, err := decodeCursor(cursor{Kind: kindTickets, Past: true, At: 42, ID: 7}.encode(), kindTickets)
	if err != nil || c != (cursor{Kind: kindTickets, Past: true, At: 42, ID: 7}) {
		t.Errorf("round trip: %+v, %v", c, err)
	}
}

// serve sends one request through the handler's routes as fan userID.
func serve(t *testing.T, h *Handler, userID int64, target string) *httptest.ResponseRecorder {
	t.Helper()
	r := chi.NewRouter()
	r.Get("/orders", h.ListOrders)
	r.Get("/orders/{order_id}", h.GetOrder)
	r.Get("/orders/{order_id}/tickets", h.ListOrderTickets)
	r.Get("/tickets", h.ListTickets)
	r.Get("/tickets/{ticket_id}", h.GetTicket)
	req := httptest.NewRequest(http.MethodGet, target, nil)
	if userID != 0 {
		req = req.WithContext(reqctx.WithUserID(req.Context(), userID))
	}
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	return rec
}

func errorCode(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	var body struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("body %q: %v", rec.Body, err)
	}
	return body.Error.Code
}

// The handler's own checks, before any database read.
func TestHandlerRequestChecks(t *testing.T) {
	h := NewHandler(NewService(NewRepository(nil)))
	for _, tc := range []struct {
		target string
		user   int64
		status int
		code   string
	}{
		{"/orders", 0, http.StatusUnauthorized, "unauthenticated"},
		{"/tickets/1", 0, http.StatusUnauthorized, "unauthenticated"},
		{"/orders?limit=0", 1, http.StatusBadRequest, "invalid_query"},
		{"/orders?limit=101", 1, http.StatusBadRequest, "invalid_query"},
		{"/tickets?limit=x", 1, http.StatusBadRequest, "invalid_query"},
		{"/tickets?sort=price", 1, http.StatusBadRequest, "invalid_query"},
		{"/tickets?limit=1&limit=2", 1, http.StatusBadRequest, "invalid_query"},
		{"/orders?cursor=", 1, http.StatusBadRequest, "invalid_cursor"},
		{"/tickets?cursor=nope", 1, http.StatusBadRequest, "invalid_cursor"},
		{"/orders/abc", 1, http.StatusBadRequest, "invalid_order_id"},
		{"/orders/0/tickets", 1, http.StatusBadRequest, "invalid_order_id"},
		{"/tickets/-3", 1, http.StatusBadRequest, "invalid_ticket_id"},
	} {
		t.Run(tc.target, func(t *testing.T) {
			rec := serve(t, h, tc.user, tc.target)
			if rec.Code != tc.status || errorCode(t, rec) != tc.code {
				t.Errorf("%d %s; want %d %s", rec.Code, rec.Body, tc.status, tc.code)
			}
		})
	}
}

// The JSON contract: the ticket code only in GET /tickets/{id} (D10),
// never in the list or the receipt; the order's payment only in
// GET /orders/{id}; next_cursor null on the last page.
func TestHandlerResponses(t *testing.T) {
	tx := testTx(t)
	w := newWorld(t, tx, 4)
	fan := w.fan(t, tx, "fan")
	ev, rel := w.event(t, tx, w.tag+" Fest", time.Now().Add(24*time.Hour), 2*time.Hour, "published")
	orderID, tickets := w.sale(t, tx, fan, ev, rel, 2, 5000, time.Now())
	h := NewHandler(NewService(NewRepository(tx)))
	get := func(target string) string {
		t.Helper()
		rec := serve(t, h, fan, target)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: %d %s", target, rec.Code, rec.Body)
		}
		return rec.Body.String()
	}

	list := get("/tickets")
	if strings.Contains(list, `"code"`) || !strings.Contains(list, `"next_cursor":null`) || !strings.Contains(list, `"status":"valid"`) {
		t.Errorf("GET /tickets: %s; want no code, next_cursor null", list)
	}
	receipt := get(fmt.Sprintf("/orders/%d/tickets", orderID))
	if strings.Contains(receipt, `"code"`) || !strings.Contains(receipt, `"price":5000`) {
		t.Errorf("the receipt: %s; want no code, the price paid", receipt)
	}
	detail := get(fmt.Sprintf("/tickets/%d", tickets[0]))
	if !strings.Contains(detail, `"code":"CODE`) || !strings.Contains(detail, `"venue_name":"`+w.tag+` Arena"`) {
		t.Errorf("GET /tickets/{id}: %s; want its code and event", detail)
	}
	// The hold lines' shapes (build step 6 fixes, item 6).
	for name, body := range map[string]string{"list": list, "receipt": receipt, "ticket": detail} {
		if !strings.Contains(body, `"section":{"section_id":`) || !strings.Contains(body, fmt.Sprintf(`"release":{"release_id":%d,"name":"Standard","type":"standard"}`, rel)) {
			t.Errorf("%s: %s; want section {section_id, name} and release {release_id, name, type}", name, body)
		}
	}
	order := get(fmt.Sprintf("/orders/%d", orderID))
	if !strings.Contains(order, `"payment":{"payment_id":`) || !strings.Contains(order, `"status":"succeeded"`) || !strings.Contains(order, `"total":10000`) {
		t.Errorf("GET /orders/{id}: %s; want its payment and total", order)
	}
	if orders := get("/orders"); strings.Contains(orders, `"payment"`) || !strings.Contains(orders, `"ticket_count":2`) {
		t.Errorf("GET /orders: %s; want no payment, the ticket count", orders)
	}
	if rec := serve(t, h, fan, fmt.Sprintf("/orders/%d", orderID+1_000_000)); rec.Code != http.StatusNotFound || errorCode(t, rec) != "order_not_found" {
		t.Errorf("another order: %d %s; want 404 order_not_found", rec.Code, rec.Body)
	}
}
