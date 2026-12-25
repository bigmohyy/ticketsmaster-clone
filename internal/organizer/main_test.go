package organizer

import (
	"context"
	"fmt"
	"os"
	"testing"

	"github.com/jackc/pgx/v5"
)

// leakDomain ends the email of every user this package's tests create
// (user()), so the leak check counts only this package's rows: other
// packages' tests run at the same time on the same database.
const leakDomain = "@organizer.test.invalid"

// leakTag starts every tag(), so the names of this package's categories,
// subcategories and cities carry it (build step 6 fixes, item 2).
const leakTag = "orgtest"

// TestMain runs the package's tests, then fails the run if they left users,
// holds, organizations, artists, categories, subcategories or cities
// behind in the database (5b review, item 2: a committed test's buyer was
// never deleted; build step 6 fixes, item 2: a committed world's category
// and city; its second round, item 4: organizations and artists). Only this
// package's rows count (its users' email domain, its tag in the names),
// and only growth: rows an earlier run left (a test binary killed by its
// -timeout skips every cleanup) don't fail this one.
func TestMain(m *testing.M) {
	url := os.Getenv("DATABASE_URL")
	if url == "" {
		os.Exit(m.Run())
	}
	before, err := countLeakable(url)
	if err != nil {
		fmt.Fprintln(os.Stderr, "leak check: count before the tests:", err)
		os.Exit(1)
	}
	code := m.Run()
	after, err := countLeakable(url)
	switch {
	case err != nil:
		fmt.Fprintln(os.Stderr, "leak check: count after the tests:", err)
		code = 1
	case after.grewFrom(before):
		fmt.Fprintf(os.Stderr, "leak check: the tests left %d users, %d holds, %d organizations, %d artists, "+
			"%d categories, %d subcategories and %d cities behind (users ending %s, names containing %q)\n",
			after.users-before.users, after.holds-before.holds, after.orgs-before.orgs, after.artists-before.artists,
			after.categories-before.categories, after.subcategories-before.subcategories, after.cities-before.cities,
			leakDomain, leakTag)
		code = 1
	}
	os.Exit(code)
}

type leakCounts struct{ users, holds, orgs, artists, categories, subcategories, cities int }

// grewFrom says whether any count is higher than in before (only growth
// counts: an earlier run's leftovers, or rows another run deletes
// meanwhile, don't).
func (c leakCounts) grewFrom(before leakCounts) bool {
	return c.users > before.users || c.holds > before.holds || c.orgs > before.orgs || c.artists > before.artists ||
		c.categories > before.categories || c.subcategories > before.subcategories || c.cities > before.cities
}

func countLeakable(url string) (leakCounts, error) {
	conn, err := pgx.Connect(context.Background(), url)
	if err != nil {
		return leakCounts{}, err
	}
	defer conn.Close(context.Background())
	var c leakCounts
	err = conn.QueryRow(context.Background(), `
SELECT
  (SELECT count(*) FROM users WHERE email LIKE '%' || $1),
  (SELECT count(*) FROM holds h JOIN users u ON u.user_id = h.user_id WHERE u.email LIKE '%' || $1),
  (SELECT count(*) FROM organizations WHERE strpos(org_name, $2) > 0),
  (SELECT count(*) FROM artists WHERE strpos(artist_name, $2) > 0),
  (SELECT count(*) FROM categories WHERE strpos(category_name, $2) > 0),
  (SELECT count(*) FROM subcategories WHERE strpos(subcategory_name, $2) > 0),
  (SELECT count(*) FROM cities WHERE strpos(city_name, $2) > 0)`,
		leakDomain, leakTag).Scan(&c.users, &c.holds, &c.orgs, &c.artists, &c.categories, &c.subcategories, &c.cities)
	return c, err
}
