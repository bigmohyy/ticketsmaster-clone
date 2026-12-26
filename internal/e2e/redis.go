package e2e

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/redisx"
)

// The Redis databases an environment may lease. Database 0 is the one
// development and the other packages' tests use; Redis has 16 by default.
const (
	firstRedisDB = 1
	lastRedisDB  = 15
	// redisLockBase + n is the advisory lock that leases database n.
	redisLockBase = 7_202_100
	// leaseWait bounds the wait for a free database.
	leaseWait = time.Minute
)

// redisLease is one Redis database number, held on both Redis servers (the
// cache's and the limits') for an environment's life. The lease is a
// session-level advisory lock on conn, so a crashed test process frees it.
type redisLease struct {
	db        int
	conn      *pgx.Conn
	cacheURL  string // "" when REDIS_URL is unset: the API runs without a cache
	limitsURL string // "" when RATE_LIMIT_REDIS_URL is unset: limits in memory
}

// leaseRedis takes the first free database number and empties it on both
// servers (an earlier run may have left keys).
func leaseRedis(ctx context.Context, adminURL, cacheBase, limitsBase string) (*redisLease, error) {
	l := &redisLease{}
	if cacheBase == "" && limitsBase == "" {
		return l, nil
	}
	conn, err := pgx.Connect(ctx, adminURL)
	if err != nil {
		return nil, fmt.Errorf("connect to DATABASE_URL: %w", err)
	}
	deadline := time.Now().Add(leaseWait)
	for l.db == 0 {
		for n := firstRedisDB; n <= lastRedisDB; n++ {
			var got bool
			if err := conn.QueryRow(ctx, "SELECT pg_try_advisory_lock($1)", redisLockBase+n).Scan(&got); err != nil {
				_ = conn.Close(context.Background())
				return nil, fmt.Errorf("lease a Redis database: %w", err)
			}
			if got {
				l.db = n
				break
			}
		}
		if l.db == 0 {
			if time.Now().After(deadline) {
				_ = conn.Close(context.Background())
				return nil, errors.New("no free Redis database (1-15) for a minute: too many e2e test processes at once")
			}
			time.Sleep(100 * time.Millisecond)
		}
	}
	l.conn = conn
	if l.cacheURL, err = redisDBURL(cacheBase, l.db); err != nil {
		l.release()
		return nil, fmt.Errorf("REDIS_URL: %w", err)
	}
	if l.limitsURL, err = redisDBURL(limitsBase, l.db); err != nil {
		l.release()
		return nil, fmt.Errorf("RATE_LIMIT_REDIS_URL: %w", err)
	}
	if err := l.flush(ctx); err != nil {
		l.release()
		return nil, err
	}
	return l, nil
}

// flush empties the leased database on both servers.
func (l *redisLease) flush(ctx context.Context) error {
	for _, u := range []string{l.cacheURL, l.limitsURL} {
		if u == "" {
			continue
		}
		c, err := redisx.NewClient(u, 0)
		if err != nil {
			return fmt.Errorf("connect to Redis: %w", err)
		}
		err = c.FlushDB(ctx).Err()
		_ = c.Close()
		if err != nil {
			return fmt.Errorf("empty Redis database %d: %w", l.db, err)
		}
	}
	return nil
}

// release empties the database and gives the number back.
func (l *redisLease) release() {
	if l.conn == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = l.flush(ctx)                       // best effort: the next lease empties it anyway
	_ = l.conn.Close(context.Background()) // ends the session, so the lock goes
	l.conn = nil
}

// redisDBURL returns base (a redis:// URL) pointing at database n, or ""
// when base is "".
func redisDBURL(base string, n int) (string, error) {
	if base == "" {
		return "", nil
	}
	u, err := url.Parse(base)
	if err != nil {
		return "", errors.New("not a redis:// URL") // not echoed: it may hold a password
	}
	u.Path = "/" + strconv.Itoa(n)
	return u.String(), nil
}
