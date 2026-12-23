package organizer

import (
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/apperr"
)

// maxListQueryLen bounds q, a part of a name, in every list.
const maxListQueryLen = 100

// queryReader reads a list's query string strictly: only known parameters,
// each once unless repeatable, every problem collected for one 400.
type queryReader struct {
	values   url.Values
	problems map[string]string
}

// readQuery starts reading r's query string. allowed names every parameter
// the list accepts; repeatable those that may be given more than once.
func readQuery(r *http.Request, allowed, repeatable []string) *queryReader {
	q := &queryReader{problems: map[string]string{}}
	values, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		q.problems["query"] = "is not a valid query string"
	}
	q.values = values
	for _, name := range slices.Sorted(maps.Keys(values)) {
		switch {
		case !slices.Contains(allowed, name):
			if len(q.problems) < maxReportedProblems {
				q.problems[name] = "is not a recognised parameter"
			}
		case len(values[name]) > 1 && !slices.Contains(repeatable, name):
			q.problems[name] = "must be given only once"
		}
	}
	return q
}

// has says whether the parameter was given.
func (q *queryReader) has(name string) bool { return q.values.Has(name) }

// text reads q-like free text: trimmed, 1 to maxListQueryLen characters,
// valid UTF-8 without control characters (it goes to Postgres, where a NUL
// would be a 500). "" when absent.
func (q *queryReader) text(name string) string {
	if !q.values.Has(name) {
		return ""
	}
	s := strings.TrimSpace(q.values.Get(name))
	switch {
	case s == "" || utf8.RuneCountInString(s) > maxListQueryLen:
		q.problems[name] = "must be from 1 to " + strconv.Itoa(maxListQueryLen) + " characters"
	case !utf8.ValidString(s) || hasControl(s):
		q.problems[name] = "must be valid UTF-8 without control characters"
	}
	return s
}

// positiveID reads a positive integer ID; 0 when absent.
func (q *queryReader) positiveID(name string) int64 {
	if !q.values.Has(name) {
		return 0
	}
	n, err := strconv.ParseInt(q.values.Get(name), 10, 64)
	if err != nil || n <= 0 {
		q.problems[name] = "must be a positive integer"
	}
	return n
}

// limit reads the page size: def when absent, else 1 to max.
func (q *queryReader) limit(def, max int) int {
	if !q.values.Has("limit") {
		return def
	}
	n, err := strconv.Atoi(q.values.Get("limit"))
	if err != nil || n < 1 || n > max {
		q.problems["limit"] = "must be a whole number from 1 to " + strconv.Itoa(max)
	}
	return n
}

// oneOf reads a parameter that must be one of choices; def when absent.
func (q *queryReader) oneOf(name, def string, choices []string) string {
	if !q.values.Has(name) {
		return def
	}
	v := q.values.Get(name)
	if !slices.Contains(choices, v) {
		q.problems[name] = "must be one of " + strings.Join(choices, ", ")
	}
	return v
}

// allOf reads a repeatable parameter whose every value must be one of
// choices, without repeats; nil when absent.
func (q *queryReader) allOf(name string, choices []string) []string {
	vs := q.values[name]
	for i, v := range vs {
		if !slices.Contains(choices, v) {
			q.problems[name] = "must be one of " + strings.Join(choices, ", ")
			return nil
		}
		if slices.Contains(vs[:i], v) {
			q.problems[name] = "must not repeat a value"
			return nil
		}
	}
	return vs
}

// err is the 400 for every problem found, or nil.
func (q *queryReader) err() error {
	if len(q.problems) == 0 {
		return nil
	}
	e := apperr.Invalid("invalid_query", "One or more query parameters are invalid.")
	e.Fields = q.problems
	return e
}
