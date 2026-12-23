package organizer

import (
	"context"
	"fmt"

	"github.com/bigmohyy/ticketsmaster-clone/internal/db"
)

func (r *Repository) subcategoryGroups(ctx context.Context) ([]SubcategoryGroup, error) {
	rows, err := r.q.ListSubcategories(ctx)
	if err != nil {
		return nil, fmt.Errorf("list subcategories: %w", err)
	}
	groups := []SubcategoryGroup{}
	for _, row := range rows {
		if n := len(groups); n == 0 || groups[n-1].ID != row.CategoryID {
			groups = append(groups, SubcategoryGroup{ID: row.CategoryID, Name: row.CategoryName})
		}
		g := &groups[len(groups)-1]
		g.Subcategories = append(g.Subcategories, SubcategoryItem{ID: row.SubcategoryID, Name: row.SubcategoryName})
	}
	return groups, nil
}

// nameParams is a picker query's filter and cursor in sqlc's form.
func nameParams(q NameQuery) (like *string, afterKey *string, afterID int64) {
	if q.Q != "" {
		l := escapeLike(q.Q)
		like = &l
	}
	if q.Cursor != nil {
		afterKey, afterID = &q.Cursor.Key, q.Cursor.ID
	}
	return like, afterKey, afterID
}

// listArtists returns up to q.Limit artists after q.Cursor and the next
// page's cursor (nil on the last), reading one row more than the page.
func (r *Repository) listArtists(ctx context.Context, q NameQuery) ([]ArtistItem, *nameCursor, error) {
	like, afterKey, afterID := nameParams(q)
	rows, err := r.q.ListArtists(ctx, db.ListArtistsParams{Q: like, AfterKey: afterKey, AfterID: afterID, RowLimit: int32(q.Limit + 1)})
	if err != nil {
		return nil, nil, fmt.Errorf("list artists: %w", err)
	}
	var next *nameCursor
	if len(rows) > q.Limit {
		rows = rows[:q.Limit]
		last := rows[len(rows)-1]
		next = &nameCursor{Key: last.SortKey, ID: last.ArtistID}
	}
	out := make([]ArtistItem, len(rows))
	for i, row := range rows {
		out[i] = ArtistItem{ID: row.ArtistID, Name: row.ArtistName}
	}
	return out, next, nil
}

// listCities is listArtists for cities.
func (r *Repository) listCities(ctx context.Context, q NameQuery) ([]CityItem, *nameCursor, error) {
	like, afterKey, afterID := nameParams(q)
	rows, err := r.q.ListCities(ctx, db.ListCitiesParams{Q: like, AfterKey: afterKey, AfterID: afterID, RowLimit: int32(q.Limit + 1)})
	if err != nil {
		return nil, nil, fmt.Errorf("list cities: %w", err)
	}
	var next *nameCursor
	if len(rows) > q.Limit {
		rows = rows[:q.Limit]
		last := rows[len(rows)-1]
		next = &nameCursor{Key: last.SortKey, ID: last.CityID}
	}
	out := make([]CityItem, len(rows))
	for i, row := range rows {
		out[i] = CityItem{ID: row.CityID, Name: row.CityName, Country: row.Country}
	}
	return out, next, nil
}
