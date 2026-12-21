package orders

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"time"

	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/apperr"
)

// errInvalidCursor is returned for a cursor that is malformed or was made
// for the other list. The fix is always the same: start again from the
// first page.
var errInvalidCursor = func() error {
	e := apperr.Invalid("invalid_cursor", "This cursor is not valid for this request. Start again from the first page.")
	e.Fields = map[string]string{"cursor": "is not a cursor from this list"}
	return e
}()

// maxCursorLength bounds the cursor a client may send. Real ones are
// about 60 characters.
const maxCursorLength = 200

// The range of a cursor's time, in Unix microseconds: years 1 to 9999.
var (
	minCursorAt = time.Date(1, 1, 1, 0, 0, 0, 0, time.UTC).UnixMicro()
	maxCursorAt = time.Date(9999, 12, 31, 23, 59, 59, 999999000, time.UTC).UnixMicro()
)

// Cursor kinds, so an orders cursor can't be used on the tickets list.
const (
	kindOrders  = "o"
	kindTickets = "t"
)

// cursor is where a page starts: the sort keys of the last row of the
// previous page (keyset paging). To clients it is opaque: JSON, then
// base64 (URL-safe, no padding). It isn't signed: the queries filter by
// the fan, so an edited cursor can only move within the fan's own list.
//
// Orders: At = created_at, ID = order_id. Tickets: Past = the ticket's
// group (decision 3), At = the event's starts_at, ID = ticket_id.
type cursor struct {
	Kind string `json:"k"`
	Past bool   `json:"p,omitempty"`
	At   int64  `json:"a"` // Unix microseconds (Postgres's precision)
	ID   int64  `json:"i"`
}

// encode returns the cursor as the opaque string sent to clients.
func (c cursor) encode() string {
	b, _ := json.Marshal(c) // can't fail: a string, a bool and numbers
	return base64.RawURLEncoding.EncodeToString(b)
}

// at returns the cursor's time.
func (c cursor) at() time.Time { return time.UnixMicro(c.At) }

// decodeCursor reads a cursor of the given kind sent back by a client.
func decodeCursor(s, kind string) (cursor, error) {
	if len(s) > maxCursorLength {
		return cursor{}, errors.New("cursor too long")
	}
	b, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		return cursor{}, err
	}
	var c cursor
	if err := json.Unmarshal(b, &c); err != nil {
		return cursor{}, err
	}
	if c.Kind != kind || c.ID <= 0 {
		return cursor{}, errors.New("cursor of another list, or without its ID")
	}
	if kind == kindOrders && c.Past {
		return cursor{}, errors.New("orders cursor with a group")
	}
	// A time Postgres can't take (or that wraps a timestamptz) is no
	// cursor of ours (build step 6 fixes, item 1): years 1 to 9999.
	if c.At < minCursorAt || c.At > maxCursorAt {
		return cursor{}, errors.New("cursor time out of range")
	}
	return c, nil
}
