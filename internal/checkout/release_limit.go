package checkout

import (
	"context"
	"fmt"
	"slices"

	"github.com/bigmohyy/ticketsmaster-clone/internal/db"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/apperr"
)

// errReleaseLimitReached is a request that would take a fan past a
// release's own per-fan limit (6.2). Sent with details.releases (6.8 L3).
var errReleaseLimitReached = apperr.Conflict("release_limit_reached",
	"That is more tickets of a release than it allows per fan.")

// releaseLimitCount is one limited release's limit and what the fan
// already has in it (held in their active hold, or owned).
type releaseLimitCount struct {
	releaseID   int64
	perFanLimit int
	counted     int
}

// releaseLimitCounts reads the limit and the fan's count of those of
// releaseIDs (the event's) that have a per_fan_limit, by release ID.
func (r *Repository) releaseLimitCounts(ctx context.Context, userID, eventID int64, releaseIDs []int64) ([]releaseLimitCount, error) {
	rows, err := r.q.ReleaseLimitCounts(ctx, db.ReleaseLimitCountsParams{UserID: userID, EventID: eventID, ReleaseIds: releaseIDs})
	if err != nil {
		return nil, fmt.Errorf("count tickets toward release limits: %w", err)
	}
	out := make([]releaseLimitCount, len(rows))
	for i, row := range rows {
		out[i] = releaseLimitCount{releaseID: row.ReleaseID, perFanLimit: int(row.PerFanLimit), counted: int(row.Counted)}
	}
	return out, nil
}

// releaseGrowth is how many tickets a request adds to each release, less
// those it removes from it (6.8 L1).
func releaseGrowth(added, removed []requestedTicket) map[int64]int {
	growth := map[int64]int{}
	for _, t := range added {
		growth[t.ReleaseID]++
	}
	for _, t := range removed {
		growth[t.ReleaseID]--
	}
	return growth
}

// checkReleaseLimits refuses a request that would take the fan past the
// per_fan_limit of any release whose count it grows (6.2, 6.8 L1): what
// they already hold and own in it plus its growth. Releases that only
// shrink or stay are never checked, so a hold over a lowered limit can
// still give tickets back. Every release over is listed, by ID (L3); a
// client's room left in a release is per_fan_limit − counted, against the
// request's net change to it. Run right after the ticket_limit check (F3):
// POST checks before the lock (a cheap refusal) and again in the claim
// transaction, under the new hold; PATCH checks only under the hold's
// lock, as it does ticket_limit.
func checkReleaseLimits(ctx context.Context, repo *Repository, userID, eventID int64, growth map[int64]int) error {
	var grown []int64
	for id, n := range growth {
		if n > 0 {
			grown = append(grown, id)
		}
	}
	if len(grown) == 0 {
		return nil
	}
	slices.Sort(grown)
	counts, err := repo.releaseLimitCounts(ctx, userID, eventID, grown)
	if err != nil {
		return err
	}
	var over []map[string]any
	for _, c := range counts {
		if c.counted+growth[c.releaseID] > c.perFanLimit {
			over = append(over, map[string]any{"release_id": c.releaseID, "per_fan_limit": c.perFanLimit, "counted": c.counted})
		}
	}
	if len(over) > 0 {
		return errReleaseLimitReached.WithDetails(map[string]any{"releases": over})
	}
	return nil
}
