package catalog

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"math"

	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/apperr"
)

// errInvalidCursor is returned for a cursor that is malformed, or was made
// for another event or another sort. The fix is always the same: start
// again from the first page.
var errInvalidCursor = func() error {
	e := apperr.Invalid("invalid_cursor", "This cursor is not valid for this request. Start again from the first page.")
	e.Fields = map[string]string{"cursor": "is not a cursor from this list"}
	return e
}()

// ticketCursor is where a page of the ticket list starts: the sort keys of
// the last ticket of the previous page (keyset paging). It also records the
// event and the sort it was made for, so it can't be reused with another.
//
// To clients it is opaque: JSON, then base64 (URL-safe, no padding), e.g.
// "eyJlIjoxLCJzIjoicHJpY2UiLCJwIjoxOTkwMCwiciI6NCwidCI6MjV9". Clients must
// not build or change cursors; the format may change at any time.
//
// It isn't signed: a client that edits one can only jump to another place
// in a list that is public anyway.
type ticketCursor struct {
	EventID    int64      `json:"e"`
	Sort       TicketSort `json:"s"`
	PriceCents int64      `json:"p"`
	RatingKey  int        `json:"r"` // the seat rating, 0 when it has none (used by sort=best)
	TicketID   int64      `json:"t"`
}

// maxCursorLength bounds the cursor a client may send. Real ones are about
// 60 characters; anything much longer is not one of ours.
const maxCursorLength = 200

// encode returns the cursor as the opaque string sent to clients.
func (c ticketCursor) encode() string {
	b, _ := json.Marshal(c) // can't fail: only numbers and a string
	return base64.RawURLEncoding.EncodeToString(b)
}

// decodeCursor reads a cursor sent back by a client.
func decodeCursor(s string) (ticketCursor, error) {
	if len(s) > maxCursorLength {
		return ticketCursor{}, errors.New("cursor too long")
	}
	b, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		return ticketCursor{}, err
	}
	var c ticketCursor
	if err := json.Unmarshal(b, &c); err != nil {
		return ticketCursor{}, err
	}
	if c.EventID <= 0 || c.TicketID <= 0 {
		return ticketCursor{}, errors.New("cursor is missing its IDs")
	}
	// The query takes the rating key as an int32: a hand-edited cursor
	// outside that range would wrap around instead of failing (found in
	// review, 2026-11-26). Real keys are 0 to 5.
	if c.RatingKey < 0 || c.RatingKey > math.MaxInt32 {
		return ticketCursor{}, errors.New("cursor rating out of range")
	}
	return c, nil
}

// ratingKey is how sort=best ranks a seat: its rating, or 0 (last) when it
// has none. It matches rating_key in the ListBuyableTickets query.
func ratingKey(rating *int) int {
	if rating == nil {
		return 0
	}
	return *rating
}
