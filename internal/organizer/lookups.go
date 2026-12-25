package organizer

import "context"

// SubcategoryGroup is a category with its subcategories, for the event
// form's picker (6.6, E9).
type SubcategoryGroup struct {
	ID            int64             `json:"category_id"`
	Name          string            `json:"name"`
	Subcategories []SubcategoryItem `json:"subcategories"`
}

// SubcategoryItem is one subcategory in the picker.
type SubcategoryItem struct {
	ID   int64  `json:"subcategory_id"`
	Name string `json:"name"`
}

// ArtistItem is one artist in the picker.
type ArtistItem struct {
	ID   int64  `json:"artist_id"`
	Name string `json:"name"`
}

// TeamItem is one team in the matches picker (6.9 G6).
type TeamItem struct {
	ID            int64  `json:"team_id"`
	Name          string `json:"name"`
	SubcategoryID int64  `json:"subcategory_id"`
}

// TeamQuery is the teams picker's filter and page: a NameQuery and,
// optionally, one subcategory (0 = any).
type TeamQuery struct {
	NameQuery
	SubcategoryID int64
}

// TeamPage is one page of teams and the next page's cursor.
type TeamPage struct {
	Teams      []TeamItem
	NextCursor string
}

// CityItem is one city in the venue form's picker.
type CityItem struct {
	ID      int64  `json:"city_id"`
	Name    string `json:"name"`
	Country string `json:"country"`
}

// NameQuery is a picker's filter and page: q a part of the name.
type NameQuery struct {
	Q      string
	Limit  int
	Cursor *nameCursor
}

// ArtistPage is one page of artists and the next page's cursor ("" on the
// last).
type ArtistPage struct {
	Artists    []ArtistItem
	NextCursor string
}

// CityPage is one page of cities and the next page's cursor.
type CityPage struct {
	Cities     []CityItem
	NextCursor string
}

// Lookups reads the shared lists organizers pick IDs from (D8, E9, 6.9
// G6): subcategories, artists, cities and teams. Every member may read them.
type Lookups struct {
	repo *Repository
}

// NewLookups returns the pickers' service.
func NewLookups(repo *Repository) *Lookups {
	return &Lookups{repo: repo}
}

// Subcategories returns every subcategory, grouped by category, both by
// name.
func (l *Lookups) Subcategories(ctx context.Context) ([]SubcategoryGroup, error) {
	return l.repo.subcategoryGroups(ctx)
}

// Artists returns a page of artists by name.
func (l *Lookups) Artists(ctx context.Context, q NameQuery) (ArtistPage, error) {
	items, next, err := l.repo.listArtists(ctx, q)
	if err != nil {
		return ArtistPage{}, err
	}
	page := ArtistPage{Artists: items}
	if next != nil {
		page.NextCursor = next.encode()
	}
	return page, nil
}

// Cities returns a page of cities by name.
func (l *Lookups) Cities(ctx context.Context, q NameQuery) (CityPage, error) {
	items, next, err := l.repo.listCities(ctx, q)
	if err != nil {
		return CityPage{}, err
	}
	page := CityPage{Cities: items}
	if next != nil {
		page.NextCursor = next.encode()
	}
	return page, nil
}

// Teams returns a page of teams by name, optionally of one subcategory.
func (l *Lookups) Teams(ctx context.Context, q TeamQuery) (TeamPage, error) {
	items, next, err := l.repo.listTeams(ctx, q)
	if err != nil {
		return TeamPage{}, err
	}
	page := TeamPage{Teams: items}
	if next != nil {
		page.NextCursor = next.encode()
	}
	return page, nil
}
