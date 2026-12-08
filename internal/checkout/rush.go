package checkout

import (
	"context"
	"strconv"
	"time"
)

// Rush (Step 4 design 4.2): while an event is in high demand, new holds
// for it are shorter (HoldPolicy.RushDuration), so seats come back to the
// sale sooner. An event is in rush when either:
//
//   - the flag rushFlagKey is in the cache Redis. Demand sets it: after a
//     POST /holds commits, the fan is added to the event's distinct fans
//     of the minute the hold was created in (a HyperLogLog, so a fan
//     retrying counts once, and a POST that failed never counts; decided
//     2026-12-06), and while they are at least RushRate the flag is
//     written for rushFlagTTL by any hold that finds it missing, with
//     less than rushFlagRewriteBelow left (decided 2026-12-08), or with
//     more than rushFlagTTL left (a flag without an expiry, healed): a
//     failed write is retried by the next hold, and a busy event keeps its
//     flag without flipping back and forth, rewritten about once a minute; or
//   - the time rule holds: a sale window of the event (any, public or
//     presale) opened less than RushPeriod ago, by Postgres's clock
//     (EventInRushPeriod). An evicted flag, or no Redis at all, never costs
//     a sale's first hour.
//
// The same rule decides a new hold's length and what the event page says
// (decided 2026-12-05: the event's windows for both, not only the held
// tickets'). A hold's length is fixed when it is created (holds.rush says
// which it got); switching modes never touches an existing hold. The hold
// that brings the count to RushRate was decided before it counted, so it is
// the last normal one; the next is the first rush hold.
//
// Redis is never required: when it fails, the time rule alone decides and
// the failure is logged at most once per 10 s for each kind (the flag's
// read, the count, the flag's write; decided 2026-12-05 and 2026-12-08).
// A failed flag read isn't logged when the request itself has ended (its
// read failed because of that); the count and the flag's write run apart
// from the request, so their failures are always logged. The rush state is kept only in
// the cache Redis, accepted (decided 2026-12-08, 4.2): losing it, to an
// eviction or an outage, costs only fairness, and the time rule is the
// floor.

const (
	// rushFlagTTL is how long the flag stays once written.
	rushFlagTTL = 30 * time.Minute
	// rushFlagRewriteBelow: a flag with less than this left is written
	// again by the next hold that finds the fans at RushRate, so a busy
	// event's flag is rewritten about once a minute, not on every hold.
	rushFlagRewriteBelow = 29 * time.Minute
	// holdRateTTL keeps a minute's fans a little past their minute.
	holdRateTTL = 2 * time.Minute
	// rushCountTimeout bounds counting a committed hold (the count and the
	// flag's write, each with the cache's own 200ms limit, so about 400ms
	// at most), which runs apart from the request's cancellation.
	rushCountTimeout = time.Second
)

// RushCache is what rush needs of the cache Redis (*cache.Redis): the
// distinct fans of a minute with the flag's time left in one round trip,
// and the flag alone.
type RushCache interface {
	CountDistinct(ctx context.Context, key, member string, ttl time.Duration, flagKey string) (count int64, flagLeft time.Duration, flagFound bool, err error)
	Get(ctx context.Context, key string) (value []byte, found bool, err error)
	Set(ctx context.Context, key string, value []byte, ttl time.Duration) error
}

// rushFlagKey is the event's rush flag: checkout:rush:v1:<event>.
func rushFlagKey(eventID int64) string {
	return "checkout:rush:v1:" + strconv.FormatInt(eventID, 10)
}

// holdRateKey holds the distinct fans who created a hold for the event in
// one minute (Unix minutes of the holds' created_at, Postgres's clock like
// every hold time; decided 2026-12-08): checkout:holdrate:v1:<event>-<minute>,
// four segments like every cache key.
func holdRateKey(eventID int64, minute int64) string {
	return "checkout:holdrate:v1:" + strconv.FormatInt(eventID, 10) + "-" + strconv.FormatInt(minute, 10)
}

// HoldTerms says how a hold created now for the event would be: whether it
// would be a rush hold, and how long it would last. The event page shows it
// (catalog, wired in main), computed in its one-second micro-cache's load.
// Only a Postgres error is returned.
func (s *Service) HoldTerms(ctx context.Context, eventID int64) (rush bool, length time.Duration, err error) {
	rush, err = s.inRush(ctx, eventID)
	if err != nil {
		return false, 0, err
	}
	return rush, s.holdLength(rush), nil
}

// inRush says whether the event is in rush now: its flag, else the time
// rule. POST /holds asks before its claim transaction; the event page too.
func (s *Service) inRush(ctx context.Context, eventID int64) (bool, error) {
	if s.cache != nil {
		_, found, err := s.cache.Get(ctx, rushFlagKey(eventID))
		if err != nil && ctx.Err() == nil { // not when the request itself ended
			s.rushReadFailures.Warn(ctx, "rush flag read failed; using the time rule alone", "event_id", eventID, "error", err)
		}
		if found {
			return true, nil
		}
	}
	return s.repo.eventInRushPeriod(ctx, eventID, s.policy.RushPeriod)
}

// countForRush adds the fan to the event's distinct fans of the minute
// their hold was created in (createdAt, Postgres's clock), once the hold
// has committed, and writes the flag when they are at least RushRate and
// it is missing, has less than rushFlagRewriteBelow left, or more than
// rushFlagTTL (no expiry). It runs apart from the request's cancellation
// (the hold is made; a fan who has gone still counts), within
// rushCountTimeout. Failures are only logged, always (throttled): the
// request ending doesn't cause them.
//
// It runs synchronously, before POST /holds answers (decided 2026-12-08,
// 4.2): a committed hold's reply waits for it, at most about 400ms (two
// Redis calls of up to 200ms each) and only while the cache Redis is slow;
// in exchange, fans are still counted during a slowdown, and nothing runs
// after the handler has returned.
func (s *Service) countForRush(ctx context.Context, eventID, userID int64, createdAt time.Time) {
	if s.cache == nil {
		return
	}
	countCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), rushCountTimeout)
	defer cancel()
	minute := createdAt.Unix() / 60
	count, left, found, err := s.cache.CountDistinct(countCtx, holdRateKey(eventID, minute), strconv.FormatInt(userID, 10), holdRateTTL, rushFlagKey(eventID))
	if err != nil {
		s.rushCountFailures.Warn(ctx, "rush count failed; the flag isn't updated", "event_id", eventID, "error", err)
		return
	}
	if count >= int64(s.policy.RushRate) && (!found || left < rushFlagRewriteBelow || left > rushFlagTTL) {
		if err := s.cache.Set(countCtx, rushFlagKey(eventID), []byte("1"), rushFlagTTL); err != nil {
			s.rushWriteFailures.Warn(ctx, "rush flag write failed; the next hold retries", "event_id", eventID, "error", err)
		}
	}
}

// holdLength is a new hold's length, rush or not.
func (s *Service) holdLength(rush bool) time.Duration {
	if rush {
		return s.policy.RushDuration
	}
	return s.policy.Duration
}
