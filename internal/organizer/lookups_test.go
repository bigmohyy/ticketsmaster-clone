package organizer

import (
	"slices"
	"strings"
	"testing"
)

func TestLookups(t *testing.T) {
	tx := testTx(t)
	lookups := NewLookups(NewRepository(tx))
	cat := insertID(t, tx, `INSERT INTO categories (category_name) VALUES ($1) RETURNING category_id`, "Lookup Cat "+tag())
	subB := insertID(t, tx, `INSERT INTO subcategories (category_id, subcategory_name) VALUES ($1, 'B sub') RETURNING subcategory_id`, cat)
	subA := insertID(t, tx, `INSERT INTO subcategories (category_id, subcategory_name) VALUES ($1, 'A sub') RETURNING subcategory_id`, cat)

	groups, err := lookups.Subcategories(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var found *SubcategoryGroup
	for i := range groups {
		if groups[i].ID == cat {
			found = &groups[i]
		}
	}
	if found == nil || len(found.Subcategories) != 2 || found.Subcategories[0].ID != subA || found.Subcategories[1].ID != subB {
		t.Errorf("the category's group = %+v, want A sub then B sub", found)
	}

	// Artists and cities by name, paged, q a part of the name (escaped).
	prefix := "Zq" + tag()
	for _, name := range []string{"b", "A", "c 50%"} {
		insertID(t, tx, `INSERT INTO artists (artist_name) VALUES ($1) RETURNING artist_id`, prefix+" "+name)
		insertID(t, tx, `INSERT INTO cities (city_name, country) VALUES ($1, 'Testland') RETURNING city_id`, prefix+" "+name)
	}
	want := []string{prefix + " A", prefix + " b", prefix + " c 50%"}
	for _, limit := range []int{1, 2, 5} {
		var artists, cities []string
		for q, pages := (NameQuery{Q: prefix, Limit: limit}), 0; ; pages++ {
			if pages > 10 {
				t.Fatal("artists: too many pages (a cursor repeating a page?)")
			}
			page, err := lookups.Artists(ctx, q)
			if err != nil {
				t.Fatal(err)
			}
			for _, a := range page.Artists {
				artists = append(artists, a.Name)
			}
			if page.NextCursor == "" {
				break
			}
			if q.Cursor, err = decodeNameCursor(page.NextCursor); err != nil {
				t.Fatal(err)
			}
		}
		for q, pages := (NameQuery{Q: prefix, Limit: limit}), 0; ; pages++ {
			if pages > 10 {
				t.Fatal("cities: too many pages (a cursor repeating a page?)")
			}
			page, err := lookups.Cities(ctx, q)
			if err != nil {
				t.Fatal(err)
			}
			for _, c := range page.Cities {
				if c.Country != "Testland" {
					t.Errorf("city %+v", c)
				}
				cities = append(cities, c.Name)
			}
			if page.NextCursor == "" {
				break
			}
			if q.Cursor, err = decodeNameCursor(page.NextCursor); err != nil {
				t.Fatal(err)
			}
		}
		if !slices.Equal(artists, want) || !slices.Equal(cities, want) {
			t.Errorf("limit %d: artists %v, cities %v; want %v", limit, artists, cities, want)
		}
	}
	if page, err := lookups.Artists(ctx, NameQuery{Q: prefix + " c 50%", Limit: 5}); err != nil || len(page.Artists) != 1 {
		t.Errorf("q with %%: %+v, %v", page.Artists, err)
	}
	if page, err := lookups.Artists(ctx, NameQuery{Q: prefix + " %", Limit: 5}); err != nil || len(page.Artists) != 0 {
		t.Errorf("q %% is a wildcard: %+v, %v", page.Artists, err)
	}
	// Names equal once lower-cased and trimmed page by ID.
	twin := "Zt" + tag()
	var twins []int64
	for _, name := range []string{twin, strings.ToUpper(twin) + " ", " " + twin} {
		twins = append(twins, insertID(t, tx, `INSERT INTO artists (artist_name) VALUES ($1) RETURNING artist_id`, name))
	}
	var got []int64
	for q, pages := (NameQuery{Q: twin, Limit: 1}), 0; pages < 5; pages++ {
		page, err := lookups.Artists(ctx, q)
		if err != nil {
			t.Fatal(err)
		}
		for _, a := range page.Artists {
			got = append(got, a.ID)
		}
		if page.NextCursor == "" {
			break
		}
		if q.Cursor, err = decodeNameCursor(page.NextCursor); err != nil {
			t.Fatal(err)
		}
	}
	if !slices.Equal(got, twins) {
		t.Errorf("artists with the same name: %v, want %v (by ID)", got, twins)
	}
}
