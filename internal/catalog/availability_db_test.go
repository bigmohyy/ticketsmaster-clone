package catalog_test

// Database tests for the sections summary and the ticket list: they run the
// real SQL (skipped without DATABASE_URL; see repository_test.go).

import (
	"context"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/bigmohyy/ticketsmaster-clone/internal/catalog"
)

// availNow is the moment the fixture is read at.
var availNow = time.Date(2029, 5, 3, 12, 0, 0, 0, time.UTC)

// availFixture: one published event (ticket limit 4) with a release of
// every kind, and three sections. At availNow:
//
//	release  price   windows                                  -> tickets are
//	Public   100.00  public open                              -> public
//	Presale  200.00  presale open, public later (vip)         -> presale
//	Later     50.00  public later                             -> not buyable
//	Closed    60.00  public, already closed                   -> not buyable
//	Held      70.00  none (held back)                         -> not buyable
//	Both     300.00  public AND presale open (vip)            -> public
//
//	S1: A1 Public, A2 Presale, A3 Later, A4 Closed, A5 Held, A6 Public but on hold
//	S2: A1 Both, A2 Public, A3 Presale
//	S3: one seat, no ticket
//
// Buyable now: S1A1 (10000), S1A2 (20000 presale), S2A1 (30000), S2A2
// (10000), S2A3 (20000 presale). Ticket IDs follow that seat order.
const availFixture = `
INSERT INTO organizations (org_name) VALUES ('Avail Org');
INSERT INTO cities (city_name, country) VALUES ('Avail City', 'Testland');
INSERT INTO venues (venue_name, city_id) SELECT 'Avail Venue', city_id FROM cities WHERE city_name = 'Avail City';
INSERT INTO categories (category_name) VALUES ('Avail Category');
INSERT INTO subcategories (category_id, subcategory_name)
  SELECT category_id, 'Avail Sub' FROM categories WHERE category_name = 'Avail Category';
INSERT INTO layouts (org_id, venue_id, layout_name, image_path)
  SELECT (SELECT org_id FROM organizations WHERE org_name = 'Avail Org'), venue_id, 'Avail Layout', 'x.png' FROM venues WHERE venue_name = 'Avail Venue';
INSERT INTO sections (layout_id, section_name)
  SELECT layout_id, s FROM layouts, (VALUES ('S1'), ('S2'), ('S3')) AS x (s) WHERE layout_name = 'Avail Layout';
INSERT INTO seats (section_id, row_label, seat_number, seat_rating)
  SELECT sec.section_id, 'A', v.n, v.rating
  FROM sections sec JOIN layouts l USING (layout_id),
       (VALUES ('S1', '1', 5), ('S1', '2', 5), ('S1', '3', 4), ('S1', '4', 4), ('S1', '5', 3), ('S1', '6', 3),
               ('S2', '1', 2), ('S2', '2', NULL), ('S2', '3', 5), ('S3', '1', 1)) AS v (sec, n, rating)
  WHERE l.layout_name = 'Avail Layout' AND sec.section_name = v.sec;
INSERT INTO events (org_id, venue_id, layout_id, subcategory_id, event_name, event_status, ticket_limit, starts_at, ends_at)
  SELECT o.org_id, l.venue_id, l.layout_id, sc.subcategory_id, 'Avail Event', 'published', 4,
         '2029-07-01 20:00+00', '2029-07-01 23:00+00'
  FROM organizations o, layouts l, subcategories sc
  WHERE o.org_name = 'Avail Org' AND l.layout_name = 'Avail Layout' AND sc.subcategory_name = 'Avail Sub';
INSERT INTO releases (event_id, release_name, release_type, price)
  SELECT event_id, r.name, r.type, r.price FROM events,
    (VALUES ('Public', 'standard', 100.00), ('Presale', 'vip', 200.00), ('Later', 'standard', 50.00),
            ('Closed', 'standard', 60.00), ('Held', 'standard', 70.00), ('Both', 'vip', 300.00)) AS r (name, type, price)
  WHERE event_name = 'Avail Event';
INSERT INTO release_windows (release_id, event_id, starts_at, ends_at, presale_code)
  SELECT r.release_id, r.event_id, w.starts::timestamptz, w.ends::timestamptz, w.code
  FROM releases r JOIN events e USING (event_id),
    (VALUES ('Public',  '2029-05-01 00:00+00', '2029-06-01 00:00+00', NULL),
            ('Presale', '2029-05-01 00:00+00', '2029-05-10 00:00+00', 'CODE'),
            ('Presale', '2029-05-20 00:00+00', '2029-06-01 00:00+00', NULL),
            ('Later',   '2029-05-20 00:00+00', '2029-06-01 00:00+00', NULL),
            ('Closed',  '2029-04-01 00:00+00', '2029-04-15 00:00+00', NULL),
            ('Both',    '2029-05-01 00:00+00', '2029-06-01 00:00+00', NULL),
            ('Both',    '2029-04-25 00:00+00', '2029-05-10 00:00+00', 'BOTH')) AS w (rel, starts, ends, code)
  WHERE e.event_name = 'Avail Event' AND r.release_name = w.rel;
INSERT INTO tickets (event_id, seat_id, release_id)
  SELECT e.event_id, st.seat_id, r.release_id
  FROM (VALUES ('S1', '1', 'Public'), ('S1', '2', 'Presale'), ('S1', '3', 'Later'), ('S1', '4', 'Closed'),
               ('S1', '5', 'Held'), ('S1', '6', 'Public'),
               ('S2', '1', 'Both'), ('S2', '2', 'Public'), ('S2', '3', 'Presale')) AS v (sec, n, rel)
  JOIN events e ON e.event_name = 'Avail Event'
  JOIN sections sec ON sec.layout_id = e.layout_id AND sec.section_name = v.sec
  JOIN seats st ON st.section_id = sec.section_id AND st.seat_number = v.n
  JOIN releases r ON r.event_id = e.event_id AND r.release_name = v.rel
  ORDER BY sec.section_name, st.seat_number;
INSERT INTO users (email, password_hash, first_name, last_name) VALUES ('avail@user.example', 'x', 'A', 'U');
INSERT INTO holds (user_id, event_id, expires_at)
  SELECT u.user_id, e.event_id, now() + interval '10 minutes' FROM users u, events e
  WHERE u.email = 'avail@user.example' AND e.event_name = 'Avail Event';
UPDATE tickets t SET ticket_status = 'held', held_price = 100.00, hold_id = (SELECT max(hold_id) FROM holds)
  FROM seats st JOIN sections sec USING (section_id)
  WHERE t.seat_id = st.seat_id AND sec.section_name = 'S1' AND st.seat_number = '6'
    AND t.event_id = (SELECT event_id FROM events WHERE event_name = 'Avail Event');
`

// availSetup loads the fixture and returns a service reading the real
// repository at availNow, plus the event ID and the ticket IDs by seat
// ("S1A1", ...).
func availSetup(t *testing.T) (pgx.Tx, *catalog.Service, int64, map[string]int64) {
	t.Helper()
	tx, eventID, ids := loadAvailFixture(t)
	return tx, serviceAt(tx, availNow), eventID, ids
}

// serviceAt returns a service reading the repository on tx, for which the
// time is always at.
func serviceAt(tx pgx.Tx, at time.Time) *catalog.Service {
	repo := catalog.NewRepository(tx)
	return catalog.NewService(catalog.Sources{
		Events: repo, Layouts: repo, Sections: repo, Sales: repo, Tickets: repo, Availability: repo,
	}, func() time.Time { return at })
}

// loadAvailFixture loads availFixture and returns the event ID and the
// ticket IDs by seat.
func loadAvailFixture(t *testing.T) (pgx.Tx, int64, map[string]int64) {
	t.Helper()
	tx := testTx(t)
	ctx := context.Background()
	if _, err := tx.Exec(ctx, availFixture); err != nil {
		t.Fatalf("fixture: %v", err)
	}
	var eventID int64
	if err := tx.QueryRow(ctx, `SELECT event_id FROM events WHERE event_name = 'Avail Event'`).Scan(&eventID); err != nil {
		t.Fatal(err)
	}
	rows, err := tx.Query(ctx, `
		SELECT sec.section_name || st.row_label || st.seat_number, t.ticket_id
		FROM tickets t JOIN seats st USING (seat_id) JOIN sections sec USING (section_id)
		WHERE t.event_id = $1`, eventID)
	if err != nil {
		t.Fatal(err)
	}
	ids := map[string]int64{}
	for rows.Next() {
		var seat string
		var id int64
		if err := rows.Scan(&seat, &id); err != nil {
			t.Fatal(err)
		}
		ids[seat] = id
	}
	return tx, eventID, ids
}

// listAll pages through the whole ticket list, limit tickets at a time, and
// returns the ticket IDs in order.
func listAll(t *testing.T, svc *catalog.Service, eventID int64, q catalog.TicketListQuery) []int64 {
	t.Helper()
	var ids []int64
	for page := 0; ; page++ {
		if page > 20 {
			t.Fatal("paging never ended")
		}
		list, err := svc.TicketList(context.Background(), eventID, q)
		if err != nil {
			t.Fatalf("TicketList: %v", err)
		}
		for _, tk := range list.Tickets {
			ids = append(ids, tk.TicketID)
		}
		if list.NextCursor == "" {
			return ids
		}
		q.Cursor = list.NextCursor
	}
}

func TestSectionsSummaryCountsBuyableTickets(t *testing.T) {
	_, svc, eventID, _ := availSetup(t)

	summary, err := svc.SectionsSummary(context.Background(), eventID, catalog.TicketFilters{})
	if err != nil {
		t.Fatalf("SectionsSummary: %v", err)
	}
	want := []struct {
		name               string
		available, presale int64
		lowest, highest    int64 // 0 = null
	}{
		{"S1", 2, 1, 10000, 20000},
		{"S2", 3, 1, 10000, 30000},
		{"S3", 0, 0, 0, 0}, // listed even with nothing for sale
	}
	if len(summary.Sections) != len(want) {
		t.Fatalf("sections = %+v", summary.Sections)
	}
	for i, w := range want {
		s := summary.Sections[i]
		if s.Name != w.name || s.AvailableTickets != w.available || s.PresaleTickets != w.presale {
			t.Errorf("section %s = %+v, want %d available, %d presale", w.name, s, w.available, w.presale)
		}
		if w.lowest == 0 {
			if s.MinPriceCents != nil || s.MaxPriceCents != nil {
				t.Errorf("section %s prices = %v..%v, want null", w.name, s.MinPriceCents, s.MaxPriceCents)
			}
		} else if s.MinPriceCents == nil || *s.MinPriceCents != w.lowest || *s.MaxPriceCents != w.highest {
			t.Errorf("section %s prices = %v..%v, want %d..%d", w.name, s.MinPriceCents, s.MaxPriceCents, w.lowest, w.highest)
		}
	}
}

func TestAvailabilityFilters(t *testing.T) {
	_, svc, eventID, ids := availSetup(t)
	p := func(n int64) *int64 { return &n }

	tests := []struct {
		name       string
		f          catalog.TicketFilters
		wantCounts [3]int64 // S1, S2, S3 in the summary
		wantSeats  []string // the ticket list, by price
	}{
		{"min price", catalog.TicketFilters{MinPriceCents: p(15000)}, [3]int64{1, 2, 0},
			[]string{"S1A2", "S2A3", "S2A1"}},
		{"max price", catalog.TicketFilters{MaxPriceCents: p(10000)}, [3]int64{1, 1, 0},
			[]string{"S1A1", "S2A2"}},
		{"vip only", catalog.TicketFilters{ReleaseType: "vip"}, [3]int64{1, 2, 0},
			[]string{"S1A2", "S2A3", "S2A1"}},
		{"quantity 3: only S2 has 3", catalog.TicketFilters{Quantity: 3}, [3]int64{0, 3, 0},
			[]string{"S2A2", "S2A3", "S2A1"}},
		{"quantity counts after the other filters", catalog.TicketFilters{Quantity: 2, ReleaseType: "vip"}, [3]int64{0, 2, 0},
			[]string{"S2A3", "S2A1"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			summary, err := svc.SectionsSummary(context.Background(), eventID, tt.f)
			if err != nil {
				t.Fatal(err)
			}
			for i, s := range summary.Sections {
				if s.AvailableTickets != tt.wantCounts[i] {
					t.Errorf("summary %s = %d, want %d", s.Name, s.AvailableTickets, tt.wantCounts[i])
				}
			}

			got := listAll(t, svc, eventID, catalog.TicketListQuery{Filters: tt.f, Sort: catalog.SortPrice, Limit: 100})
			want := make([]int64, len(tt.wantSeats))
			for i, seat := range tt.wantSeats {
				want[i] = ids[seat]
			}
			if !equalIDs(got, want) {
				t.Errorf("list = %v, want %v (%v)", got, want, tt.wantSeats)
			}
		})
	}
}

func TestTicketListSortsAndPagesWithoutGapsOrRepeats(t *testing.T) {
	_, svc, eventID, ids := availSetup(t)

	tests := []struct {
		sort  catalog.TicketSort
		seats []string
	}{
		// Equal prices are ordered by ticket ID.
		{catalog.SortPrice, []string{"S1A1", "S2A2", "S1A2", "S2A3", "S2A1"}},
		{catalog.SortPriceDesc, []string{"S2A1", "S2A3", "S1A2", "S2A2", "S1A1"}},
		// Rating 5 first (cheapest first among them), then 2, then no rating.
		{catalog.SortBest, []string{"S1A1", "S1A2", "S2A3", "S2A1", "S2A2"}},
	}
	for _, tt := range tests {
		t.Run(string(tt.sort), func(t *testing.T) {
			want := make([]int64, len(tt.seats))
			for i, seat := range tt.seats {
				want[i] = ids[seat]
			}
			// Every page size, from one ticket per page to all in one page.
			for limit := 1; limit <= 6; limit++ {
				got := listAll(t, svc, eventID, catalog.TicketListQuery{Sort: tt.sort, Limit: limit})
				if !equalIDs(got, want) {
					t.Errorf("limit %d: %v, want %v (%v)", limit, got, want, tt.seats)
				}
			}
		})
	}
}

func TestTicketListMarksPresaleTickets(t *testing.T) {
	_, svc, eventID, ids := availSetup(t)

	list, err := svc.TicketList(context.Background(), eventID, catalog.TicketListQuery{Sort: catalog.SortPrice, Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	presale := map[int64]bool{}
	for _, tk := range list.Tickets {
		presale[tk.TicketID] = tk.Presale
	}
	// Both has a public AND a presale window open: public wins.
	for seat, want := range map[string]bool{"S1A1": false, "S1A2": true, "S2A1": false, "S2A2": false, "S2A3": true} {
		if presale[ids[seat]] != want {
			t.Errorf("%s presale = %v, want %v", seat, presale[ids[seat]], want)
		}
	}
}

// TestSQLAndGoAgreeOnWhatIsBuyable checks decision 13: the "buyable now"
// rule exists in SQL (summary, list) and in Go (section detail). On the
// same data, at the same moment, both must pick the same tickets and the
// same presale flags.
func TestSQLAndGoAgreeOnWhatIsBuyable(t *testing.T) {
	tx, svc, eventID, _ := availSetup(t)

	goBuyable := buyableByGo(t, tx, svc, eventID)
	sqlBuyable := buyableBySQL(t, svc, eventID)

	if len(goBuyable) != 5 {
		t.Fatalf("Go found %v; want the 5 buyable tickets", goBuyable)
	}
	compareBuyable(t, goBuyable, sqlBuyable)
}

// TestSQLAndGoAgreeAtWindowEdges checks the one place the two rules could
// drift apart: a window that opens or closes exactly now. Both treat a
// window as open from starts_at (included) to ends_at (excluded).
func TestSQLAndGoAgreeAtWindowEdges(t *testing.T) {
	tx, eventID, _ := loadAvailFixture(t)
	edges := []string{
		"2029-05-01T00:00:00Z", // Public, Presale's presale and Both open
		"2029-05-10T00:00:00Z", // Presale's and Both's presale windows close
		"2029-05-20T00:00:00Z", // Presale's public window and Later open
		"2029-06-01T00:00:00Z", // every public window closes
		"2029-04-15T00:00:00Z", // Closed closes
	}
	for _, edge := range edges {
		at, err := time.Parse(time.RFC3339, edge)
		if err != nil {
			t.Fatal(err)
		}
		for _, moment := range []time.Time{at.Add(-time.Microsecond), at, at.Add(time.Microsecond)} {
			t.Run(moment.Format(time.RFC3339Nano), func(t *testing.T) {
				svc := serviceAt(tx, moment)
				compareBuyable(t, buyableByGo(t, tx, svc, eventID), buyableBySQL(t, svc, eventID))
			})
		}
	}
}

// compareBuyable fails the test unless Go and SQL found the same tickets
// with the same presale flags.
func compareBuyable(t *testing.T, goBuyable, sqlBuyable map[int64]bool) {
	t.Helper()
	if len(sqlBuyable) != len(goBuyable) {
		t.Fatalf("Go found %v, SQL found %v; want the same tickets", goBuyable, sqlBuyable)
	}
	for id, presale := range goBuyable {
		if sqlPresale, ok := sqlBuyable[id]; !ok || sqlPresale != presale {
			t.Errorf("ticket %d: Go presale=%v, SQL found=%v presale=%v", id, presale, ok, sqlPresale)
		}
	}
}

// eventSectionIDs returns the IDs of every section of the event's layout.
func eventSectionIDs(t *testing.T, tx pgx.Tx, eventID int64) []int64 {
	t.Helper()
	rows, err := tx.Query(context.Background(), `
		SELECT sec.section_id FROM sections sec JOIN events e ON e.layout_id = sec.layout_id
		WHERE e.event_id = $1 ORDER BY sec.section_id`, eventID)
	if err != nil {
		t.Fatal(err)
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	if err != nil {
		t.Fatal(err)
	}
	return ids
}

// buyableByGo returns what section detail (the Go rule) shows as buyable:
// ticket ID -> presale.
func buyableByGo(t *testing.T, tx pgx.Tx, svc *catalog.Service, eventID int64) map[int64]bool {
	t.Helper()
	ctx := context.Background()
	goBuyable := map[int64]bool{}
	for _, sectionID := range eventSectionIDs(t, tx, eventID) {
		page, err := svc.SectionPage(ctx, eventID, sectionID)
		if err != nil {
			t.Fatalf("SectionPage %d: %v", sectionID, err)
		}
		for _, seat := range page.Seats {
			switch seat.Status {
			case catalog.SeatAvailable:
				goBuyable[*seat.TicketID] = false
			case catalog.SeatPresale:
				goBuyable[*seat.TicketID] = true
			}
		}
	}
	return goBuyable
}

// buyableBySQL returns what the ticket list (the SQL rule) shows as
// buyable: ticket ID -> presale.
func buyableBySQL(t *testing.T, svc *catalog.Service, eventID int64) map[int64]bool {
	t.Helper()
	list, err := svc.TicketList(context.Background(), eventID, catalog.TicketListQuery{Sort: catalog.SortPrice, Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	sqlBuyable := map[int64]bool{}
	for _, tk := range list.Tickets {
		sqlBuyable[tk.TicketID] = tk.Presale
	}
	return sqlBuyable
}

// mapCache is an in-memory catalog.Cache.
type mapCache struct {
	mu   sync.Mutex
	data map[string][]byte
}

func (c *mapCache) Get(_ context.Context, key string) ([]byte, bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	v, ok := c.data[key]
	return v, ok, nil
}

func (c *mapCache) Set(_ context.Context, key string, value []byte, _ time.Duration) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.data[key] = value
	return nil
}

func (c *mapCache) TTL(_ context.Context, key string) (time.Duration, bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	_, ok := c.data[key]
	return time.Hour, ok, nil
}

func (c *mapCache) SetMany(ctx context.Context, values map[string][]byte, ttl time.Duration) error {
	for k, v := range values {
		_ = c.Set(ctx, k, v, ttl)
	}
	return nil
}

// Everything the cache stores goes through JSON. Section detail served from
// the cache (prices, window times, seat map) must be exactly what it is
// without the cache: nothing lost or changed on the way.
func TestSectionPageIsTheSameFromTheCache(t *testing.T) {
	tx, plain, eventID, _ := availSetup(t)
	repo := catalog.NewRepository(tx)
	cachedStore := catalog.NewCachedStore(repo, &mapCache{data: map[string][]byte{}})
	cached := catalog.NewService(catalog.Sources{
		Layouts: cachedStore, Sections: cachedStore, Sales: cachedStore, Tickets: cachedStore, Availability: repo,
	}, func() time.Time { return availNow })
	ctx := context.Background()

	for _, sectionID := range eventSectionIDs(t, tx, eventID) {
		want, err := plain.SectionPage(ctx, eventID, sectionID)
		if err != nil {
			t.Fatalf("SectionPage %d: %v", sectionID, err)
		}
		// The first call fills the cache, the second is served from it.
		for _, call := range []string{"miss", "hit"} {
			got, err := cached.SectionPage(ctx, eventID, sectionID)
			if err != nil {
				t.Fatalf("cached SectionPage %d (%s): %v", sectionID, call, err)
			}
			if !reflect.DeepEqual(got, want) {
				t.Errorf("section %d (%s):\n got %+v\nwant %+v", sectionID, call, got, want)
			}
		}
	}
}

// A cancelled event, and (6.8 P3/P4) a postponed one, sell nothing: both
// SQL copies of the "buyable now" rule agree.
func TestCancelledEventHasNothingForSale(t *testing.T) {
	for _, status := range []string{"cancelled", "postponed"} {
		t.Run(status, func(t *testing.T) { nothingForSale(t, status) })
	}
}

func nothingForSale(t *testing.T, status string) {
	tx, svc, eventID, _ := availSetup(t)
	if _, err := tx.Exec(context.Background(), `UPDATE events SET event_status = $2 WHERE event_id = $1`, eventID, status); err != nil {
		t.Fatal(err)
	}

	summary, err := svc.SectionsSummary(context.Background(), eventID, catalog.TicketFilters{})
	if err != nil {
		t.Fatal(err)
	}
	if len(summary.Sections) != 3 {
		t.Errorf("sections = %d, want all 3 listed", len(summary.Sections))
	}
	for _, s := range summary.Sections {
		if s.AvailableTickets != 0 {
			t.Errorf("section %s = %d, want 0", s.Name, s.AvailableTickets)
		}
	}
	list, err := svc.TicketList(context.Background(), eventID, catalog.TicketListQuery{Sort: catalog.SortPrice, Limit: 20})
	if err != nil || len(list.Tickets) != 0 {
		t.Errorf("list = %+v, %v; want empty", list.Tickets, err)
	}
}

func equalIDs(a, b []int64) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// The "buyable now" rule, the filters and quantity are written twice in SQL
// (ListSectionAvailability and ListBuyableTickets). This test fails as soon
// as the two copies drift apart: for every filter combination, and at the
// moments windows open and close, the summary's numbers for each section
// must be exactly what the ticket list returns for it.
func TestSummaryAndListAgree(t *testing.T) {
	tx, eventID, _ := loadAvailFixture(t)
	p := func(n int64) *int64 { return &n }

	filters := map[string]catalog.TicketFilters{
		"none":           {},
		"min price":      {MinPriceCents: p(15000)},
		"max price":      {MaxPriceCents: p(10000)},
		"price range":    {MinPriceCents: p(10000), MaxPriceCents: p(20000)},
		"vip":            {ReleaseType: "vip"},
		"standard":       {ReleaseType: "standard"},
		"quantity 2":     {Quantity: 2},
		"quantity 3":     {Quantity: 3},
		"quantity + vip": {Quantity: 2, ReleaseType: "vip"},
		"nothing left":   {MinPriceCents: p(99999999)},
	}
	moments := []time.Time{availNow}
	for _, edge := range []string{"2029-05-01T00:00:00Z", "2029-05-10T00:00:00Z", "2029-05-20T00:00:00Z", "2029-06-01T00:00:00Z"} {
		at, err := time.Parse(time.RFC3339, edge)
		if err != nil {
			t.Fatal(err)
		}
		moments = append(moments, at.Add(-time.Microsecond), at)
	}

	for _, moment := range moments {
		svc := serviceAt(tx, moment)
		for name, f := range filters {
			t.Run(moment.Format(time.RFC3339Nano)+"/"+name, func(t *testing.T) {
				summary, err := svc.SectionsSummary(context.Background(), eventID, f)
				if err != nil {
					t.Fatal(err)
				}
				list, err := svc.TicketList(context.Background(), eventID, catalog.TicketListQuery{Filters: f, Sort: catalog.SortPrice, Limit: 100})
				if err != nil {
					t.Fatal(err)
				}

				// What the list says, per section.
				type stats struct {
					count, presale int64
					min, max       int64
				}
				fromList := map[int64]*stats{}
				for _, tk := range list.Tickets {
					s := fromList[tk.SectionID]
					if s == nil {
						s = &stats{min: tk.PriceCents, max: tk.PriceCents}
						fromList[tk.SectionID] = s
					}
					s.count++
					if tk.Presale {
						s.presale++
					}
					s.min = min(s.min, tk.PriceCents)
					s.max = max(s.max, tk.PriceCents)
				}

				for _, sec := range summary.Sections {
					want := fromList[sec.SectionID]
					if want == nil {
						if sec.AvailableTickets != 0 || sec.MinPriceCents != nil {
							t.Errorf("section %s: summary %+v, but the list has nothing in it", sec.Name, sec)
						}
						continue
					}
					if sec.AvailableTickets != want.count || sec.PresaleTickets != want.presale ||
						sec.MinPriceCents == nil || *sec.MinPriceCents != want.min || *sec.MaxPriceCents != want.max {
						t.Errorf("section %s: summary %d tickets (%d presale) %v..%v, list %d (%d presale) %d..%d",
							sec.Name, sec.AvailableTickets, sec.PresaleTickets, sec.MinPriceCents, sec.MaxPriceCents,
							want.count, want.presale, want.min, want.max)
					}
					delete(fromList, sec.SectionID)
				}
				if len(fromList) != 0 {
					t.Errorf("the list has tickets in sections the summary doesn't show: %v", fromList)
				}
			})
		}
	}
}

// "A ticket's seat is in its event's layout" is a rule the database can't
// enforce. If it is ever broken (a bad import, an organizer bug), the
// summary and the list must still only count the event's own layout, read
// from events.layout_id in the query, never a value passed in.
func TestTicketsOutsideTheEventsLayoutAreIgnored(t *testing.T) {
	tx, svc, eventID, ids := availSetup(t)
	ctx := context.Background()

	// A second layout at the same venue, with one seat, and a ticket for
	// this event on that seat, in a release that is on sale now.
	if _, err := tx.Exec(ctx, `
		INSERT INTO layouts (org_id, venue_id, layout_name, image_path)
		  SELECT (SELECT org_id FROM organizations WHERE org_name = 'Avail Org'), venue_id, 'Avail Other Layout', 'y.png' FROM venues WHERE venue_name = 'Avail Venue';
		INSERT INTO sections (layout_id, section_name)
		  SELECT layout_id, 'OTHER' FROM layouts WHERE layout_name = 'Avail Other Layout';
		INSERT INTO seats (section_id, row_label, seat_number)
		  SELECT s.section_id, 'Z', '1' FROM sections s JOIN layouts l USING (layout_id)
		  WHERE l.layout_name = 'Avail Other Layout';
		INSERT INTO tickets (event_id, seat_id, release_id)
		  SELECT e.event_id, st.seat_id, r.release_id
		  FROM events e
		  JOIN releases r ON r.event_id = e.event_id AND r.release_name = 'Public'
		  JOIN seats st ON st.row_label = 'Z'
		  JOIN sections s ON s.section_id = st.section_id AND s.section_name = 'OTHER'
		  WHERE e.event_name = 'Avail Event';
	`); err != nil {
		t.Fatalf("plant a ticket outside the layout: %v", err)
	}

	summary, err := svc.SectionsSummary(ctx, eventID, catalog.TicketFilters{})
	if err != nil {
		t.Fatal(err)
	}
	if len(summary.Sections) != 3 {
		t.Errorf("summary has %d sections, want only the event's own 3", len(summary.Sections))
	}
	var total int64
	for _, s := range summary.Sections {
		total += s.AvailableTickets
	}
	if total != 5 {
		t.Errorf("summary counts %d tickets, want the 5 in the event's layout", total)
	}

	got := listAll(t, svc, eventID, catalog.TicketListQuery{Sort: catalog.SortPrice, Limit: 100})
	want := []int64{ids["S1A1"], ids["S2A2"], ids["S1A2"], ids["S2A3"], ids["S2A1"]}
	if !equalIDs(got, want) {
		t.Errorf("list = %v, want only the event's layout %v", got, want)
	}
}
