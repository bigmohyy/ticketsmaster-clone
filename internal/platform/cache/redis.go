// Package cache stores values in Redis for a limited time.
//
// The cache is a speed-up, never a source of truth: every value in it can be
// rebuilt from Postgres. Callers treat any error as a miss and carry on, so
// the API keeps working (only slower) when Redis is down.
package cache

import (
	"context"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/redisx"
)

// opTimeout bounds each Redis call a request waits for. Redis normally
// answers in well under a millisecond, so a slow answer means it is down or
// overloaded. Failing fast matters more than waiting: a miss only costs a
// database query, but a slow cache would slow down every request using it.
const opTimeout = 200 * time.Millisecond

// bulkTimeout bounds SetMany. It is sized for the worker's cache warming,
// which writes a whole layout and all its sections, megabytes for a
// stadium, with no fan waiting. A caller on a fan's request (log out
// everywhere marks several sessions deleted) gives its context a shorter
// deadline, which wins. Fan-facing reads of large values keep opTimeout;
// whether that is enough is measured with k6 in Phase 2.
const bulkTimeout = 2 * time.Second

// Redis is a cache backed by a Redis server. It is safe for concurrent use.
//
// Its errors never contain a key: a key can hold an identifier, like a
// session's token hash, that has no business in the logs, and callers log
// these errors. A caller that wants the key in its log line adds it itself,
// as its own field, when the key is harmless (the catalog's are).
type Redis struct {
	client *redis.Client
}

// NewRedis returns a cache for the server at url, e.g.
// "redis://localhost:6379/0". It doesn't connect yet (no idle connections
// are kept): connections are opened on first use, so a Redis outage at
// startup doesn't stop the API. The client settings (fail fast, no
// retries, logs through slog) come from redisx.
func NewRedis(url string) (*Redis, error) {
	client, err := redisx.NewClient(url, 0)
	if err != nil {
		return nil, err
	}
	return &Redis{client: client}, nil
}

// withTimeout gives one call at most d in total: dial, write and read
// together, whatever go-redis does inside it.
func withTimeout(ctx context.Context, d time.Duration) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, d)
}

// Get returns the value stored at key. found is false when there is none (or
// it has expired); that is a normal miss, not an error.
func (r *Redis) Get(ctx context.Context, key string) (value []byte, found bool, err error) {
	ctx, cancel := withTimeout(ctx, opTimeout)
	defer cancel()

	value, err = r.client.Get(ctx, key).Bytes()
	if errors.Is(err, redis.Nil) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("redis get: %w", err)
	}
	return value, true, nil
}

// Set stores value at key. Redis deletes it by itself after ttl.
func (r *Redis) Set(ctx context.Context, key string, value []byte, ttl time.Duration) error {
	ctx, cancel := withTimeout(ctx, opTimeout)
	defer cancel()

	if err := r.client.Set(ctx, key, value, ttl).Err(); err != nil {
		return fmt.Errorf("redis set: %w", err)
	}
	return nil
}

// SetNX stores value at key only if key doesn't exist yet (Redis SET NX),
// in one atomic command, and reports whether it did. Redis deletes it by
// itself after ttl. stored is false when the key was already there: that
// is a normal outcome, not an error.
func (r *Redis) SetNX(ctx context.Context, key string, value []byte, ttl time.Duration) (stored bool, err error) {
	ctx, cancel := withTimeout(ctx, opTimeout)
	defer cancel()

	stored, err = r.client.SetNX(ctx, key, value, ttl).Result()
	if err != nil {
		return false, fmt.Errorf("redis set if absent: %w", err)
	}
	return stored, nil
}

// SetMany stores every key in values, each with the same ttl, in one round
// trip (a pipeline: all the commands are sent together, then all the
// answers read). Writing a layout's 150 sections one Set at a time would
// cost 150 round trips.
//
// It is not atomic: if it fails, some keys may be stored and others not.
// That is fine for a cache, where a missing key is only a miss.
func (r *Redis) SetMany(ctx context.Context, values map[string][]byte, ttl time.Duration) error {
	if len(values) == 0 {
		return nil
	}
	ctx, cancel := withTimeout(ctx, bulkTimeout)
	defer cancel()

	_, err := r.client.Pipelined(ctx, func(p redis.Pipeliner) error {
		for key, value := range values {
			p.Set(ctx, key, value, ttl)
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("redis set %d keys: %w", len(values), err)
	}
	return nil
}

// CountDistinct adds member to the HyperLogLog at key and returns how
// many distinct members it holds (PFCOUNT: an estimate within about 1%),
// and how long flagKey has left before it expires (found false when there
// is no such key; a key with no expiry counts as found, with the longest
// possible time left), in one round trip. A key that didn't exist expires
// after ttl (EXPIRE NX: later adds never push its expiry back, so it
// covers a fixed window). The add and the expiry run in one MULTI/EXEC, so
// a key is never left without its expiry.
func (r *Redis) CountDistinct(ctx context.Context, key, member string, ttl time.Duration, flagKey string) (count int64, flagLeft time.Duration, flagFound bool, err error) {
	ctx, cancel := withTimeout(ctx, opTimeout)
	defer cancel()

	var total *redis.IntCmd
	var left *redis.DurationCmd
	_, err = r.client.TxPipelined(ctx, func(p redis.Pipeliner) error {
		p.PFAdd(ctx, key, member)
		p.ExpireNX(ctx, key, ttl)
		total = p.PFCount(ctx, key)
		left = p.PTTL(ctx, flagKey)
		return nil
	})
	if err != nil {
		return 0, 0, false, fmt.Errorf("redis count distinct: %w", err)
	}
	switch d := left.Val(); d {
	case -2: // no such key (go-redis returns Redis's -2 as is)
		return total.Val(), 0, false, nil
	case -1: // no expiry
		return total.Val(), time.Duration(math.MaxInt64), true, nil
	default:
		return total.Val(), d, true, nil
	}
}

// Delete removes keys, in one command (one round trip however many keys).
// Keys that don't exist are fine: deleting is "make sure it is gone". The
// error names how many keys, not which: a key can contain an identifier,
// like a session's token hash, that has no business in the logs.
func (r *Redis) Delete(ctx context.Context, keys ...string) error {
	if len(keys) == 0 {
		return nil
	}
	ctx, cancel := withTimeout(ctx, opTimeout)
	defer cancel()

	if err := r.client.Del(ctx, keys...).Err(); err != nil {
		return fmt.Errorf("redis delete %d keys: %w", len(keys), err)
	}
	return nil
}

// TTL returns how long key has left before Redis deletes it. found is
// false when there is no such key. A key with no expiry (we never write
// one) counts as found, with the longest possible time left.
func (r *Redis) TTL(ctx context.Context, key string) (left time.Duration, found bool, err error) {
	ctx, cancel := withTimeout(ctx, opTimeout)
	defer cancel()

	d, err := r.client.TTL(ctx, key).Result()
	if err != nil {
		return 0, false, fmt.Errorf("redis ttl: %w", err)
	}
	switch d {
	case -2: // no such key (go-redis returns Redis's -2 as is)
		return 0, false, nil
	case -1: // no expiry
		return time.Duration(math.MaxInt64), true, nil
	}
	return d, true, nil
}

// Ping checks that Redis answers. It is used by /readyz.
func (r *Redis) Ping(ctx context.Context) error {
	ctx, cancel := withTimeout(ctx, opTimeout)
	defer cancel()

	return r.client.Ping(ctx).Err()
}

// RunID returns the run_id of this cache's Redis server (see
// redisx.RunID), within opTimeout.
func (r *Redis) RunID(ctx context.Context) (string, error) {
	ctx, cancel := withTimeout(ctx, opTimeout)
	defer cancel()

	return redisx.RunID(ctx, r.client)
}

// Close closes the connections to Redis.
func (r *Redis) Close() error {
	return r.client.Close()
}
