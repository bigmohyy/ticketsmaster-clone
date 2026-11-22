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

// bulkTimeout bounds SetMany, which only the worker calls (cache warming):
// it writes a whole layout and all its sections, megabytes for a stadium,
// and no fan is waiting on it. Fan-facing reads of large values keep
// opTimeout; whether that is enough is measured with k6 in Phase 2.
const bulkTimeout = 2 * time.Second

// Redis is a cache backed by a Redis server. It is safe for concurrent use.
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
		return nil, false, fmt.Errorf("redis get %s: %w", key, err)
	}
	return value, true, nil
}

// Set stores value at key. Redis deletes it by itself after ttl.
func (r *Redis) Set(ctx context.Context, key string, value []byte, ttl time.Duration) error {
	ctx, cancel := withTimeout(ctx, opTimeout)
	defer cancel()

	if err := r.client.Set(ctx, key, value, ttl).Err(); err != nil {
		return fmt.Errorf("redis set %s: %w", key, err)
	}
	return nil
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

// TTL returns how long key has left before Redis deletes it. found is
// false when there is no such key. A key with no expiry (we never write
// one) counts as found, with the longest possible time left.
func (r *Redis) TTL(ctx context.Context, key string) (left time.Duration, found bool, err error) {
	ctx, cancel := withTimeout(ctx, opTimeout)
	defer cancel()

	d, err := r.client.TTL(ctx, key).Result()
	if err != nil {
		return 0, false, fmt.Errorf("redis ttl %s: %w", key, err)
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

// Close closes the connections to Redis.
func (r *Redis) Close() error {
	return r.client.Close()
}
