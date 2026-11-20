package catalog

import (
	"maps"
	"math"
	"net/http"
	"net/url"
	"slices"
	"strconv"

	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/apperr"
)

// Query parameter limits. These are shape checks only.
const (
	defaultPageSize = 20
	maxPageSize     = 100
	// maxQuantity is only the largest ticket_limit the schema can store (an
	// integer column). The real limit is each event's own ticket_limit,
	// checked by the service (decided 2026-11-20: no fixed API-wide cap).
	maxQuantity = math.MaxInt32
	// maxUnknownReported is how many unknown parameter names an error
	// lists by name; the rest are only counted.
	maxUnknownReported = 10
)

// filterParams are the parameters both availability endpoints take.
var filterParams = []string{"min_price", "max_price", "quantity", "release_type"}

// queryProblems collects what is wrong with a request's query parameters,
// one message per parameter, so the client can fix them all at once.
type queryProblems map[string]string

// err returns the problems as one 400 invalid_query error, or nil if there
// are none.
func (p queryProblems) err() error {
	if len(p) == 0 {
		return nil
	}
	e := apperr.Invalid("invalid_query", "One or more query parameters are invalid.")
	e.Fields = p
	return e
}

// strictQuery parses the query string and checks it holds only the allowed
// parameters, each at most once (decision 14: unknown names are refused, so
// a typo like ?min_prise=100 is reported instead of silently ignored).
func strictQuery(r *http.Request, allowed []string, problems queryProblems) url.Values {
	values, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		problems["query"] = "is not a valid query string"
		return url.Values{}
	}
	isAllowed := make(map[string]bool, len(allowed))
	for _, name := range allowed {
		isAllowed[name] = true
	}
	// Names in order, so the same request always reports the same names.
	names := slices.Sorted(maps.Keys(values))
	unknown := 0
	for _, name := range names {
		switch {
		case !isAllowed[name]:
			// Each unknown name is echoed back in the error, so only the
			// first few are: a request with thousands of junk names must
			// not get an error body (and log line) that repeats them all.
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

// parseFilters reads the filter parameters.
func parseFilters(q url.Values, problems queryProblems) TicketFilters {
	var f TicketFilters
	f.MinPriceCents = optionalInt(q, "min_price", 0, 1<<53, problems)
	f.MaxPriceCents = optionalInt(q, "max_price", 0, 1<<53, problems)
	if f.MinPriceCents != nil && f.MaxPriceCents != nil && *f.MinPriceCents > *f.MaxPriceCents {
		problems["min_price"] = "must not be greater than max_price"
	}
	if n := optionalInt(q, "quantity", 1, maxQuantity, problems); n != nil {
		f.Quantity = int(*n)
	}
	if q.Has("release_type") {
		switch t := q.Get("release_type"); t {
		case "standard", "vip":
			f.ReleaseType = t
		default:
			problems["release_type"] = "must be standard or vip"
		}
	}
	return f
}

// parseListParams reads the ticket list's own parameters: sort, limit and
// cursor.
func parseListParams(q url.Values, problems queryProblems) (TicketSort, int, string) {
	sort := SortPrice
	if q.Has("sort") {
		switch s := TicketSort(q.Get("sort")); s {
		case SortPrice, SortPriceDesc, SortBest:
			sort = s
		default:
			problems["sort"] = "must be price, -price or best"
		}
	}

	limit := defaultPageSize
	if n := optionalInt(q, "limit", 1, maxPageSize, problems); n != nil {
		limit = int(*n)
	}

	// The cursor is checked by the service (decodeCursor), which answers
	// invalid_cursor for anything it didn't make; an empty one is refused by
	// the handler.
	return sort, limit, q.Get("cursor")
}

// optionalInt reads a whole number between minimum and maximum, or returns
// nil when the parameter is absent. A present but invalid value (empty, not
// a number, out of range) is a problem, not "absent".
func optionalInt(q url.Values, name string, minimum, maximum int64, problems queryProblems) *int64 {
	if !q.Has(name) {
		return nil
	}
	n, err := strconv.ParseInt(q.Get(name), 10, 64)
	if err != nil || n < minimum || n > maximum {
		problems[name] = "must be a whole number from " + strconv.FormatInt(minimum, 10) +
			" to " + strconv.FormatInt(maximum, 10)
		return nil
	}
	return &n
}
