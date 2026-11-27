# Open items

One running list of everything still open: review findings not fixed yet, deferred work, and open design decisions. Updated every review round, so nothing gets dropped. Design questions themselves are argued in `docs/api-design.md` ("Open decisions"); this list only tracks them.

Last updated: 2026-11-27 (step 3, build step 6, final cleanup round).

## Review findings, not fixed yet

| Item | Where | Notes |
|---|---|---|
| Dates: "decided 2026-11-26" where the doc says 2026-11-27 | `internal/catalog/microcache.go`, `cmd/api/main.go` | Align with the doc. |
| The timeout's comment says it "frees its database connection", not true for the event page's detached load | `internal/platform/httpx/timeout.go:16` | Reword. |
| `WithSnapshot`'s comment says writes are refused, but given a test's transaction it is neither read-only nor REPEATABLE READ | `internal/platform/database/postgres.go` (`WithSnapshot`) | Say so in the comment. |
| Expired micro-cache entries are only removed once there are 10,000 of them | `internal/catalog/microcache.go` | **Needs a choice:** document as is, or add a periodic sweep. |
| D1 and D14 still reason with "only the global limit caps a replayed token" | `docs/api-design.md` 3.4 | Out of date since the global rate moved after `ClientLimit`. |
| Flaky `TestRedisRefillsOverTime` | `internal/platform/ratelimit/redis_test.go` | Widen its period. |
| The missing refund tests | `internal/platform/ratelimit`, `internal/auth` | From an earlier auth review. |
| Stale comments | `internal/auth/session_reads.go` | From an earlier auth review. |

## Deferred work

| Item | When | Notes |
|---|---|---|
| Build the Cloudflare Turnstile verifier | Before the first deploy | Production refuses to start without it (`loginChallenges` in `cmd/api`). |
| A per-IP limit in memory in front of `ClientLimit`; revisit the accepted cost of the global-limit order | Phase 2, with k6 | `docs/api-design.md` "Rate limits". |
| Alert when `redis-limits` nears its `maxmemory` | Phase 2 | Sized at 512mb (decision 8). The running dev container keeps 256mb until `docker compose up -d` recreates it. |
| End-to-end test: `run()` refactor and a real-server test | Phase 2 | The owner writes the cases. |
| Build step 7: `GET /me`, `PATCH /me` | Next build step | Step 3. |
| Narrow cache warming to high-demand events | Phase 3 | It warms every event opening soon until then. |
| Postman: about 7 signups per run against `RATE_LIMIT_SIGNUP` 10/1h per IP | Accepted for now | A second full run within the hour gets 429. Run the API with a higher limit for that process, or wait. |

## Open design decisions (argued in `docs/api-design.md`)

- Ticket list speed for large events (measure in Phase 2).
- Held tickets look sold out (decide in step 4, holds).
- Artists and teams: created by organizers or a platform admin.
- `/me` for orders and tickets, or `/me/orders` and `/me/tickets`.
- Password reset.
- Insurance and delivery method.

## Closed in the last round (2026-11-27)

- Email + IP lockout keys of unknown emails: peek before the lookup, count only real accounts.
- Ceiling eviction: ended windows go first; only live windows at the ceiling are kept.
- Double Redis timeout during an outage: accepted, documented.
- The global limit order's cost: stated in "Rate limits".
- `snapshotBeginner.Begin` doc comment.
- `challenge_token` limit stated in bytes.
- "Look the same until the limit is reached" (3.5 "Login order").
- `NewService` checks both login rules as the stores do (sub-second windows refused at startup).
- The challenge check has its own 3 s deadline.
- The "3.6" pointers in `httpx/ratelimit.go` and `server/health.go`.
- `.env.example`: changing `RATE_LIMIT_KEY_SECRET` resets both login counters.
- Login-activity oracle: option (a), accepted and documented in 3.5.
- The event page's slow-database answer (503 `timeout`) and the ceiling's own memory store: done in round 6.
