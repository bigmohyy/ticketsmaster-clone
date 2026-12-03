# Ticketsmaster API Design

**Phase** column: **1** = core loop (build first), **3** = discovery, **4** = extras.

## Conventions

- **Base path:** `/api/v1`
- **Paths:** collections are plural. IDs in paths are written `{name_id}`. Items are created under their parent and then acted on by their own ID (`POST /organizer/events/{event_id}/releases`, then `PATCH /organizer/releases/{release_id}`).
- **Query parameters:** `snake_case`. Parameters that take an ID end in `_id`. Free-text search is `q`.
- **Pagination:** lists that can grow take `limit` (default 20, max 100) and `cursor`; responses include `next_cursor`. Small fixed lists are not paginated.
- **Sorting:** `sort=field` ascending, `sort=-field` descending, commas for multiple fields. Only allowlisted values.
- **Dates:** ISO 8601, always in UTC (`2027-01-30T00:30:00Z`).
- **Money:** integers in the currency's smallest unit (cents), with a separate `currency` field: `"min_price": 12950, "currency": "USD"` is $129.50. Never floats. The platform is single-currency (USD) for now.
- **Identity:** the signed-in user or organizer always comes from the token, never from the URL.
- **Request IDs:** every response has an `X-Request-ID` header. A valid incoming `X-Request-ID` (1–64 letters, digits, `-`, `_`, `.`) is kept; otherwise a UUID v7 is generated. The same ID is in every log line for that request. A publicly cacheable response (the layout) keeps the ID of the request that produced it: a shared cache such as a CDN would hand it to later clients too, so their ID would point to another request's logs. Accepted (2026-11-20): there is no CDN, and CDNs add their own request ID.
- **Error body:** `{"error":{"code":"...","message":"...","fields":{...},"details":{...},"request_id":"..."}}`. `code` is stable and part of the contract; `fields` only appears for validation errors; `details` only on errors carrying facts the client acts on (added in step 4: `hold_id` on `hold_exists`, `unavailable_ticket_ids` on `tickets_unavailable`, `invalid_ticket_ids` on `tickets_not_in_event`); `request_id` matches the `X-Request-ID` header.
- **Errors:**
  - Invalid or conflicting parameters → `400`
  - Not signed in → `401`
  - Someone else's resource, or a parent that doesn't exist → `404`
  - Wrong state for the action (e.g. accepting a cancelled transfer) → `409`
  - Expired hold → `410`
  - Rate limit or lockout → `429` with `Retry-After`
  - Request took longer than `REQUEST_TIMEOUT` (default 10s) → `503`, code `timeout`; safe to retry
- **Health checks** (outside `/api/v1`): `/healthz` is liveness and checks nothing. `/readyz` returns `{"status":"ok","checks":{"database":"ok","redis":"ok","redis_limits":"ok"}}`; each check is `ok`, `down` or `disabled` (not configured). Only the database decides the status code (`503` when it is down): the cache Redis and the rate limit Redis both have a fallback, so an outage of either shows `"down"` with `200`. **`/readyz` reuses its result for 1 second** (decided 2026-11-26, after review): health checks skip every limit, and each check takes one of the pool's 10 connections and pings both Redis servers, so a flood of `/readyz` could use up the pool. Now the dependencies are checked at most once a second per server, however many calls arrive; callers arriving while a check runs wait for that same check, and a caller that leaves first can't spoil the result for the others. A status up to a second old is harmless to a load balancer; the second counts from when the check started, so a slow check doesn't make it older (found in review, 2026-11-27). **The best fix is to serve the health checks on an internal port** the public can't reach at all; it needs the probes configured on that port, so it waits for the deployment (then the 1-second reuse can stay as a second line).

## Rate limits

Token bucket per key: a bucket holds `LIMIT` tokens and refills `LIMIT` every `PERIOD`; each counted request takes one. The **global** limit (tier 1) is **per server**, in memory (decided 2026-11-22): it protects each server's own capacity, like the in-progress cap, so adding servers adds capacity. **Order (decided 2026-11-26, after review):** the in-progress cap runs first, then `LoadSession`, then the per-client limit, and **the global rate last**, so a request a client's own limit refuses never takes a global token: one laptop sending 1000 requests a second is refused by its own limit and no longer empties the global bucket for every other fan. The global limit now counts admitted work only. The price, accepted: session lookups run before the global rate, so they are bounded by the in-progress cap, the per-user read cap (D14) and the pool, no longer by `RATE_LIMIT_GLOBAL`; and a flood from many IPs, each under its own limit, still drains the global budget. That is a real DDoS, and only edge protection (a CDN or WAF) stops it. **Also accepted, for now (2026-11-27, after review):** a flood from one IP used to be refused by the global limit in memory for free; now each of its requests costs the per-client check, a Redis call, before its own limit refuses it. Bounding that needs a per-IP limit in memory in front of `ClientLimit`, and its number can only come from real load tests: set too low, it refuses a venue's NAT full of fans. Decided in Phase 2, with k6 (open decisions). **In short, the accepted cost of the order:** the work of a flood that its own limit refuses moves from the global limit's free in-memory check to `redis-limits` (the per-client check) and, for requests carrying a session cookie, to Postgres (the session lookup, bounded per user by D14); decided, and revisited in Phase 2 with k6. **Per-client** buckets live in **`redis-limits`** (built 2026-11-22), shared by every API instance and kept across restarts; each check is one atomic Lua script using the Redis server's clock. If that Redis fails, `ratelimit.Fallback` answers from the in-memory limiter for a 5-second cool-down, then tries Redis again, so limits stay on and the API stays up. Keys are `rule:parts`; emails are hashed. IPv6 clients are keyed by their `/64`. **Accepted degraded-mode risk (decided 2026-11-27, after review):** while the limits Redis is down, limits are in memory, capped at `RATE_LIMIT_MAX_KEYS` (100k) buckets; an attacker with many IPv6 `/64` networks (cheap: a `/48` holds 65 536) can fill that table and evict other clients' buckets, which then start full again. Keying IPv6 by `/48` in memory mode would make that 65 536 times harder, but would make everyone in one `/48` (an ISP customer, a campus) share a bucket during the outage, and add a second keying scheme; accepted instead, since it only lasts as long as the outage. **The login challenge ceiling has a memory table of its own** (decided 2026-11-27, after review): a full table evicts the window that ends soonest, so in the lockouts' table the ceiling's 24-hour counts (one per account that failed a login; before option d, one per email tried) would push out the 15-minute email + IP lockouts, active ones too, and unlock guessers early. With its own table (also `RATE_LIMIT_MAX_KEYS`), the ceiling can never push out a lockout. **Every memory table, in full (2026-11-30):** each server keeps, each table holding at most `RATE_LIMIT_MAX_KEYS` keys: (1) the per-client limiter's buckets, shared by `ClientLimit`, the per-action rules (signup, login) and the per-user session read cap (evicts the least recently used of a few sampled); (2) the global limit's one bucket, in a table of its own; (3) the email + IP login lockouts (`NewMemoryLockout`: evicts the window that ends soonest); (4) the login challenge ceiling, (5) the password change attempts and (6) the current-password lockout (each a `NewMemoryCeiling`: evicts the fewest attempts, never a count at its limit). (3) to (6) are each the memory side of a `LockoutFallback` when `redis-limits` is configured. Only emails with an account are counted in it (2026-11-27, option d), so random emails never reach it; when full, it drops the count with the fewest failures, never one at the ceiling (3.5 "Login order"). Each server keeps its own ceiling counts while the outage lasts. **Accepted (2026-11-27, after review): a double Redis timeout when the limits Redis goes down.** The email + IP lockout and the ceiling each have their own `LockoutFallback` over the same Redis, so each has its own breaker: the first login after the outage starts can wait for both store timeouts (2 × 200 ms) before both answer from memory for their cool-down (5 s), and again at each probe that fails. One shared breaker would save 200 ms on a few logins per cool-down, at the cost of coupling two stores that are otherwise independent. The client IP comes from the connection, or from `X-Forwarded-For` read right to left only when the request comes from `TRUSTED_PROXIES`.

Limited responses: `429`, `Retry-After` in seconds, and error code `rate_limited` (per client or action) or `challenge_required` (whole server busy; the frontend will show a CAPTCHA, Phase 4). The login challenge ceiling has its own code, **`login_challenge_required`** (decided 2026-11-27, after review: "busy, retry" and "solve the challenge, then log in again" need different reactions from the frontend; 3.5 "Login order"). Per-client and per-action limits send `X-RateLimit-Limit`, `X-RateLimit-Remaining` and `X-RateLimit-Reset` (seconds until full) on every response; the global limit doesn't, so total capacity isn't advertised.

| Tier | Applies to | Key | Rule (env, default) | Status |
|---|---|---|---|---|
| 0 | `/healthz`, `/readyz`, payment webhook (signature-checked instead) | | exempt | ✓ health |
| 1 | Every request, all clients together | none | `RATE_LIMIT_GLOBAL_CONCURRENCY` 500 in progress (`httpx.ConcurrencyLimit`, first) and `RATE_LIMIT_GLOBAL` 1000/1s of admitted requests (`httpx.GlobalLimit`, after the per-client limit, since 2026-11-26) | ✓ |
| 2 | Every request, anonymous | IP (`/64`) | `RATE_LIMIT_ANONYMOUS` 600/1m | ✓ |
| 2 | Every request, logged in (instead of the IP's bucket) | user ID | `RATE_LIMIT_USER` 1200/1m | ✓ (`httpx.ClientLimit`, step 3 build step 6) |
| 2 | ~~Session cookies that lead to no session~~ | | ~~`RATE_LIMIT_SESSION_FAILURES`~~ | removed 2026-11-26: session tokens are signed, so made-up cookies are refused without a lookup (3.4 D1) |
| 2 | Postgres session reads (only reached while the cache Redis is missing, down, or failing its fills) | user ID from the signed token | `RATE_LIMIT_USER`'s value, rule `session_reads` | ✓ (`auth.SessionReadLimit`, 3.4 D14; per token at first, per user since the second review of 2026-11-26) |
| 3 | Specific actions (below) | per action | one env variable each | with each feature |

Tier 3 rules are added and reviewed with their feature. Failures-only rules use `Peek` before the action, `Allow` on failure, `Reset` on success; all others count every attempt.

| Endpoint | Counts | Key | Phase |
|---|---|---|---|
| `POST /auth/signup` | attempts | IP | 1 (step 3) |
| `POST /auth/login`, `POST /organizer/auth/login` | attempts by IP; attempts by email + IP with a timed lockout, **counted before the password check** (2026-11-24); attempts by email alone, a **challenge ceiling**: past 100 failures a day, a login needs a solved challenge (2026-11-27, see 3.5 "Login order") | IP; email + IP (decided 2026-11-22); email | 1 (step 3) |
| `PATCH /me` with `new_password` | change attempts that ran argon2, right or wrong (`RATE_LIMIT_PASSWORD_CHANGE`, 20/1h: each costs two argon2 hashes, three with the retry; a lockout count, refunded only when no argon2 ran, never reset); wrong current passwords, a lockout (`password_check`, 5 per 15 minutes). Each in a memory table of its own (decided 2026-11-30) | user | 1 (step 3, built 2026-11-28) |
| `POST /holds` | attempts; **wrong presale codes**; holds per event (seat spinning) | user; user + event | 1 (step 4) |
| `PATCH /holds/{hold_id}` | attempts | user | 1 (step 4) |
| `POST /payments` | attempts | user | 1 (step 5) |
| `GET /search` | attempts | client | 3 |
| `POST /events/{event_id}/reviews`, `POST /transfers`, `POST /listings` | attempts | user | 4 |

---

# Fan side

## Account

| Method | Path | Purpose | Phase |
|---|---|---|---|
| POST | `/api/v1/auth/signup` | Create a user. Returns `201`. | 1 |
| POST | `/api/v1/auth/login` | Starts a session (cookie) | 1 |
| POST | `/api/v1/auth/logout` | Ends this device's session | 1 |
| POST | `/api/v1/auth/logout-all` | Ends every session of the user | 1 |
| GET | `/api/v1/me` | My profile | 1 |
| PATCH | `/api/v1/me` | Edit my profile | 1 |

## Discovery

| Method | Path | Purpose | Phase |
|---|---|---|---|
| GET | `/api/v1/search?q=` | Top matching artists, venues and events, grouped by type. Not paginated. | 3 |
| GET | `/api/v1/events` | Events list with filters (below) | 3 |
| GET | `/api/v1/trending/events` | Top events right now. Cached, same for everyone. | 3 |
| GET | `/api/v1/trending/events?subcategory_id=` | Top events in a subcategory happening next week. Refreshed daily. | 3 |
| GET | `/api/v1/trending/artists` | Most-searched artists | 3 |
| GET | `/api/v1/categories` | Top-level categories | 3 |
| GET | `/api/v1/categories/{category_id}` | One category and its subcategories | 3 |
| GET | `/api/v1/subcategories/{subcategory_id}` | One subcategory and its parent | 3 |

**`GET /api/v1/events` parameters:** `q`, `category_id`, `subcategory_id`, `city_id`, `lat`, `lng`, `radius_km`, `start_date`, `end_date`, `limit`, `cursor`. Returns published, upcoming events, soonest first.

Rules, each violation returning `400`:
- `subcategory_id` must belong to `category_id` if both are sent
- `city_id` can't be combined with `lat`/`lng`
- `lat`, `lng` and `radius_km` go together
- `end_date` can't be before `start_date`

## Artists and venues

| Method | Path | Purpose | Phase |
|---|---|---|---|
| GET | `/api/v1/artists/{artist_id}` | Name, image, tags, bio, social links, FAQs | 3 |
| GET | `/api/v1/artists/{artist_id}/events` | Upcoming events. Same filters as `/events`. | 3 |
| GET | `/api/v1/artists/{artist_id}/gallery` | Image URLs, newest first | 4 |
| GET | `/api/v1/artists/{artist_id}/setlists` | Past concerts' song lists. `sort={start_time\|-start_time}` | 4 |
| GET | `/api/v1/artists/{artist_id}/reviews` | Reviews of past concerts. `sort={-created_at\|-rating,-created_at}` | 4 |
| GET | `/api/v1/venues/{venue_id}` | Name, address, city, details | 3 |
| GET | `/api/v1/venues/{venue_id}/events` | Upcoming events at the venue | 3 |

## Events and seat map

| Method | Path | Purpose | Phase |
|---|---|---|---|
| GET | `/api/v1/events/{event_id}` | Event page (fields below) | 1 |
| GET | `/api/v1/layouts/{layout_id}` | Seat map drawing: sections, rows, seats. Shared by every event using this layout, cached for a long time. (built ✓) | 1 |
| POST | `/api/v1/events/{event_id}/reviews` | Write a review: `rating`, `text`. Only ticket holders, after the event. Returns `201`. | 4 |

**Event page** (built ✓): `event_id`, `name`, `status`, `starts_at`, `ends_at`, `ticket_limit`, `layout_id`, `venue`, `category`, `subcategory`, `performers` (sorted by name; the schema has no headliner order), `matches` (both teams and times, for sports), `currency`, and calculated fields:
- `sale_status`, the first that applies: `cancelled`; `sold_out` (no ticket left in any release that has windows); `on_sale` (a public window is open, with tickets left); `presale` (only presale windows are open); `not_yet_on_sale` (a window opens later); `sales_ended` (tickets left, every window closed). Releases with no windows (held-back seats) never count.
- `on_sale_at`: the earliest **public** window start; `presale_at`: the earliest **presale** window start. Either is `null` if there is none.
- `min_price`, `max_price` (cents): over tickets still buyable, meaning available tickets in releases with a window open now or later. `null` if there are none.

Drafts return `404 event_not_found`, the same as a missing event. A non-positive or non-numeric ID returns `400 invalid_event_id`.

**Layout** (built ✓): `layout_id`, `name`, `venue_id`, `image_path`, and `sections[]` → `rows[]` → `seats[]`, in map order (sections by name; rows and seats in natural order, so "2" comes before "10"). A seat is `seat_id`, `number`, and `rating` (1–5 or `null`). No statuses or prices: those depend on the event (see Availability).
- **HTTP caching:** `Cache-Control: public, max-age=3600` and a strong `ETag` (a hash of the body). A request with a matching `If-None-Match` gets `304 Not Modified` with no body.
- **Redis:** the layout is cached under `catalog:layout:v1:{layout_id}` for 24 hours (cache-aside). Not-found is never cached. If Redis is down, the layout is read from Postgres and a warning is logged; the request never fails because of the cache.
- Errors: `400 invalid_layout_id`, `404 layout_not_found`.

## Availability

| Method | Path | Purpose | Phase |
|---|---|---|---|
| GET | `/api/v1/events/{event_id}/sections?min_price=&max_price=&quantity=&release_type=` | Each section's available ticket count and price range (built ✓) | 1 |
| GET | `/api/v1/events/{event_id}/sections/{section_id}` | Every seat in the section with its ticket's ID, status, release and price (built ✓) | 1 |
| GET | `/api/v1/events/{event_id}/tickets?min_price=&max_price=&quantity=&release_type=&sort={price\|-price\|best}&limit=&cursor=` | List view of available tickets (built ✓) | 1 |

"Available" means status `available` **and** the ticket's release has a window open now.

**Filters** (summary and list): `min_price`, `max_price` (cents, 0 or more, min ≤ max), `quantity` (1 to the event's own `ticket_limit`, with no fixed API-wide cap, decided 2026-11-20; keeps only sections with at least that many matching tickets, anywhere in the section), `release_type` (`standard` or `vip`). Strict: bad values and unknown parameters return `400 invalid_query` with `fields` (at most 10 unknown names are listed; the rest are counted under `query`); `quantity` above the limit returns `400 quantity_above_limit`.

**Sections summary** (built ✓): `event_id`, `currency`, and `sections[]`: every section of the event's layout (sorted by name, empty ones included) with `section_id`, `name`, `available_tickets` (buyable now, public + presale, matching the filters), `presale_tickets` (how many of those need a code), `min_price`, `max_price` (cents, `null` when there are none). Runs in SQL, not cached.

**Ticket list** (built ✓): `event_id`, `currency`, `tickets[]` and `next_cursor` (`null` on the last page). Each ticket: `ticket_id`, `section` (`section_id`, `name`), `row`, `number`, `rating`, `price`, `presale`, `release` (`release_id`, `name`, `type`). Only tickets buyable now. `sort`: `price` (default), `-price`, `best`; every sort ends with `ticket_id`, so the order is total. `limit` 1–100 (default 20). Keyset paging: `next_cursor` is an opaque token holding the last ticket's sort keys plus the event and sort it was made for; using it with another event or sort, or sending an empty one or one that doesn't decode, returns `400 invalid_cursor`. The cursor is **not signed**: a client that edits a valid-looking one only jumps to another place in a list that is public anyway (reviewed 2026-11-20). It isn't tied to the filters either: changing a filter while reusing `next_cursor` continues from the same position with the new filters. Runs in SQL, not cached.

**Section detail** (built ✓): `event_id`, `section_id`, `name`, `currency`, and `seats[]` in map order (row by row). Each seat has `seat_id`, `row`, `number`, `rating` (or `null`) and `status`, the first rule that applies:
1. the event is cancelled, the seat has no ticket, or its ticket is held or sold → `unavailable`
2. a public window of its release is open → `available`
3. only a presale window is open → `presale`
4. a window opens later → `not_yet_on_sale`
5. otherwise (no windows at all, i.e. held back, or every window closed) → `unavailable`

What else a seat carries depends on its status: `available` and `presale` add `ticket_id`, `price` (cents) and `release` (`release_id`, `name`, `type`); `not_yet_on_sale` adds `price`, `release` and `on_sale_at` (the earliest window still to open), but no `ticket_id`; `unavailable` adds nothing, so a held, sold or held-back seat can't be told apart. A postponed event stays on sale. Not cached by browsers (`no-store`). Errors: `400 invalid_event_id` / `invalid_section_id`, `404 event_not_found` (missing or draft), `404 section_not_found` (missing, or not in this event's layout).

## Buying

| Method | Path | Purpose | Phase |
|---|---|---|---|
| POST | `/api/v1/holds` | Body: `event_id`, `ticket_ids`, optional `presale_code`. Returns `201` with the hold, `expires_at` and each ticket's `held_price`. | 1 |
| GET | `/api/v1/holds/{hold_id}` | Checkout summary and time left. Expired → `410`. | 1 |
| PATCH | `/api/v1/holds/{hold_id}` | Add or remove tickets. Doesn't reset the timer. | 1 |
| DELETE | `/api/v1/holds/{hold_id}` | Release the hold | 1 |
| POST | `/api/v1/payments` | Body: `hold_id`. Creates a pending payment, extends the hold, returns `payment_id` and `checkout_url`. A repeat request returns the existing pending payment. | 1 |
| GET | `/api/v1/payments/{payment_id}` | Polled after the redirect until `succeeded` or `failed` | 1 |
| POST | `/api/v1/webhooks/payments` | Called by the provider. Updates the payment; on success creates the order and marks the tickets sold. | 1 |

**`POST /holds` checks:** sign-in; every ticket is available and in this event; each ticket's release has a window open now, with the right presale code if required; the fan stays within `ticket_limit`; the fan has no other active hold for this event.

## After buying

| Method | Path | Purpose | Phase |
|---|---|---|---|
| GET | `/api/v1/orders` | My orders. Read-only; orders exist only after a successful payment. | 1 |
| GET | `/api/v1/orders/{order_id}` | One order | 1 |
| GET | `/api/v1/orders/{order_id}/tickets` | Tickets bought in this order, as a receipt | 1 |
| GET | `/api/v1/tickets` | Tickets I currently own | 1 |
| GET | `/api/v1/tickets/{ticket_id}` | One ticket and its barcode | 1 |

## Transfers

| Method | Path | Purpose | Phase |
|---|---|---|---|
| POST | `/api/v1/transfers` | Body: `ticket_id`, `recipient_email`. Creates a pending transfer. | 4 |
| POST | `/api/v1/transfers/{transfer_id}/accept` | Recipient only | 4 |
| POST | `/api/v1/transfers/{transfer_id}/deny` | Recipient only | 4 |
| POST | `/api/v1/transfers/{transfer_id}/cancel` | Sender only; kept in history | 4 |

## Resale

| Method | Path | Purpose | Phase |
|---|---|---|---|
| POST | `/api/v1/listings` | Body: `ticket_id`, `price` | 4 |
| GET | `/api/v1/listings?event_id=` | All resale listings, public | 4 |
| GET | `/api/v1/me/listings` | My listings | 4 |
| DELETE | `/api/v1/listings/{listing_id}` | Take a listing down | 4 |

Resale purchases go through the same holds and payments flow.

---

# Organizer side

Every organizer request checks that the resource belongs to the signed-in organization; otherwise `404`.

## Account

| Method | Path | Purpose | Phase |
|---|---|---|---|
| POST | `/api/v1/organizer/auth/login` | Organization login | 1 |
| POST | `/api/v1/organizer/auth/logout` | | 1 |

## Venues and layouts

| Method | Path | Purpose | Phase |
|---|---|---|---|
| GET | `/api/v1/organizer/venues` | My venues | 1 |
| POST | `/api/v1/organizer/venues` | Create a venue | 1 |
| GET | `/api/v1/organizer/venues/{venue_id}` | One venue | 1 |
| PATCH | `/api/v1/organizer/venues/{venue_id}` | Edit a venue | 1 |
| DELETE | `/api/v1/organizer/venues/{venue_id}` | Archive, or `409` if events reference it | 3 |
| GET | `/api/v1/organizer/venues/{venue_id}/layouts` | The venue's layouts | 1 |
| POST | `/api/v1/organizer/venues/{venue_id}/layouts` | Create a layout with its sections and seats | 1 |

## Events

| Method | Path | Purpose | Phase |
|---|---|---|---|
| GET | `/api/v1/organizer/events` | My events, including drafts | 1 |
| POST | `/api/v1/organizer/events` | Create an event: venue, `layout_id`, subcategory, times, `ticket_limit` | 1 |
| GET | `/api/v1/organizer/events/{event_id}` | One event, including drafts | 1 |
| PATCH | `/api/v1/organizer/events/{event_id}` | Edit; some fields locked once tickets are sold | 1 |
| POST | `/api/v1/organizer/events/{event_id}/publish` | Make it visible. Requires at least one release with a window. | 1 |
| POST | `/api/v1/organizer/events/{event_id}/cancel` | Cancel and refund all orders | 3 |
| GET | `/api/v1/organizer/events/{event_id}/sales` | Sales report | 3 |
| PUT | `/api/v1/organizer/events/{event_id}/setlist` | Set the event's setlist | 4 |

## Releases and windows

| Method | Path | Purpose | Phase |
|---|---|---|---|
| GET | `/api/v1/organizer/events/{event_id}/releases` | The event's releases | 1 |
| POST | `/api/v1/organizer/events/{event_id}/releases` | Create a release: name, `release_type`, price | 1 |
| PATCH | `/api/v1/organizer/releases/{release_id}` | Change name or price. Type locked once anything sells. | 1 |
| DELETE | `/api/v1/organizer/releases/{release_id}` | Only if none of its tickets are held or sold | 1 |
| POST | `/api/v1/organizer/releases/{release_id}/tickets` | Assign seats to this release: creates their tickets, or moves available ones | 1 |
| POST | `/api/v1/organizer/releases/{release_id}/windows` | Add a window: `starts_at`, `ends_at`, optional `presale_code` | 1 |
| DELETE | `/api/v1/organizer/windows/{window_id}` | Remove a window | 1 |

**Setup order:** create event → create releases → assign seats (this creates the tickets) → add windows → publish. Seats never assigned get no ticket. A release with no windows never goes on sale, which covers seats held back for guests.

## Matches

| Method | Path | Purpose | Phase |
|---|---|---|---|
| POST | `/api/v1/organizer/events/{event_id}/matches` | Add a match: two teams and times | 1 |
| PATCH | `/api/v1/organizer/matches/{match_id}` | Edit a match | 1 |
| DELETE | `/api/v1/organizer/matches/{match_id}` | Remove a match | 1 |

## Artists and teams

| Method | Path | Purpose | Phase |
|---|---|---|---|
| POST | `/api/v1/organizer/artists` | Create an artist | 3 |
| PATCH | `/api/v1/organizer/artists/{artist_id}` | Edit an artist | 3 |
| DELETE | `/api/v1/organizer/artists/{artist_id}` | Archive, or `409` if events reference it | 3 |
| POST | `/api/v1/organizer/artists/{artist_id}/gallery` | Add a gallery image (pre-signed upload) | 4 |

---

# Background jobs (no endpoints)

- **Hold expiry:** finds active holds past `expires_at`, marks them `expired`, and frees their tickets in the same transaction.
- **Shutdown (decided 2026-11-20):** on SIGTERM a running job's context is cancelled and the worker exits once the job returns; runs are not allowed to finish first, because the platform kills the process about 10s later anyway. Every job must therefore be safe to stop at any point: one transaction per unit of work, so a cancelled one rolls back and is redone after the restart.
- **Trending:** recomputes trending events and artists on a schedule and caches the results.
- **Refunds:** issues refunds when an event is cancelled, or when a payment succeeds after its hold already expired.

# Open decisions

- **Ticket list speed for large events** (2026-11-20: agreed to keep the schema as it is for now; measure first in Phase 2, then decide): `ListBuyableTickets` can't use an index for its order: the price is on `releases`, the rating on `seats`, "on sale now" depends on the time, and `quantity` counts the whole set. So every page computes and sorts all buyable tickets (keyset paging is kept for correctness: no skipped or repeated tickets). Option: copy `price_cents` and `rating_key` onto `tickets` with a partial index `(event_id, price_cents, ticket_id) WHERE ticket_status = 'available'`. Cost: two copies of the price to keep in sync (a price change updates every ticket of the release), and `quantity` still needs the whole set. **First** seed an 80k-ticket event and measure with `EXPLAIN ANALYZE` under k6; the Phase 2 micro-cache may be enough, since most fans read page 1 with no filters.

- **Build the Turnstile verifier before the first deploy (decided 2026-11-27):** Cloudflare Turnstile checks `challenge_token` in production, and an outage of it fails closed (an email under attack stays protected; a real fan over the ceiling can't log in until it is back). Not built yet, so **production refuses to start** (3.5 "Login order").

- **A per-IP limit in memory in front of `ClientLimit` (Phase 2, with k6; found in review 2026-11-27):** since the global rate moved after the per-client limit, a flood from one IP costs a Redis call per request before it is refused. The limit's number must come from load tests, or it refuses a venue's NAT full of fans ("Rate limits").

- ~~Held tickets look sold out~~: **decided 2026-12-03**, `sale_status: "all_held"` (Step 4 design, 4.1).

- **Artists and teams:** created by organizers, or by a platform admin (`/admin/...`)?
- **`/me` for orders and tickets:** keep as is, or move to `/me/orders` and `/me/tickets`?
- **Email change and email verification:** `PATCH /me` refuses `email` until the API can send a confirmation email (decided 2026-11-28); build it with password reset.
- **Password reset:** add the password reset pair. (Token refresh is not needed: sessions are stateful with a sliding lifetime, see "Decided: fan auth".)
- **Insurance and delivery method:** drop, or add later as order fields.

# Decided: fan auth (2026-11-22, step 3)

1. **Stateful sessions in a cookie.** Login creates a session on the server; the cookie holds only a random token (32 bytes from `crypto/rand`, base64url) that points to it. No JWT. (Since 2026-11-26 the token also carries the user ID, the session's absolute expiry and a 16-byte HMAC tag, so the server can tell its own tokens from made-up ones, and expired ones, without a lookup: 86 characters; see 3.4 D1.)
2. **Cookie:** `HttpOnly` (page JavaScript can't read it), `Secure` (HTTPS only), `SameSite=Strict` (never sent on requests started by another site), `Path=/`, no `Domain` (only our own host). Named **`__Host-session`**: with the `__Host-` prefix the browser itself enforces `Secure`, `Path=/` and no `Domain`, so no subdomain can plant or overwrite it.
3. **CSRF protection:** `SameSite=Strict`, plus an `Origin` check on **every** state-changing request (`POST`, `PUT`, `PATCH`, `DELETE`), with or without the session cookie (revised 2026-11-22: covering only requests with the cookie left login open to login CSRF). **One exception: the payment webhook** (`POST /api/v1/webhooks/payments`, step 5), which the provider's server calls without an `Origin`; it is mounted outside the check and verified by its signature instead, as it already is for rate limits (tier 0). It **fails closed**: a missing `Origin`, or one not in the allowed list, is refused (`403`). Request bodies must be `application/json` (else `415`), so a plain HTML form from another site can't submit one. The allowed list is the one in config, `CORS_ALLOWED_ORIGINS`, shared by CORS and this check; development includes the local frontend's origin. CORS sends `Access-Control-Allow-Credentials` for those origins only. Postman requests that change state send an `Origin` header. **Postman and curl send the cookie by hand** (decided 2026-11-22): the login request's test script saves the token from `Set-Cookie` into a collection variable, and later requests send `Cookie: __Host-session={{session_token}}` themselves, so plain `http://localhost` works without relaxing `Secure` on the server.
4. **Where sessions live (A3):** Postgres `sessions` table is the truth (new migration), with a Redis cache in front for the per-request lookup. Only a **SHA-256 hash** of the token is stored, in Postgres and in the Redis key, so a leaked copy of either can't be used to log in. Logout deletes the row, then the cache key. If Redis is down, the lookup reads Postgres (Redis stays optional).
5. **Lifetime (B2): sliding.** An idle timeout and an absolute limit, set in config: `SESSION_IDLE_TIMEOUT` (default `168h`, 7 days) and `SESSION_ABSOLUTE_TIMEOUT` (default `720h`, 30 days); idle must not exceed absolute. Activity pushes the expiry forward, written at most once an hour, not on every request. A **new token at every login** (prevents session fixation). Changing the password or email asks for the current password. No refresh tokens.
6. **Passwords: argon2id** with OWASP's settings (m=19 MiB, t=2, p=1), stored in the standard `$argon2id$v=19$m=…,t=…,p=…$salt$hash` format with a constant-time compare. A small semaphore caps how many hashes run at once (each needs 19 MiB). On login, a hash made with older settings is re-hashed. An unknown email still runs one hash against a dummy, so login takes the same time either way and doesn't reveal which emails have accounts.
7. **Logout and revocation:** log out this device (delete the session, send an expired cookie); log out everywhere (delete all of the user's sessions); a password change ends all the user's sessions, the current one included, and gives this browser a new one (revised 2026-11-28 from "the *other* sessions": if the password is changed because the cookie was stolen, the thief's copy of it must die too); an hourly worker job deletes expired sessions. Sessions are deleted, not marked revoked. A "your devices" list comes in Phase 4.
8. **Rate limiting moves to Redis** (decided 2026-11-22), so limits are shared by every API server and survive restarts. Built **first in step 3**, before the login limits that use it. Login lockout is keyed by **email + IP** (email alone would let anyone lock a fan out). Guessing one account from many IPs was **accepted** at first (decided 2026-11-22): no per-email limit, because the 15-character minimum and the blocklist make guessing impractical, and a per-email limit would let anyone slow down a real fan's logins. **Revised 2026-11-27, after review:** credential stuffing (many IPs, 5 guesses each per 15 minutes, against one account) is the main attack on ticketing accounts, so there is now a **per-email ceiling that asks for a challenge instead of locking** (3.5 "Login order"): a real fan always gets through by solving it, so nobody can lock a fan out on purpose, which keeps the reason for email + IP. If that Redis is down or full, the limiter **falls back to the in-memory limiter** (capped at `RATE_LIMIT_MAX_KEYS` buckets), so limits stay on, per server, and the API stays up (decided 2026-11-22). Limits live in **their own Redis, `redis-limits`** (decided 2026-11-22), because the cache Redis evicts least-used keys and a lockout key is exactly that: `noeviction` (when full it refuses writes, and the limiter falls back to memory), `maxmemory 512mb` (the short-lived keys: worst case per API server ≈ 1000 new keys/s × 15 min × 117–237 bytes measured ≈ 215 MB (**stale, noted 2026-11-29 after review:** the 1000/s assumed the global limit caps new keys; since it runs after `ClientLimit` (2026-11-26), requests it refuses have already created their client key, so new keys a second are bounded only by how fast the server answers, under the in-progress cap. **Measure again in Phase 2 with k6**; until then a full `redis-limits` refuses writes and the limits fall back to memory), corrected 2026-11-22 from 128mb, which assumed ~100 bytes a key; **raised 2026-11-27, after review, from 256mb** for the login challenge ceiling: one 24-hour count per account that failed a login in the last day, **~166 bytes each** (measured, Redis 7.4) **≈ 166 MB per million accounts**, on top of the ~215 MB; made-up emails leave none (3.5 "Login order"), so the ceiling grows with real accounts, never with an attacker's emails; an alert near full comes in Phase 2), and **AOF persistence saved every second** (`appendonly yes`, `appendfsync everysec`, a Docker volume), so counters and lockouts survive a restart; a crash loses at most the last second of counts. Counters are never written to Postgres. Configured by `RATE_LIMIT_REDIS_URL`.

# Step 3 design: fan auth (2026-11-22, for review)

Everything in "Decided: fan auth" above is agreed. This section turns it into a buildable design. Items marked **(proposal)** are new details for review; change any of them before code starts.

## 3.1 Endpoints

All under `/api/v1`, JSON in and out. `user` in a response is always:

```json
{"user_id": 42, "email": "fan@example.com", "first_name": "Mohy", "last_name": "Fan", "created_at": "2026-11-22T10:00:00Z"}
```

The password hash is never sent. Every endpoint below that changes state needs an allowed `Origin`, with or without the session cookie (403 `origin_not_allowed` otherwise); see 3.4.

| Endpoint | Auth | Body | Success | Errors |
|---|---|---|---|---|
| `POST /auth/signup` | none | `email`, `password`, `first_name`, `last_name` | **201** `{"user": …}` + `Set-Cookie` (signup also logs in, agreed) | 400 `invalid_body` / validation `fields`; **409 `email_taken`** (agreed); 429 `rate_limited` |
| `POST /auth/login` | none | `email`, `password`, optional `challenge_token` (a solved challenge, at most 2048 bytes) | **200** `{"user": …}` + `Set-Cookie` (a new session every time) | 400 validation (a missing field, a password over 4 KiB, a `challenge_token` over 2048 bytes); **401 `invalid_credentials`** (same for unknown email and wrong password); 429 `login_locked` + `Retry-After`; **429 `login_challenge_required`** (the email is over its challenge ceiling and the login carried no valid `challenge_token`: show the challenge and send the login again with its token; no `Retry-After`); 429 `server_busy` (hashing cap full, `Retry-After: 1`) |
| `POST /auth/logout` | cookie, if any | none | **204** + expired cookie. Also 204 with no or an unknown cookie: logging out is always safe to repeat. | 500 `internal` if the session can't be deleted (the database is down): the cookie is cleared all the same, so this browser is logged out, and the error says the session itself wasn't ended |
| `POST /auth/logout-all` | **required** | none | **204** + expired cookie; every session of the user is deleted (D2). **It resets nothing** (decided 2026-11-30): not the change-attempt limit, which nothing resets, and not the current-password lockout. After a theft, logout-all ends the thief's cookie at once; if the thief locked the current-password check, the fan waits at most its 15 minutes to change the password. (A reset here was built and dropped on 2026-11-29: a stale cookie still served from the cache, its "deleted" marker failed, could trigger it again and again, 15 guesses instead of 5; and resetting the change count let a fan loop change, logout-all, login, about 150 changes per 10 minutes per IP.) | 401 `unauthenticated`; 503 `service_unavailable` + `Retry-After: 5` when the session can't be checked (3.4, D4) |
| `GET /me` | **required** | — | **200** `{"user": …}` | 401 `unauthenticated` |
| `PATCH /me` | **required** | any of `first_name`, `last_name`, `new_password`; **`current_password` required with `new_password`** (and refused without it). **No `email`** (decided 2026-11-28): changing it waits for email verification | **200** `{"user": …}`. A name change keeps the session. A password change ends **every** session of the user, this one included, and sends a **new session cookie** (decided 2026-11-28) | 400 validation (`validation_failed`: a blank name, `current_password` missing or not needed, a `new_password` breaking the signup rules, checked against the names the account will have); 400 `nothing_to_change` (no field); 400 `email_change_unavailable` (an `email` field); 400 `same_password` (the new password is the current one): all checked in the service, every field problem reported at once; **403 `wrong_current_password`** (agreed); **409 `password_change_conflict`** (the stored hash changed during the change, was checked again and still matched, then changed again during the retry; that second change isn't checked, so the message claims only that the account changed again: try again; 2026-11-29); **429 `password_check_locked`** + `Retry-After` (5 wrong current passwords per user in 15 minutes, the login lockout's numbers; the 5th already answers it); **429 `rate_limited`** + `Retry-After`, "Too many password change attempts." (`RATE_LIMIT_PASSWORD_CHANGE`, **20 attempts per user an hour**, decided 2026-11-30: every attempt that ran argon2, right or wrong; counted after validation and before any hashing, never reset; refunded only when no argon2 ran: hashing busy at the first hash, the check already locked, a database error before the check, the request cancelled before any work. Once the current password is compared, the attempt counts: the new hash busy, a later database error, a conflict). A store error of either counter fails closed (500), like login's lockout. **Guesses with a stolen cookie:** the current-password lockout allows 5 per 15 minutes, so about 480 a day (at most 485 in any 24 hours, fixed windows); the change-attempt limit allows the same, 20 an hour. Accepted with no daily ceiling (decided 2026-11-28, option A, then at 120 a day; the final limits of 2026-11-30 make it about 480), against the 15-character minimum and the blocklist; logout-all ends a cookie-only thief at once; 429 `server_busy` |

Any protected endpoint without a valid session: **401 `unauthenticated`**, the same answer for no cookie, an unknown token and an expired session (nothing to learn from the difference). When the session couldn't be checked at all (Postgres and Redis unreachable), **503 `service_unavailable`** with `Retry-After: 5` instead, so the frontend doesn't log the fan out over our outage (3.4, D4). A cookie that leads to no session is left alone: only logout and logout-all clear the cookie (3.4 D3).

**Validation (agreed 2026-11-22)**, in each body's `Validate()`:
- `email`: trimmed and lowercased (the schema requires lowercase), at most 254 characters, a plain address (`net/mail`, no display name).
- `password` / `new_password`: follows **NIST SP 800-63B revision 4** (agreed 2026-11-22): **at least 15 characters** (the minimum when a password is the only login factor), at most 128 (NIST asks to allow at least 64; the cap bounds the hashing work); **no composition rules** ("must contain a digit, an uppercase letter, a symbol"): NIST forbids them ("SHALL NOT"), because people meet them with predictable patterns like `Summer2024!`; digits and symbols are allowed, just never required; every printable character and Unicode allowed, Unicode-normalized (NFKC) before hashing; **checked against a list of common passwords**, kept simple for now (agreed 2026-11-22): a small list embedded in the program, plus the user's own email and name and "ticketsmaster"; checking leaked-password services (Have I Been Pwned) is a possible later upgrade; no forced periodic changes, no hints, no security questions. Length is counted in characters, not bytes. **Also capped at 4 KiB as sent**, checked before normalizing, at signup and at login (found in review, 2026-11-24): NFKC expands some characters 11 times or more, so a 1 MB password cost 265 ms of CPU and 66 MiB at signup, and at login it ran inside a hashing slot; 4 KiB leaves room for any 128 characters, however typed (Hangul as separate jamo takes 9 bytes each). The own-words check compares **case-folded** text (`cases.Fold`), so "Straße" matches "STRASSE"; it only uses the fields that passed their own checks.
- `first_name`, `last_name`: trimmed, 1 to 100 characters.

**Accepted trade-off (agreed):** `409 email_taken` on signup tells a visitor that an email has an account. The usual fix is to email the owner instead, and we have no email service yet. The signup rate limit (by IP) slows anyone collecting emails this way.

## 3.2 The `sessions` table (new migration)

```sql
CREATE TABLE sessions (
  token_hash          bytea PRIMARY KEY,      -- SHA-256 of the token
  user_id             bigint NOT NULL REFERENCES users (user_id) ON DELETE CASCADE,
  created_at          timestamptz NOT NULL,   -- from the service's clock, like the other two
  expires_at          timestamptz NOT NULL,   -- when it stops working: min(idle, absolute)
  absolute_expires_at timestamptz NOT NULL,   -- created_at + SESSION_ABSOLUTE_TIMEOUT, never moves
  CONSTRAINT sessions_token_hash_is_sha256    CHECK (length(token_hash) = 32),
  CONSTRAINT sessions_expires_after_creation  CHECK (created_at < expires_at),
  CONSTRAINT sessions_expires_within_limit    CHECK (expires_at <= absolute_expires_at)
);
CREATE INDEX sessions_user_id_idx ON sessions (user_id);       -- log out everywhere, password change
CREATE INDEX sessions_expires_at_idx ON sessions (expires_at); -- the cleanup job
```

- **One expiry to check:** `expires_at` is always the earlier of "idle limit" and "absolute limit", so every check is just `expires_at > now()`.
- **Sliding:** when a request uses a session whose `expires_at` was last pushed more than an hour ago (`now + idle − expires_at > 1h`) **and hasn't reached the absolute limit yet (`expires_at < absolute_expires_at`)**, it becomes `least(now + idle, absolute_expires_at)`. So at most one write per session per hour, and never past the 30-day limit. (The second condition added 2026-11-22 after review: without it, from about day 23, when `expires_at` already equals the absolute limit, the first test stays true, so every request would run an update that changes nothing and delete the Redis entry, and the cache would stop helping for the last 7 days of every session.)
- `ON DELETE CASCADE`: deleting a user removes their sessions with them.
- No IP or browser stored yet: the "your devices" list (Phase 4) adds them.
- **Built (build step 2):** migration `20261122150000_sessions.sql`; queries in `db/queries/auth.sql`. **All session times come from the service's clock** and are passed in (`now`, `expires_at`, `created_at`), like the catalog's `Now`: tests put a session exactly at its expiry without waiting, and the Redis cache's expiry comes from the same clock as the check. The checks are named, so tests and errors say which rule a row broke.
- **Queries:** users: `CreateUser` (a taken email is a unique violation on `users_email_key` → 409 `email_taken`), `GetUserByEmail` (login, with the hash), `GetUser` (`/me`, never the hash), `GetUserPasswordHash`, `UpdateUserProfile` (only the given names; no email parameter until email verification exists, decided 2026-11-28), `ChangeUserPassword` (the password change, PATCH /me: writes only while the hash the current password was checked against is still stored), `UpdateUserPasswordHash` (unconditional; not used by the API since 2026-11-28, only by tests), `RehashUserPassword` (login's re-hash: writes only while the hash it verified is still stored, so it can't undo a password change made meanwhile). Sessions: `CreateSession` (only while the password hash the login verified is still the user's, read `FOR SHARE`; 0 rows → 401, decided 2026-11-22: otherwise a login racing a password change could keep a session the change was meant to end), `GetSession` (valid strictly before `expires_at`), `SlideSession` (capped at the absolute limit; no row = gone), `DeleteSession`, `DeleteUserSessions` and `DeleteOtherUserSessions` (both return the deleted hashes, so their Redis entries can be deleted too; a nil `keep` ends every session, never none), `DeleteExpiredSessions` (in batches, for the hourly job; it re-checks the expiry on the row it deletes and skips rows being changed, so it can't delete a session extended while it ran). The three races have tests with two real connections.

## 3.3 Following a logged-in request

```
cookie __Host-session=<token>
  → tag check (HMAC, 3.4 D1): not issued here → no session, nothing read
  → the token's own absolute expiry <= now (the service's clock) → no session, nothing read, no marker
  → SHA-256 of the whole token → hash
  → Redis GET auth:session:v1:<hash hex>
       hit  → {user_id, expires_at, absolute_expires_at}, or the "deleted" marker → no session
       miss → the read cap of the token's user (3.4 D14; over it: no read, anonymous, protected routes 429)
            → Postgres: SELECT … WHERE token_hash = $1 AND user_id = <the token's> AND expires_at > now()
              → found: Redis SET NX (never overwrites) with TTL = min(5 min, time until expires_at)   (agreed: 5 min)
              → not found: no session, and the "deleted" marker is cached for 5 minutes (SET NX), so a dead token can't be
                replayed against Postgres (2026-11-26); unsigned tokens never get this far (3.4 D1)
  → expired?            → no session
  → user_id or absolute_expires_at differs from the token's? → no session, logged at ERROR (a bug or a leaked secret;
    the user is checked here too, not only by Postgres's filter: a cache hit is read by the hash alone, 2026-11-27)
  → due for sliding?    (pushed over 1h ago AND expires_at < absolute_expires_at)
                        → Postgres UPDATE expires_at, then Redis DEL (the next request caches the new value)
  → the user ID goes into the request context (reqctx.WithUserID)
```

- **The refill race is closed (decided 2026-11-23, option b):** a request reads the session from Postgres just before a logout and caches its copy just after; the deleted token would then work for up to 5 more minutes. That matters most for log out everywhere and the password change, which exist to cut someone off now. So logout, log out everywhere and the password change delete the Postgres row first, then write a **"deleted" marker** over the cache entry (plain SET, 5 minutes), and lookups fill the cache with **SET NX**, which never overwrites: a late copy finds the marker and is dropped, and a lookup that finds the marker answers "no session" without Postgres. A marker is written when Postgres actually deleted a row, and, since 2026-11-26, when a signed token's lookup gets a definite "no session" from Postgres (3.3 above, D1). Tokens that fail the signature check write nothing, and are refused before any read; a logout with a made-up token deletes nothing and writes nothing either. A Postgres error or the read cap's refusal (D14) writes nothing. A slide still just removes the entry: the session stays valid, and a lookup that read the old expiry and fills it back only costs one more slide. A lookup's reads and its fill share a **2 s** deadline (`lookupTimeout`), so a copy can only arrive within 2 s of its Postgres read, far within the marker's 5 minutes; this also keeps a stuck database from holding every request with a cookie, since the lookup runs before the request's timeout middleware (3.4). Left open: if the marker write fails or Redis evicts it, that session falls back to the 5-minute cap.
- Redis down or failing: read Postgres every time (Redis stays optional), as the catalog does. Each user's Postgres session reads are then capped (D14), so one client replaying its tokens can't turn its 429s into database work.
- The user ID is stored in `reqctx`, next to the request ID and client IP, so platform code (logging, rate limiting) can read it without importing the `auth` package. Request log lines gain `user_id` (agreed). Services use it for **authorization**: every query on a fan's own data filters by it (`WHERE user_id = $me`), so someone else's hold or order answers 404.

## 3.4 Middleware

New middlewares, and where they go in the existing chain (order revised 2026-11-22 after review):

```
RequestID → RealIP → LogRequests → Recover → SecurityHeaders → CORS
  → CheckOrigin (new)   EVERY POST/PUT/PATCH/DELETE, with or without a cookie: Origin must be in CORS_ALLOWED_ORIGINS, else 403
                        (except the payment webhook, see below)
  → ConcurrencyLimit    at most RATE_LIMIT_GLOBAL_CONCURRENCY requests in progress on this server
  → LoadSession (new)   a valid session puts the user ID in the context; a missing or bad one does NOT reject;
                        a token this server didn't sign is refused without any lookup; it never sets a cookie;
                        a token whose user is over the Postgres read cap (cache not answering only) goes on as
                        anonymous, marked for RequireUser's 429; it never rejects
  → ClientLimit (new, replaces RateLimit(…, Anonymous, ByIP)): user ID when logged in, IP otherwise; in redis-limits
  → GlobalLimit         per server (in memory), RATE_LIMIT_GLOBAL of admitted requests: after ClientLimit, so a
                        client's refused requests never take a global token (decided 2026-11-26)
  → EndPreflight → Timeout
  → routes; protected ones are in a group with RequireUser (new): no user in the context → 401 unauthenticated
                        (503 service_unavailable when the lookup failed, 429 rate_limited over the read cap)
```

**Decided for build step 6 (2026-11-26), built as decided:**

- **D1. Signed session tokens instead of a failed-lookup limit (revised 2026-11-26, after review).** First built as a per-IP limit on failed lookups (`RATE_LIMIT_SESSION_FAILURES`, Peek before the lookup, count on failure). The review found that anyone on a shared IP (campus, office, hotel Wi-Fi, carrier NAT) could send 30 made-up cookies and get **every logged-in fan behind that IP refused** (429 on every route, for 30 minutes, kept up for free), and that fans returning with expired cookies would trip it by themselves. Checking the cache first doesn't close it: an entry exists only after a Postgres read and lives 5 minutes, so a fan who just logged in, or whose entry expired or was evicted, would still be refused, and with Redis down everyone would. The root cause: before Postgres answers, a valid uncached cookie and a made-up one look the same. **Decided: the token carries a tag** (`auth.tokenSigner`). **Format v2 (since the second review of 2026-11-26):** 32 random bytes | the user ID (int64, big-endian, 8 bytes) | the session's absolute expiry in Unix seconds (int64, big-endian, 8 bytes) | the first 16 bytes of HMAC-SHA256(`SESSION_TOKEN_SECRET`, context | the 48 bytes before it): 64 bytes, **86 characters** of base64url. (v1 was 32 random bytes and a tag of them, 64 characters; the context names the version, `ticketsmaster session token v2:`, so a v1 token can never verify.) The length is checked exactly, the base64 decode is strict, the tag compare constant-time, and a signed user ID of 0 or less is refused (a bug). A made-up cookie fails the tag check (one HMAC) and is treated like a malformed one: no Redis, no Postgres. **Why the user ID and the expiry:** the user ID lets D14 key its cap **per user before any lookup** (a cap per token gave an account with K tokens K times the budget), and the expiry gives **every token a hard end the server enforces by its clock alone**: past it, no cache read, no read cap, no Postgres read and no marker, whatever the cache or the database hold. A session's absolute expiry is cut to the whole second when it is created, so the token and the row hold the same instant (`expires_at` stays `least(now + idle, absolute)`). A row whose `user_id` differs from the token's is never found: `GetSession` filters on the token's user (after review, 2026-11-26), so it is "no session", cached as the marker, and nothing wrong reaches the cache. A row whose `absolute_expires_at` differs from the token's is no session too, and is logged at ERROR (throttled, never the token or its hash, with `token_user_id`): only a bug or a leaked secret can cause either. Neither value is secret (the cookie is `HttpOnly`); the row stays the truth. The database and the cache still key on the SHA-256 of the **whole** token (no schema change). Logins bound how many real tokens exist. A dead real token (logged out, or expired) would still miss Redis and read Postgres on every request (found in a second review), and nothing per client stands in front of that read: `LoadSession` runs before `ClientLimit`, and since the global rate moved after `ClientLimit` (2026-11-26, "Rate limits") it doesn't either, so one replayed token would be bounded only by the in-progress cap (`RATE_LIMIT_GLOBAL_CONCURRENCY`) and the pool. So **"no session" is cached too:** when Postgres definitely answers "no session" for a signed token, the cache writes the same "deleted" marker logout writes (SET NX, never over an existing entry, 5 minutes); a Postgres error writes nothing, and a failed marker write only costs speed. Each dead token then costs about **one Postgres read per 5 minutes** while the cache Redis is up; without it, D14 caps the reads. So **the failed-lookup limit is removed** (`RATE_LIMIT_SESSION_FAILURES` and the rule are gone) and no neighbour can affect another fan. The database still stores only the token's SHA-256. **Each format change is a one-time mass logout** (decided 2026-11-26, after review): every cookie of the old format becomes anonymous on deploy. The old rows are left behind, accepted: no token can use them, and a logout or login sending an old cookie deletes nothing (`Delete` refuses a token it can't parse, without a store call), so they go when they reach their idle expiry (at most 7 days), at the hourly cleanup job (build step 8), or at a log out everywhere. v1 rows existed only in the dev database. `SESSION_TOKEN_SECRET` (at least 32 random bytes, base64) is required in production; elsewhere an empty one means a random one at startup (each restart logs every fan out). Changing it logs every fan out (a list of previous secrets could allow rotation later).
- **D2.** ~~Over the failed-lookup limit: 429.~~ Removed with the limit (D1).
- **D3. Dead cookies are left alone (revised 2026-11-26, after review; first built as "cleared").** A token this server didn't sign (malformed or made up), or a signed one with no session, makes the request go on **as anonymous**; `LoadSession` never issues a session (only signup and login do) and **never sends `Set-Cookie`**: only logout and logout-all clear the cookie. Tokens not signed here: no lookup. No special status: a public route answers normally, a protected one gets `RequireUser`'s 401. Why not clear: signup and login end the browser's old session and set a new cookie. A request still in flight with the old cookie (a seat-map poll) then finds no session; if its clearing `Set-Cookie` reached the browser after the login's response, the browser would delete the new cookie and the fan would be logged out right after logging in. The options were: keep clearing (the race stays), clear only unsigned cookies (the race remains whenever the secret changes: every restart in dev without `SESSION_TOKEN_SECRET`), clear expired but not deleted sessions (needs the store to say why, and the cleanup job blurs it), or never clear (**chosen**). Cost: a dead cookie stays in the browser until its `Max-Age` (at most 30 days); each request carrying it costs one HMAC if unsigned or past its own expiry, or one cache read finding the "no session" marker (D1), or with the cache down one capped Postgres read (D14). A login carrying a dead cookie sends exactly one `Set-Cookie`, the new session's (tested, with the race itself).
- **D4. Lookup errors** (anything but `ErrNoSession`, e.g. Postgres and Redis down): a warning is logged (never the token), the request is marked "session lookup failed" (an `auth`-private context key) and goes on as anonymous; the cookie is kept. `RequireUser` then answers **503 `service_unavailable`** with `Retry-After: 5` instead of 401. Public routes go on anonymously. During an outage every request with a cookie fails alike, so this warning, the session cache's "read failed" and "write failed" ones, and the slide's, are written **at most once every 10 s** per server, with the number left out (`skipped`).
- **D5. `user_id` on every log line of a request.** Context values only flow inward, and `LogRequests` writes its line after the inner handlers return, so it can't see a value `LoadSession` adds. `reqctx.WithUserSlot` adds an empty, concurrency-safe slot (`sync/atomic`), which `LogRequests` creates before calling `next`; `reqctx.WithUserID` fills the slot if the context has one (else adds a filled one); `reqctx.UserID` reads it. The slog handler adds `user_id` to every `*Context` record when present, like `request_id`, **unless the record (or `logger.With`) already has one**, so it is never written twice. `reqctx` still imports nothing of ours. After review (2026-11-26): the slot is **filled once only** (an ID of 0 or less panics, a bug; the same user again does nothing; another user panics, also a bug, since a refill would change the identity `RequireUser`, the per-user limit and the log line see for the rest of the request); and `request_id` and `user_id` always go at the **top level** of the line, also from a logger with an open group (the handler keeps groups opened after it and applies them after adding the context values; only grouped loggers pay for that, and none are used today).
- **D6. Per-user limit.** `RATE_LIMIT_USER` (rule `client_user`, `1200/1m`) keyed by the user ID in decimal; requests without a user keep `RATE_LIMIT_ANONYMOUS` (`client_anonymous`, `600/1m`, `ByIP`). A logged-in request is **not** also counted per IP. `httpx.ClientLimit(limiter, anonymous, user, exempt...)` picks the rule and key per request and shares `RateLimit`'s body (headers, 429, fail-open); `RateLimit` stays for the per-action rules.
- **D7. CORS:** `AllowCredentials: true` (only for the allowed origins); `Authorization` removed from the allowed headers (the session is a cookie, decided 2026-11-22).
- **D8. `RequireUser`:** a user in the context → next; the D4 marker → 503; otherwise **401 `unauthenticated`**, the same `errUnauthenticated` the service uses.
- **D9. Logout-all behind `RequireUser`:** `Service.LogoutAll(ctx, userID)`; the handler reads the user from `reqctx.UserID` (and answers 401 itself if it's missing, in case the route is ever mounted without `RequireUser`). `POST /auth/logout` stays public.
- **D10.** `LoadSession` also stores the current token's **hash** (never the token) under an `auth`-private key, read by the unexported `sessionTokenHash`. It was meant for `PATCH /me` to keep this session while ending the others. **Since 2026-11-28 the password change ends every session, this one included, and creates a new one** (build step 7, decision 4B), so nothing uses it now; neither does `Repository.DeleteOtherSessions`. Both are kept, tested, for a later "log out my other devices"; removing them instead is listed in `docs/open-items.md`.
- **D11. No health-check exemption** in `LoadSession`: without a cookie it does nothing.
- **D12. Placement:** `internal/auth/middleware.go`, `auth.NewMiddleware(sessions)` with `LoadSession` and `RequireUser`; `server.Deps.Sessions` is required (`server.New` panics without it). The lookup has its own 2 s deadline (`lookupTimeout`), which is why `LoadSession` may run before `Timeout`.
- **D13. Cacheable responses that set a cookie are private (after review, 2026-11-26).** Built when `LoadSession` cleared dead cookies on any route, including `GET /layouts/{id}` (`Cache-Control: public`): a shared cache (a CDN) storing that response would replay the clearing `Set-Cookie` to everyone and log out every fan viewing the page. `WriteCacheableJSON` therefore sends `private` when the response already sets a cookie (the browser may still keep it). Since D3's revision no middleware sets a cookie on such a route, so this is now a safety net, kept so that a future middleware setting a cookie can't make a CDN replay it.
- **D14. Each user's Postgres session reads are capped (after review, 2026-11-26; per token at first, per user since the second review that day).** `LoadSession` runs before `ClientLimit` (it needs the user), so without the cache Redis (`REDIS_URL` unset, an allowed setup, or Redis down) every request with a signed cookie read Postgres before anyone could answer 429, and one client replaying one token, live or dead, could make the database do a read for every request, bounded only by the in-progress cap (`RATE_LIMIT_GLOBAL_CONCURRENCY`) and the pool: the global rate runs after `ClientLimit` (2026-11-26, "Rate limits"), so it doesn't stand in front of the lookup. The options were: accept it and fix the comment, a per-IP cap while the cache is down (brings the neighbour lockout back during outages), check the per-IP limit before the lookup for everyone (logged-in fans behind one NAT would share 600/min again), make the cache Redis required (breaks "Redis is optional" and doesn't cover outages), or a **cap below the cache (chosen)**. `auth.SessionReadLimit{Limiter, Rule}`, required by `NewSessions`: a `readLimitedStore` between the cache and Postgres counts each Postgres read (a cache miss, or a failed cache read) in the per-client limiter (redis-limits, with the memory fallback), **keyed by the user ID the signed token carries, in decimal** (D1), rule `session_reads` with **`RATE_LIMIT_USER`'s value** (decided: a user's tokens can't cause more reads than the user may make requests, so a fan never notices; its own buckets, never shared with `client_user`'s). It is never consulted on a cache hit or a marker, nor for a token that fails the tag check or is past its own expiry. With the cache up, a token reads Postgres about once per 5 minutes and never gets near it. **Why per user, not per token (second review):** one account can collect many tokens (a login without a cookie ends no other session; `RATE_LIMIT_LOGIN` is 30/10m per IP, and sessions live 7 idle days), so K tokens got K × the cap, and with the cache down the real ceiling was again only the in-progress cap and the pool. Per user, all of an account's tokens share one budget, and more budget needs more accounts (signup: 10 an hour per IP). Keying per user before the lookup needs the user ID in the token (D1). **Not moving `ClientLimit` before `LoadSession` (decided):** dead tokens would then use up a victim's request budget all the time, not only during cache outages. If the request has already ended, the cap isn't consulted at all; if it ends while the limiter answers, the read is skipped and the context's error returned, but that unit is spent (accepted, decided 2026-11-26: a refund would need a new `Limiter` method). **Over the cap (revised 2026-11-26, after review; first built as a 429 from `LoadSession` on every route): no read, and the request goes on as anonymous, marked; `RequireUser` answers 429 `rate_limited` with the cap's `Retry-After`** on protected routes, never 401 (which would log the fan out). Public routes, login and logout keep working, limited per IP by `ClientLimit`. Why: with a 429 on every route, anyone holding an old token of a fan could lock that fan out of logging in and out while the cache was down (a fresh login gives a token for the same empty bucket). The options were: keep the 429 and document it, anonymous with 503 on protected routes (hides the limit behind "can't check your login"), anonymous with 429 on protected routes (**chosen**), or back to a cap per token. Logged at most every 10 s with the `user_id` whose bucket is empty, never the token. The refusal is not "no session": no marker is written. A failing limiter lets the read through (fail open) and is logged. Keyed by user, never by IP, so a neighbour's replay can't touch your budget.
- **Noted for later (after review, 2026-11-26):** one IP with N accounts gets N × `RATE_LIMIT_USER`; bounded by signup's 10 an hour per IP and the global limit; a loose per-IP ceiling for logged-in traffic could come later.
- **Accepted risks of the per-user read cap (decided 2026-11-26):**
  - **A targeted lockout of one fan's account (re-reviewed and accepted, decided 2026-11-26).** Anyone holding a token that was once a fan's, within its 30 days (a shared PC, a leaked log), can replay it about 20 times a second and use up that fan's read budget during a cache outage, and **all the time when `REDIS_URL` is unset**, which production allows, even after a logout or a password change (the token still names the user and still verifies). They never get access. The fan keeps public pages, login and logout (served as anonymous, since the change to D14 earlier that day), but gets **429 on every protected route, checkout included,** until the bucket refills or the cache answers again; logging in from a clean browser doesn't help, since the new token names the same user. Options weighed: an in-memory list of dead tokens on each server (a bounded LRU, checked before the read cap when Redis doesn't answer: a stolen dead token would cost one read per server and leave the fan's budget alone), making `REDIS_URL` required in production (turns "always" into "only during outages"), back to a cap per token plus a cap on sessions per user (each account gets N × the cap again), or only rewording these docs (**chosen**: the price is accepted). The in-memory dead-token list is the first thing to build if this becomes a problem.
  - A leaked `SESSION_TOKEN_SECRET` lets a forger target any user's budget that way, but still not log in: a forged token has no session row.
  - A later option: cap active sessions per user (a login past N ends the oldest), which also bounds how many tokens one account can hold.

- **CheckOrigin first, on every state-changing request (B3):** a forged request is refused before any other work. It must also cover requests *without* the session cookie: otherwise another site could post a hidden form to `/auth/login` with the attacker's credentials and log the victim into the attacker's account (**login CSRF**); the victim would then buy tickets that land with the attacker.
- **The payment webhook is the one exception:** the provider calls it server to server and sends no `Origin`, so the check would refuse every payment. Its path goes on CheckOrigin's exempt list (`httpx.CheckOrigin(allowed, exempt...)`, empty until the payments step) and it proves where it comes from with the provider's signature instead, the same exemption it has from rate limits (tier 0). A browser can't forge that signature, so nothing is lost.
- **JSON only (B3):** `DecodeJSON` refuses a body whose `Content-Type` isn't `application/json` with **415 `unsupported_media_type`**. A plain HTML form can't send JSON, so a cross-site request must pass a CORS preflight first, which only allowed origins pass.
- **GlobalLimit before LoadSession (B2; reversed 2026-11-26, after review: the global rate now runs after ClientLimit, see "Rate limits"; only the in-progress cap stays in front):** fake session cookies are all different, so they can't be cached; without a limit in front, each one would cost a Redis and a Postgres lookup. The global limit ran first. (The per-IP limit on failed lookups planned here was built, then replaced by signed tokens, D1: a made-up cookie costs one HMAC and no lookup. Dead signed tokens are answered by the cache's "no session" marker, or refused by their own expiry, and their Postgres reads capped per user, D14.)
- **LoadSession before the per-client limit:** so logged-in fans are limited per user (`RATE_LIMIT_USER`) and not per IP. A whole office behind one IP isn't limited as one person.
- **LoadSession doesn't reject** (public pages work with or without a login); **RequireUser** rejects, only on protected routes.
- CORS gains `AllowCredentials: true`, still only for the allowed origins.

## 3.5 Passwords (`internal/auth/password.go`, built in build step 3)

All of it is `auth.PasswordHasher`, made by `NewPasswordHasher(concurrency)`:

- `Hash(pw) → "$argon2id$v=19$m=19456,t=2,p=1$<salt>$<key>"`: the standard PHC format, a new 16-byte random salt each time, a 32-byte key. The password is Unicode-normalized (NFKC) first, in `Hash` and `Check` alike; that must never change.
- `Check(pw, stored) → (ok, needsRehash, err)`: reads the settings from the stored string, compares with `subtle.ConstantTimeCompare`, and reports `needsRehash` when the stored settings (memory, passes, threads, salt or key length) differ from the current ones (login then saves a fresh hash). A stored hash that isn't exactly the format, or whose settings are beyond fixed limits (1 GiB, 16 passes, 16 threads), is an **error, not a wrong password**, and is refused before any hashing.
- **Semaphore:** at most `PASSWORD_HASH_CONCURRENCY` hashes at once (agreed: default = the number of CPUs). When it's full, `Hash`, `Check` and `CheckNoAccount` return `ErrHasherBusy` and the request gets **429 `server_busy`** with `Retry-After: 1` at once, instead of waiting and piling up memory.
- **Unknown email at login:** `CheckNoAccount(pw)` checks against a dummy hash made by `NewPasswordHasher` (current settings, a random password nobody knows, never stored), so the answer, the same 401 `invalid_credentials`, takes as long as for a real account.
- **Login order (2026-11-23, after review; binding for the login service):**
  1. **Peek, look up, then count the attempt** (decided 2026-11-27, after review; before that the count came first, for every email). First `Lockout.Peek` reads the email + IP count without counting or creating a key: already locked → 429 `login_locked` at once, **without a Postgres read** or any hashing. Then read the user (`GetUserByEmail`); **no such user → `CheckNoAccount`, then 401, and nothing is counted**, so made-up emails leave no lockout key: in memory mode they can't push real lockouts out of the table, and they add no keys to the limits Redis (they are still capped per IP by `RATE_LIMIT_LOGIN`, 30/10m). For a real account, **count the attempt** (`Lockout.Attempt`: one atomic INCR, before any hashing; changed after review 2026-11-24); over the limit (a burst that passed the peek together) → 429 `login_locked`. Then `Check` the password against the stored hash (`verified`). **Accepted:** an email without an account never locks, so 5 failures from one IP tell whether an email has an account (before, unknown emails locked too, decided 2026-11-24); signup's 409 `email_taken` already tells that in one request (3.1). The count costs a store call that unknown emails skip (both do the peek): well inside the hashing's spread. A wrong password on the last allowed attempt (the 5th) → 429 `login_locked`. An attempt that checked no password (hashing busy, a database error, the race in step 3) is **refunded** (`Lockout.Refund`), so `server_busy` never locks a fan out. *Why before:* with "check if locked, then count the failure", every request in flight passed the check while the count was still low; 30 parallel guesses for one email + IP got 12 passwords checked, bounded only by the hashing slots (about 30 on a 64-core server). Counted first, at most 5 per window reach a check. **Accepted edges (2026-11-25):** a refund takes back from the window current when it runs, so a late one can move an ended window's unused allowance into the next (over N windows still at most 5N checks; a fixed window allows a similar burst at its edge anyway); and during a Redis outage switch, a refund can land in the other store (in Redis after recovery: one extra check, bounded by the refunds in flight at the switch). Reset and Refund run without the request's cancellation.
  1b. **The challenge ceiling (decided 2026-11-27, after review):** after the email + IP attempt and **the account lookup, only for an email that has an account** (option d, decided the same day: it reuses `GetUserByEmail`, no new query), the attempt is also counted **for the email alone**, from any IP (`Lockout.Attempt`, rule `login_email`, key `HMAC(normalized email)`, a fixed window like the lockout's): `LOGIN_CHALLENGE_FAILURES` **100 per email per `LOGIN_CHALLENGE_WINDOW` 24h** (NIST SP 800-63B allows up to 100), **reset by a successful login**. **Accepted (option a, decided 2026-11-27, after review): the reset tells when a fan last logged in.** Both counts are reset by a successful login, so an attacker who fails logins for an email and later checks whether its count went back to zero (fewer failures needed for `login_locked` from one IP, or no challenge asked past the ceiling) learns that the fan logged in successfully in between. Only the time of a successful login leaks, never the password or anything about the session. Accepted as it is. Past it, the login needs a valid `challenge_token`: **without one** (none, a refused one, no verifier, or a verifier that can't be reached: it **fails closed**) it gets **429 `login_challenge_required`** before any hashing, and both attempts are refunded (no password was checked), so refusals never pile up on the email + IP lockout; **with one** it goes on as usual, and a wrong password still counts. A refund that brings a count to 0 deletes the key, so no empty count waits out its day. **An email without an account leaves no ceiling count** (and no email + IP count, step 1): it gets the same dummy hash and the same 401 as a wrong password, so the two look the same until the limit is reached, and made-up emails can't fill the store (the limits Redis is sized per real account, decision 8; in memory they can't push real counts out). The per-IP login limit (`RATE_LIMIT_LOGIN`, 30/10m) still applies to unknown emails, unchanged. **Accepted trade-off:** past the ceiling, an email with an account asks for a challenge and one without doesn't, so an attacker who fails 100 logins for an email learns whether it has an account; signup's 409 `email_taken` already tells that in one request (3.1). The ceiling's count also costs a store call that unknown emails skip, like step 1's. **How fast this enumerates (accepted, 2026-11-28, after review):** telling "locks" from "never locks" takes 5 failures, so at the per-IP login limit (`RATE_LIMIT_LOGIN`, 30/10m, 180 an hour) one IP can classify about **36 emails an hour**, more than signup's 10 an hour per IP (`RATE_LIMIT_SIGNUP`). Unlike a signup probe, it leaves no account behind; but each probe of a real account adds 5 to that fan's ceiling count (toward the 100 a day that asks for a challenge). In memory mode (no limits Redis, or it is down), each server keeps its own ceiling counts, in a table of its own: when it is full, it drops the count with the fewest failures, never one at or over the ceiling, and if every count it samples is at the ceiling, the new email isn't counted on that server while it stays full (`ratelimit.NewMemoryCeiling`). The verifier is `auth.ChallengeVerifier` (`Verify(ctx, token, remoteIP)`). Outside production `main` passes `auth.DevChallenges`, which accepts exactly `dev-challenge-passed`. **The provider is Cloudflare Turnstile, failing closed** (decided 2026-11-27), not built yet: **production refuses to start without a verifier** (decided 2026-11-27, after review; `loginChallenges` in `cmd/api`). Without one no challenge could pass, so anyone could lock a fan out for a day by failing 100 logins for their email, and again the next day: the lockout the 2026-11-22 decision ruled out. Refusing to start makes "the provider comes before the first deploy" a rule the code enforces. The ceiling counts in a store of its own, never the lockout's (see "Rate limits": in memory, its 24-hour counts would push out the lockouts).
  2. If it needs a re-hash: `RehashUserPassword(old = verified, new)` **as its own statement, never in a transaction with `CreateSession`**. `CreateSession` holds a `FOR SHARE` lock on the user's row until its transaction ends; two logins of the same user that each did `CreateSession` then the re-hash would wait for each other forever (a deadlock, reproduced in review). If a row changed, `verified = new`.
  3. `CreateSession(verified_hash = verified)`. 1 row: logged in. 0 rows: the stored hash changed after step 1: **401 `invalid_credentials`**.
  - **Accepted trade-off (decided 2026-11-23):** 0 rows can also mean that another login of the same user re-hashed the same password in between (two logins at the same instant, both with a hash made before a settings change). That login then gets a false 401 and the fan simply logs in again. It can only happen right after the hash settings are raised, at most once per fan; a fallback (re-check the password against the new hash once) was considered and left out as not worth the code.
- **Password change order (2026-11-23, after review; binding for `PATCH /me`; built 2026-11-28):** in **one transaction at READ COMMITTED** (what `database.WithTx` uses): the hash update **first**, then the session delete, then the Redis cache entries of the deleted sessions (after the commit). **As built (build step 7):** `ChangeUserPassword` first, which writes only while the hash the current password was checked against is still stored (another device's change in between → nothing written, 403 `wrong_current_password`); then the names, if any; then `DeleteUserSessions` (every session, decision 4B); then `CreateSession` for the new session with the new hash, in the same transaction (its `FOR SHARE` read comes after the transaction's own row lock, so it can't deadlock); after the commit, `Sessions.MarkDeleted` turns the ended sessions' cache entries into "deleted" markers. `TestCreateSessionWaitsForChangeUserPassword` checks the queries' semantics in that order; **`TestPasswordChangeOrderStopsARacingLogin` pins the order on the service itself** (found in review, 2026-11-28: moving the delete first in the service passed every test): a racing login runs right after the transaction's first statement and must end up with no session. **Before any hashing, the change-attempt limit** (`RATE_LIMIT_PASSWORD_CHANGE`, decided 2026-11-28, after review; **20 per user an hour since 2026-11-30**, the final limits): each attempt costs two argon2 hashes (three with the retry), and the current-password lockout, which a right password resets, didn't bound successful changes (40 in a row were reproduced). **Two counters, two jobs:** the current-password lockout (`password_check`, 5 wrong per 15 minutes) stops guessing; the change-attempt limit counts every attempt that ran argon2, right or wrong, to protect the hashing slots. **It is a lockout count, not a token bucket** (decided 2026-11-29, after review): a bucket can't give a token back, so `server_busy` used up an attempt with nothing hashed. `Attempt` counts it; it is refunded **only when no argon2 ran**: hashing busy at the first hash, the check already locked, a store or database error before the check, the request cancelled before any work (the refund runs under `context.WithoutCancel`). Once the current password has been compared, the attempt counts, whatever fails next (the new hash busy, a database error, a conflict): refunding those let an attacker who overloads the hashing make his own attempts nearly free (at a 5% chance of a slot, ~20 hashes per counted attempt). The cost, accepted: a fan unlucky after the check loses one attempt. **Nothing resets it**, not a success, not logout-all. **Store errors fail closed** (500), for both counters, like login's lockout: the fallbacks already answer from memory while `redis-limits` is down, so only a bug gets past them. **Each counter has a memory table of its own**, a ceiling table (`ratelimit.NewMemoryCeiling`: a count at its limit is never evicted), so a flood of logins can't push either out (the current-password lockout sat in the login lockout's table until 2026-11-29); in `redis-limits` they share the lockout store, each with its own fallback. **The user in the response is read inside the transaction**, after the update holds the row lock (2026-11-29, after review: the account read before the hashing missed a name change another tab committed meanwhile). **Accepted (2026-11-30):** the new password is checked against the names validation read, so a name another tab changes in between isn't checked against it; the rule only keeps passwords from containing the fan's own names, and the fan made both changes. **A commit whose result is unknown** (the connection lost during `COMMIT`) may have committed, so the sessions `deleteUser` listed are always marked deleted in the cache (decided 2026-11-30); when the transaction surely rolled back (an error, or the request cancelled, between the delete and the commit), those sessions, every device of the fan's, look logged out for up to the marker's 5 minutes: accepted, the window is milliseconds and an error there is rare. **If `ChangeUserPassword` changes 0 rows, the hash is read and the current password checked again, once** (decided 2026-11-28, after review): a login re-hashing the same password after a settings change changes the hash, not the password, so a match retries the transaction; no match is another device's change, and 403 `wrong_current_password` is then true; a second 0 is 409 `password_change_conflict`. **The retry's re-check is exempt from the current-password lockout** (decided 2026-11-30): it checks the same password, only after the first check succeeded, and runs at most once per attempt, so it can't be used to guess; counting it would charge a fan who typed the right password (its hash is covered by the change-attempt limit). **The current password is checked under a per-user lockout** (`password_check`, the login lockout's numbers, a memory table of its own; decided 2026-11-28, option 1A): whoever holds a fan's cookie could otherwise guess the password here, where login's lockouts count nothing. Counted before hashing, refunded when hashing is busy, reset by a right password, never by logout-all. Original text: That order is what makes `CreateSession`'s check sufficient: the update's row lock makes a racing login wait and find the new hash, and the delete, running after it, sees every session committed before. **Deleting first, or REPEATABLE READ** (whose delete would use a snapshot from before a racing login's session), **lets a session made with the old password survive**; the review reproduced both. (That test now exists: see above.)

## 3.6 Rate limiting in Redis

- **`ratelimit.Redis`** implements the existing `Limiter` interface (`Allow` / `Peek` / `Reset`) with the same token bucket, as **one Lua script** per call, so the read-refill-take is atomic even with several API servers. Keys `ratelimit:<rule>:v1:<key>` (the project's `feature:thing:version:id` layout), each expiring once its bucket would be full again (a full bucket and a missing key mean the same).
- **`ratelimit.Fallback`** wraps it (a decorator again): it calls Redis and, on any error (down, full, timeout), answers from the in-memory limiter and logs a warning. The middleware sees one `Limiter` and doesn't know which answered.
- **Login lockout: a fixed-window counter, not a token bucket** (agreed). A token bucket would *throttle* (one more guess every few minutes); the decision was a *fixed-time lockout*. So: each login for an email with an account counts one attempt on `ratelimit:login_fail:v1:<HMAC(email)>:<ip key>` (`INCR` and, at the first attempt, a 15-minute expiry, in one Lua script), **before** the password is checked (2026-11-24); an attempt that checked no password is refunded. At **5** that email + IP is locked until the key expires (429 `login_locked`, `Retry-After` = the time left); a locked one is refused by a read-only `Peek` before the account lookup, so a locked attacker costs no Postgres read and no CPU. Emails without an account are never counted (2026-11-27; 3.5 "Login order"). A **successful login deletes the key**.
- **Emails in keys are HMAC-SHA256 with a server secret (B5, decided 2026-11-22)**, never plain and never a bare SHA-256: emails are guessable, so anyone who could read the limits Redis (a backup, a leaked dump) could hash a list of addresses and match them against plain SHA-256 keys, learning who tried to log in. Without the secret, the keys reveal nothing. The email is normalized first (trimmed, lowercased), as it is for accounts, so `Fan@x.com` and `fan@x.com` share one counter. The secret is `RATE_LIMIT_KEY_SECRET` (see 3.7). Changing it resets the login counters: the email + IP lockouts (15 minutes) and the per-email challenge ceilings (24 hours). The old keys can't be found any more and stay in `redis-limits` until they expire, at most a day.

**New rules (agreed, all in config):**

| Rule | Key | Default |
|---|---|---|
| `RATE_LIMIT_USER` | user | `1200/1m` (twice the anonymous limit: logged-in fans are known). Also the per-user cap on Postgres session reads (rule `session_reads`, keyed by the user ID in the signed token, 3.4 D14) |
| `RATE_LIMIT_SIGNUP` | IP | `10/1h` |
| `RATE_LIMIT_LOGIN` | IP | `30/10m` (all attempts, success or not) |
| `RATE_LIMIT_PASSWORD_CHANGE` | user | `20/1h`: password change attempts that ran argon2, right or wrong (PATCH /me with `new_password`), each two argon2 hashes (three with the retry); counted after validation and before any hashing, a fixed window per user, refunded only when no argon2 ran, never reset (not by a success, not by logout-all) (2026-11-28; a lockout count since 2026-11-29; 20/1h since 2026-11-30) |
| `LOGIN_LOCKOUT_FAILURES`, `LOGIN_LOCKOUT_DURATION` | email + IP | `5`, `15m` |
| `LOGIN_CHALLENGE_FAILURES`, `LOGIN_CHALLENGE_WINDOW` | email | `100`, `24h`: past it, a login needs a challenge (3.5) |

## 3.7 Config keys (new)

| Key | Default | Notes |
|---|---|---|
| `SESSION_IDLE_TIMEOUT` | `168h` | must be **over 1h** (sliding happens at most once an hour, so a shorter idle timeout would never slide in time; the same rule as `auth.NewSessions`) and ≤ absolute |
| `SESSION_ABSOLUTE_TIMEOUT` | `720h` | |
| `SESSION_CLEANUP_INTERVAL` | `1h` | the worker only: how often expired sessions are deleted (build step 8, decided 2026-11-30, option 5B); between `1m` (each run's deadline is one interval) and `24h` |
| `RATE_LIMIT_REDIS_URL` | empty | empty = the in-memory limiter only; validated like `REDIS_URL`, never logged. Must be another Redis server than `REDIS_URL`: config refuses the same address, and at startup the API compares both servers' `run_id` (`INFO server`) and refuses to start when they match, which catches two names for one server (`localhost` and `127.0.0.1`, an alias); if either doesn't answer then, it logs a warning and starts (decided 2026-11-26, after review) |
| `RATE_LIMIT_USER`, `RATE_LIMIT_SIGNUP`, `RATE_LIMIT_LOGIN` | see 3.6 | `LIMIT/PERIOD` |
| `SESSION_TOKEN_SECRET` | empty | signs session tokens (3.4 D1): at least 32 random bytes, base64. **Required in production**, never logged; elsewhere empty = a random one at startup. Changing it logs every fan out. (`RATE_LIMIT_SESSION_FAILURES` was removed 2026-11-26.) |
| `LOGIN_LOCKOUT_FAILURES`, `LOGIN_LOCKOUT_DURATION` | `5`, `15m` | |
| `LOGIN_CHALLENGE_FAILURES`, `LOGIN_CHALLENGE_WINDOW` | `100`, `24h` | the per-email challenge ceiling (3.5); the window is at least 1s |
| `RATE_LIMIT_KEY_SECRET` | empty | the HMAC key for emails in rate limit keys (B5): at least 32 random bytes, base64. **Required when `RATE_LIMIT_REDIS_URL` is set**, never logged. Without the limits Redis, an empty one is replaced by a random secret at startup: in-memory keys never leave the process, so nothing has to match across restarts. (agreed 2026-11-22) Changing it resets the login lockouts and challenge ceilings; the old keys expire within a day. |
| `PASSWORD_HASH_CONCURRENCY` | number of CPUs | at most 4 per CPU (decided 2026-11-26, after review): each hash holds 19 MiB, so a typo like 1000 would let a burst of logins take about 19 GB |
| `CORS_ALLOWED_ORIGINS` | (exists) | `.env.example` gets the dev frontend origin (agreed: `http://localhost:5173`, Vite's default) |

## 3.8 Code layout

```
docker-compose.yml               + redis-limits (noeviction, 512mb, AOF everysec, volume)
db/migrations/<new>_sessions.sql
db/queries/auth.sql              users and sessions queries (sqlc)
internal/auth/                   new feature package (as built, 2026-12-01):
  handler.go                     signup, login, logout, logout-all, /me; the session cookie
  service.go                     Service: signup, login (lockout, challenge ceiling), logout(-all)
  me.go                          GET/PATCH /me: names, the password change and its two counters
  repository.go                  Repository: users (one per package, on the pool or a transaction)
  rules.go                       signup rules, the embedded blocklist (common_passwords.txt)
  password.go                    argon2id + semaphore
  challenge.go                   ChallengeVerifier's dev fake (production needs Turnstile)
  session.go                     the session store (Sessions): signed tokens, Postgres
  session_cache.go               the Redis cache in front (a decorator, like CachedStore)
  session_reads.go               SessionReadLimit: each user's Postgres session reads capped
  middleware.go                  LoadSession, RequireUser
  throttled_log.go               lookup failures logged once per 10 s
  cleaner.go                     the expired-session cleanup (SessionCleaner, build step 8)
internal/platform/ratelimit/     + redis.go (Lua token bucket), fallback.go, breaker.go (the
                                 shared outage logic), lockout.go + lockout_redis.go
internal/platform/httpx/         + origin.go (CheckOrigin), ClientLimit (per user or per IP)
internal/platform/reqctx/        + WithUserSlot / WithUserID / UserID
cmd/api/main.go                  wire auth, the limits Redis, the new middlewares
cmd/worker/main.go               + the session-cleanup job, every SESSION_CLEANUP_INTERVAL (1h)
postman/…/Auth/                  signup, login (saves the token), me, patch me, logout, logout-all, origin refused, lockout
```

## 3.9 Build order

Each step is small, tested, and walked through before the next:

1. **Redis rate limiting:** the `redis-limits` container, config, `ratelimit.Redis` (Lua), `Fallback`; tests against a real Redis and with Redis down; wired into `main` (behaviour for fans unchanged). ✓ (The lockout counter moved to step 5, which uses it.)
2. **Schema:** the `sessions` migration and the sqlc queries for users and sessions. ✓
3. **Passwords:** argon2id hashing, checking, re-hash detection, the semaphore; tests. ✓ (`auth.PasswordHasher`: `Hash`, `Check` → ok + needsRehash, `CheckNoAccount`, `ErrHasherBusy`. Checked against hashes from the reference C implementation. Measured on the dev laptop (i7-1255U, 12 CPUs), one check alone takes **20–35 ms** (it varies with the power plan and heat: 21–26 ms in our runs, 34 ms in the review's) and 19 MiB. With the default limit of 12 at once, memory stays under about 230 MiB; throughput is at most roughly 350–550 checks a second, and less in practice, since 12 hashes at once don't each run at one hash's speed on a laptop chip. Measure on the real server before relying on a number.)
4. **Session store:** create, look up (Redis then Postgres), slide, delete one, delete all, delete all others; tests including Redis down. ✓ (`auth.Sessions` on `auth.Repository` (the package's one repository; the users queries join it in step 5), with `cachedSessionStore` in front when Redis is configured; wire it in `main` with the nil-interface pattern of `cachePinger`: pass a nil `SessionCache`, never a nil `*cache.Redis`. Decided 2026-11-23: sessions are cached in **the cache Redis** (pure cache, Postgres is the truth); a **failed slide lets the request through** with the session as it is; a logout whose **cache update (the "deleted" marker) fails still succeeds** (logged; a cached entry left behind expires within 5 minutes). Malformed tokens are refused before any lookup; unknown tokens are never cached (since 2026-11-26 "no session" is cached, 3.4 D1); cache entries that aren't a complete session count as unreadable (fall back to Postgres); times are UTC to the microsecond, like Postgres. After review: the lookup has its own **2 s** deadline and the markers **200 ms** (log out everywhere writes them in one `SetMany`, whose own limit is the worker's 2 s); the slide has its own **500 ms** deadline (a database outage must not make cached requests wait for the 5 s connect timeout); cache writes after a delete run with `context.WithoutCancel`, so a fan closing the tab right after logout doesn't leave the session cached; deletes leave a "deleted" marker and fills use SET NX (the refill race, see 3.3); an unreadable entry is removed before Postgres is read, so the fill can replace it; `DeleteOtherSessions` takes the token's hash, never the token. `cache.Redis` gained `Delete` and `SetNX`, and **none of its errors contains a key** (a session key holds the token's hash, and these errors are logged).)
5. **Signup, login, logout, logout-all:** handlers, service, the lockout counter (fixed window, HMAC'd email key, `RATE_LIMIT_KEY_SECRET`) and limits; the first Postman requests, including the `Secure`-cookie-over-localhost check. ✓ Decided 2026-11-24 while planning it:
   - **Blocklist:** the NCSC's 100,000 most-used passwords (from SecLists, MIT), kept only from 15 to 128 characters (HTML entities in the source decoded first): 327 entries, embedded (`internal/auth/common_passwords.txt`, whose header records the source and the filter).
   - **Own words:** a password may not *contain* the email, its local part, the first or last name (each only if 4+ characters) or "ticketsmaster", ignoring case. Lengths are counted in Unicode characters after NFKC.
   - **The failure that reaches the limit already answers 429 `login_locked`** (the 5th, by default). Failures count for **every email typed**, with or without an account, so the lockout reveals nothing either. (**Changed 2026-11-27, after review:** only emails with an account are counted, so made-up emails can't fill the lockout's store; see "Login order" in 3.5.)
   - **The cookie lives until the session's absolute limit** (`Max-Age`); a login (or signup) from a browser that already has a session **ends that old session**.
   - **Logout-all finds the session itself** until step 6 moves it behind `RequireUser`.
   - **`CheckOrigin` and JSON-only (415) moved into this step** from step 6, so no commit on `main` has state-changing endpoints without CSRF protection.
   - Lockout keys: `ratelimit:login_fail:v1:<HMAC(email)>:<ip key>` in the limits Redis, a fixed-window counter in one Lua script (`ratelimit.RedisLockout`), with `MemoryLockout` and `LockoutFallback` like the limiter; `Fallback`'s outage logic moved into a shared `breaker`.
   - **After review (2026-11-24):**
     - The lockout **counts attempts before the password check** (`Attempt`, `Refund`, `Reset`; `Locked` and `Fail` are gone), see "Login order" in 3.5. A right password logs in on any allowed attempt, the 5th included.
     - **Passwords are capped at 4 KiB** as sent, before NFKC (3.1); the own-words check is case-folded.
     - **Signup creates the account and its session in one transaction** (`Repository.inTx`; `database.WithTx` takes any `Beginner`, so it also runs inside a test's transaction, as a savepoint): a failed session no longer leaves an account behind that answers 409 on the retry.
     - **The service normalizes the email itself** too, so the account and the lockout key never depend on the caller.
     - `LOGIN_LOCKOUT_DURATION` (and any `LockoutRule`) must be **at least 1 s**: Redis counts in whole milliseconds, and `PEXPIRE 0` would delete the key, silently switching the lockout off.
     - `LockoutFallback.Reset` reports both stores' errors; two broken blocklist entries (HTML entities) were removed.
6. **Middleware:** LoadSession, RequireUser, ByClient (CheckOrigin is done, in step 5); CORS `AllowCredentials`. ✓ Decisions D1–D14 are in 3.4. Built: `auth.Middleware` (`LoadSession`, `RequireUser`), `httpx.ClientLimit` (replaces "ByClient": one middleware picks the rule and the key), the user slot in `reqctx` and `user_id` on every log line, `RATE_LIMIT_USER`, signed session tokens (`SESSION_TOKEN_SECRET`; the failed-lookup limit was built, then removed after review, D1), CORS credentials on and `Authorization` off, logout-all behind `RequireUser`, private caching for responses that set a cookie (D13), throttled outage warnings, `LoadSession` never setting a cookie (D3, revised after review), and the cap on Postgres session reads (D14), per user since the second review, with tokens in format v2 carrying the user ID and the absolute expiry (D1). Postman: a public page with the session is limited at 1200, without one at 600; a made-up 86-character cookie is served as anonymous with no `Set-Cookie`; logout-all with an ended session answers 401 with no `Set-Cookie`.
7. **`GET /me`, `PATCH /me`**, with the password change ending the sessions. ✓ (2026-11-28; `internal/auth/me.go`.) Decided before building: (1A) a per-user lockout on wrong current passwords; (2) **no email change** until email verification exists (`email_change_unavailable`); (3A) moot without email change; (4B) a password change ends every session, this one included, and sends a new cookie; (5A) an empty `PATCH` is 400 `nothing_to_change`; (6A) the same password is 400 `same_password`. Small calls: the 5th wrong current password already answers 429 `password_check_locked`, like login; `ChangeUserPassword` (new query) writes only over the checked hash; the new password's own-words check uses the names the account will have.
8. **Worker:** the hourly expired-session cleanup. ✓ (built 2026-11-30) `auth.SessionCleaner.DeleteExpired` calls `DeleteExpiredSessions` in batches of **1,000** (option 1A), with **no pause** between them (2A), **until a batch deletes none** (after review: a batch skips rows a sliding session holds locked, so a short one doesn't mean the backlog is gone); the cutoff is read once per run, so every session expired at the start of the run goes, and sessions expiring during it wait for the next run, so a run always ends. **Each batch walks `sessions_expires_at_idx`** (`ORDER BY expires_at` before the `LIMIT`, after review). **Before the fix**, picking a batch wasn't bounded by its size: the review measured 1M rows, 31 ms for the first batch and 100 ms by the fifth (a bitmap heap scan over every expired row in its run; a sequential scan in ours, on 300k rows, 50k expired: the plan depends on the data, and neither stops at the batch). **After the fix**, measured on the same 300k rows: an index scan picks the batch and the primary key deletes it, about 5 ms a batch. **A huge backlog during a long transaction** (accepted, documented 2026-12-01): deleted rows stay in the index until vacuum removes them, and vacuum can't while a long transaction is open anywhere, so each batch walks past the earlier batches' leftovers (the review measured 600k expired rows: 23 ms for the first batch, about 1.1 s by the 500th, 520 s in all); a backlog that size needs a long worker outage, and the run's deadline bounds it. **Clocks:** the worker judges "expired" by its own clock and the API by its own, so every server keeps its clock synced (NTP); a worker clock running ahead would delete sessions early. Expired sessions are deleted **as soon as they have expired**, no grace period (3A): they answer the same 401 as no session. **No cap per run** (6A): the job's deadline of one interval bounds it. The worker's `session-cleanup` job runs every **`SESSION_CLEANUP_INTERVAL`** (default `1h`, between `1m` and `24h`; 5B), with or without Redis (Postgres only; cached sessions expire on their own). **Logging (4A, plus a rule):** one Info line per run that deleted something (count, batches, duration, whether it finished), nothing on an empty run; **errors are always logged**, at ERROR by `jobs.RunEvery`, and the error says how many sessions were deleted before it; a batch whose error is the cancellation itself (`errors.Is(err, ctx.Err())`) says "stopped"; any other error says "failed", even near the deadline, so a dropped connection never looks like a normal stop (after review, 2026-12-01). A run stopped by the shutdown is logged at Info: expected. **The count can run low**: a batch cut off by the deadline may still have been committed by the server, so the logged count can be up to one batch (1,000) short; harmless. The Info lines of both worker jobs carry `job=` (after review). **The job starts last** in the worker, after every setup step that can fail (after review: a job runs at once, so a later failure would have closed the pool under a running DELETE). Whether the job is alive at all is for a metric later, or `RunEvery`'s own "job started" line. Tests: `TestSessionCleaner*` (expired deleted in batches, valid and later ones kept, the exact expiry, an empty run, a short batch going on, the cutoff read once, cancelled before and during a batch, a real failure near the deadline, a database error; scoped to their own rows: their sessions expire in 1990, before any other test's), `TestDeleteExpiredSessionsSparesASessionExtendedMeanwhile` requires the cleanup to finish while the slide holds the row's lock (it fails without `SKIP LOCKED`), `TestCleanSessionsLogging` in `cmd/worker` (the Info line only when something was deleted, `finished`, `job=`); the query's own race tests are in `internal/db`.
9. **Docs and CLAUDE.md**, the full Postman run. ✓ (2026-12-01) The full Postman run on a fresh seed: 51 requests, 270 assertions, 0 failures, no ERROR in the API's log. 3.8 lists the files as built. The two review findings left from build step 7 are closed: `TestPasswordChangeWhenMarkingDeletedFails` (the cache refusing the markers: the change is made, the failure logged at WARN, and a cached copy of an old session still answers until its entry expires, the accepted risk) and `TestMeThroughTheRouter` (GET and PATCH /me through the whole router: 401, CheckOrigin's 403, a name change without a cookie, a password change with a new one ending the old); `TestProtectedRouteDuringASessionOutage` now also proves `/me` is behind `RequireUser` (503: the handler alone would answer 401). **Step 3 is complete.**

Estimate: about 3 to 3½ days.

# Step 4 design: holds (agreed 2026-12-03)

Decisions agreed with the owner on 2026-12-03 (numbered as they were asked: 1 hold length, 2 `ticket_limit`, 3 one hold per event, 4 conflicts, 5 `PATCH`, 6 `all_held`, 7 presale codes, 8 expiry, 9 limits), then the full plan, agreed before building. Items marked *(Claude's call)* were proposed by Claude and accepted.

## 4.1 Rules

- **One active hold per fan per event** (3A). A second `POST /holds` for that event returns **409 `hold_exists`** with the existing `hold_id`, whatever seats it asks for (the same seats are a double click or a retry; different ones mean the app offers "change seats", `PATCH`). Nothing is released automatically. One hold can contain several seats, not necessarily adjacent, up to `ticket_limit`; holds for different events are independent.
- **`ticket_limit` counts the tickets the fan owns for the event plus the hold** (2A): otherwise a fan buys 4, then holds and buys 4 more.
- **409 lists the `ticket_ids` that are no longer available** (4A).
- **`PATCH /holds/{hold_id}` is built in step 4** (5): add and/or remove tickets on the same hold, **all-or-nothing** (claim the new tickets first, release the old ones only if that worked; if any new ticket is taken, the fan keeps the original seats). The timer is never reset. It respects `ticket_limit`, and it is the "change seats" path after 409 `hold_exists`.
- **Wrong presale codes** (7A): a lockout per user and event, 5 wrong codes per 15 minutes (the login lockout's numbers, like `password_check`), compared in constant time.
- **`all_held`** (6): while an event has held tickets but no available ones, `sale_status: "all_held"` instead of `sold_out`.
- **The seat-status cache is for showing seats only.** It may only ever say "held" (a fast early "seat taken"); it never decides that a seat is free. **Every claim is decided in Postgres.** The early reject from the cache is deferred to Phase 2, with the load tests.

## 4.2 Hold length and rush (1)

- Normal holds: **`HOLD_DURATION`** = 10m. Rush holds: **`HOLD_DURATION_RUSH`** = 5m (must be shorter).
- **Rush = `rush:<event>` exists in the cache Redis, OR a sale window of the held tickets opened less than `HOLD_RUSH_PERIOD` (1h) ago**, so an evicted flag, or no Redis at all, never costs the first hour of a sale.
- **Demand sets the flag:** every `POST /holds` does `INCR holds_rate:<event>:<minute>` (expiring after 2 minutes) in the cache Redis; at ≥ **`HOLD_RUSH_RATE`** (100/min), it sets `rush:<event>` for 30 minutes, refreshed while still busy, so it doesn't flip back and forth. A Redis failure is logged and the time rule still applies. The cache Redis evicts keys (`allkeys-lfu`); an evicted counter or flag only means normal-length holds after the first hour. Accepted.
- **A hold's length is fixed in Postgres at creation** (`expires_at`); Redis is asked only when a new hold is created, and switching modes never shortens an existing hold.
- **The event response exposes `rush` and `hold_duration_seconds`** (same rule), for the frontend's timer and the Phase 4 waiting room. `catalog` gets the rule through a small interface wired in `main`; it never imports `checkout`.
- `HOLD_RUSH_RATE` and the rush length are tuned with k6 in Phase 2. Step 6 adds an organizer "high demand" flag that forces rush from the first minute.

## 4.3 Database

- **Migration `holds_ended_at`:** `ended_at timestamptz`, set **once** when a hold ends (`expired`, `released`, or `converted` when paid in step 5) and never changed afterwards (every query that ends a hold does so only while it is still `active`); **`CHECK ((hold_status = 'active') = (ended_at IS NULL))`**, so Postgres enforces it *(Claude's call)*; existing ended holds get `ended_at = updated_at` *(Claude's call)*; **index `(user_id, event_id, ended_at)`** for the anti-spinning count. The owner runs `goose up`.
- **Queries** in `db/queries/checkout.sql`: lock the fan's active hold for an event (`FOR UPDATE`); lock a hold by ID; create a hold; end a hold (only while `active`; status + `ended_at`); lock the tickets to claim (`... AND ticket_status = 'available' ORDER BY ticket_id FOR UPDATE`); claim (`UPDATE ... SET held, hold_id, held_price = the release's price ... AND ticket_status = 'available' RETURNING ticket_id`); free a hold's tickets, or some of them, locked in ID order; the requested tickets with event, release and section; the windows open now with their presale codes; the `ticket_limit` count (owned + in the active hold); the anti-spinning count (ended `expired`/`released` in the last hour, and the oldest `ended_at`); the worker's expired holds and `min(expires_at)`.
- **Every hold time uses Postgres's clock** *(Claude's call, extended by the owner)*: `expires_at = now() + duration` in SQL, and **every expiry check** (the worker, `GET`'s 410, `PATCH`'s past-`expires_at` check, payment in step 5) compares with Postgres's `now()`, never Go's clock.

## 4.4 Concurrency (all in Postgres transactions)

1. **Two fans, one seat:** the claim is one conditional update; fewer rows than requested → roll back (all-or-nothing).
2. **Changes to one hold run one at a time:** `PATCH`, `DELETE`, the worker and payments lock the hold row first (`SELECT ... FOR UPDATE`). Two `POST`s for the same fan and event: the unique active-hold index lets one succeed; the other gets 409 `hold_exists`.
3. **`PATCH` vs expiry:** after locking the hold, `PATCH` checks its status and `expires_at` (Postgres's clock); if expired, it expires it there (frees its tickets) and answers 410. The worker likewise locks and re-checks.
4. **Swap:** one transaction, claim the new tickets first, free the old ones second; the hold's row lock protects the old ones meanwhile.
5. **Deadlocks:** one lock order everywhere (`POST`, `PATCH`, `DELETE`, the worker, payments in step 5): **the hold row first, then tickets sorted by ID** (locked `ORDER BY ticket_id` before updating). If Postgres still reports a deadlock (`40P01`), the transaction is retried once.
6. **The fan's stale hold is expired in its own short transaction** (lock the hold, end it, free its tickets in ID order, commit) **before the claim transaction** (decided 2026-12-03, option A): freeing tickets inside the claim transaction would make them claimable mid-transaction and break the lock order (a fan claiming seats 3 and 5 could hold 3 and wait for 5 while this transaction, freeing 5, waits for 3). Between the two, another fan may take the freed seats: fair, the hold had expired.

## 4.5 Endpoints (`internal/checkout`: handler, service, repository)

All require login and an allowed Origin; JSON. Lock order as in 4.4.

**`POST /api/v1/holds`**, body `event_id`, `ticket_ids` (1 to `ticket_limit`, no duplicates), optional `presale_code`:

1. Rate limit: `RATE_LIMIT_HOLDS` (20/1m per user), the `holds` bucket shared with `PATCH` *(Claude's call)* → 429 `rate_limited`.
2. The event is published and every ticket belongs to it → else 404 / 400.
3. **The fan's stale hold** (active but past `expires_at` by Postgres's clock) **is expired first**, in its own transaction (4.4.6), **before the anti-spinning check, so the count includes it**.
4. **Anti-spinning:** 5 or more holds for this event ended `expired` or `released` within the last hour (`HOLD_SPIN_LIMIT` 5/1h *(Claude's call: a setting)*, counted by `ended_at`; paid holds never count) → **429 `hold_limit`**, `Retry-After` = the oldest counted `ended_at` + 1h.
5. Each ticket's release has a window open now → else 409 `not_on_sale`. If only presale windows are open, the code must match one (constant time): locked → 429 `presale_code_locked`; missing → 403 `presale_code_required`; wrong → 403 `wrong_presale_code`, counted. A code sent while a public window is open is ignored, not counted *(Claude's call)*.
6. Tickets owned + requested ≤ `ticket_limit` → else 409 `ticket_limit_exceeded`.
7. The hold length (4.2), then the rush counter.
8. **The claim transaction:** insert the hold (a racing second hold → 409 `hold_exists`, with the existing `hold_id`), lock the tickets in ID order, claim them; any taken → **409 `tickets_unavailable`** with `unavailable_ticket_ids`. A deadlock retries once.
9. After the commit: clear the touched sections' cached seat statuses.
10. **201**: `hold_id`, `event_id`, `status`, `expires_at`, `rush`, the tickets with `held_price` (cents), `currency`, the total.

**`GET /api/v1/holds/{hold_id}`:** 200 while active and not past `expires_at` (Postgres's clock); not the fan's, or missing → 404; ended, or past `expires_at` before the worker caught it → **410** `hold_expired` / `hold_released` / `hold_converted` *(Claude's call)*.

**`PATCH /api/v1/holds/{hold_id}`**, body `add_ticket_ids`, `remove_ticket_ids`, optional `presale_code` (at least one list non-empty; no ticket in both): rate limit (shared bucket); lock the hold (not the fan's → 404; ended → 410; past `expires_at` → expire it there, 410); added tickets checked like `POST` (window, presale code with the same lockout, `ticket_limit` counting owned + the hold after the change); removed tickets must be in the hold → else 400; a change leaving the hold empty → **400 `hold_would_be_empty`** (release is `DELETE`) *(Claude's call)*; claim the added first (409 with the list on failure, hold unchanged), then free the removed; the timer is not reset; a deadlock retries once; clear the cache; 200 with the hold.

**`DELETE /api/v1/holds/{hold_id}`:** lock the hold (not the fan's → 404); if active: `released` + `ended_at`, free its tickets in ID order (counts toward anti-spinning); clear the cache; **204**. An already-ended hold also answers 204, so repeating is safe *(Claude's call)*.

## 4.6 `all_held` in the catalog

The stock query also counts **held** tickets per release. Where `saleStatus` says "nothing available", it answers `all_held` if a release that is for sale still has held tickets, else `sold_out`. A DB test checks SQL and Go agree, like the existing ones.

## 4.7 Cache

After every hold, change, release and expiry (the worker's too), after the commit, the `catalog:section-tickets:...` entry of each touched section is deleted *(Claude's call)*. The cache is never asked whether a seat is free (4.1).

## 4.8 The expiry worker: wake at the next expiry

Built now (decided 2026-12-03), Postgres only (no Redis in expiry; the cache Redis is only used to clear seat statuses, when set):

- **Loop:** expire every active hold past `expires_at` (each in its own transaction: lock, re-check active and past `expires_at` by Postgres's clock, mark `expired` + `ended_at`, free its tickets in ID order, commit, clear its sections' cache); then read **`min(expires_at)` of active holds** (Postgres's clock: the wait is `min(expires_at) - now()` computed in SQL) and **sleep until then, at least ~1 s and at most 30 s**. The 30 s cap covers holds created during the sleep that expire sooner.
- A small runner in `platform/jobs` for a job that decides its own next wait, with `RunEvery`'s guarantees (no overlap, a deadline per run, panics recovered, the run cancelled on shutdown).
- Logging as the session cleanup: one Info line when it expired something, errors always at ERROR.
- **Tests:** a hold created during the sleep with an earlier expiry is still expired within 30 s; a normal expiry is handled within ~1-2 s.

## 4.9 Config (new keys)

| Key | Default | For |
|---|---|---|
| `HOLD_DURATION` | `10m` | normal holds |
| `HOLD_DURATION_RUSH` | `5m` | rush holds; must be shorter than `HOLD_DURATION` |
| `HOLD_RUSH_RATE` | `100` | holds a minute for one event that turn rush on |
| `HOLD_RUSH_PERIOD` | `1h` | the time rule: a sale window opened this recently |
| `RATE_LIMIT_HOLDS` | `20/1m` | `POST` + `PATCH` per user |
| `HOLD_SPIN_LIMIT` | `5/1h` | holds per fan and event ended without a purchase |

The presale lockout uses the login lockout's numbers. API settings only: the worker reads none.

## 4.10 Tests

- **Races (real Postgres):** two fans, one seat → exactly one wins; two `POST`s from one fan → one 201, one 409; concurrent `PATCH`es can't exceed `ticket_limit`; `PATCH` vs expiry → no ticket attached to an expired hold; a failed swap → the old seats were never free; concurrent overlapping multi-seat claims all finish (no deadlock, the retry included).
- **Rules:** every check and error code; the presale lockout; anti-spinning by `ended_at` (the stale hold counted, paid holds not); rush (flag, time fallback, Redis down) and the length fixed at creation; `all_held` vs `sold_out`; cache clearing; the worker (expires, re-checks, its wake-up timing). Config defaults and bounds. Postman: a Holds folder. Mutation checks on the races and limits.

## 4.11 Build order (paused after each for review)

1. **Migration and queries**, with the DB race tests (two fans, one seat; the lock order). ✓ (2026-12-03) Migration `20261203120000_holds_ended_at` (applied by the owner); `db/queries/checkout.sql`, every query on Postgres's clock, claims and frees as one statement each (a `MATERIALIZED` CTE locks the tickets `ORDER BY ticket_id` before the update). Tests in `internal/db/checkout_queries_test.go`: each query's rules, and the races: two fans one seat (the second waits for the lock, then gets nothing), ten fans at once (exactly one wins), two holds from one fan (unique violation on `holds_one_active_per_user_event_idx`), overlapping multi-seat claims in mixed orders over 15 rounds (no deadlock). Mutations caught: no availability check, `EndHold` ending twice, paid holds counted, another fan's hold locked, tickets locked in random order ("deadlock detected"), and the `ORDER BY` removed (after review: the deadlock test forces two plans, half the claims scanning the index in ID order and half the table, whose tickets it first stores out of ID order, because without the sort each claim locks in its plan's order; "deadlock detected" in round 2). Not caught, and why: removing only the CTE's `FOR UPDATE`, since the UPDATE then walks the sorted CTE and locks in that order anyway; the CTE's lock stays so the order doesn't depend on the UPDATE's join plan.
2. `POST`, `GET`, `DELETE /holds`, with the checks and the stale-hold transaction. ✓ (2026-12-03) `internal/checkout` (repository, service, handler), routes behind `RequireUser`, `HOLD_DURATION` (10m, 1m to 1h). POST's checks in order: the event (missing or draft → 404 `event_not_found`; cancelled → 409 `not_on_sale`; postponed still sells, as in the catalog), more tickets than `ticket_limit` at all → 409 before any ticket lookup, every ticket in the event (400 `tickets_not_in_event`, listed), the stale hold expired in its own transaction (an active one → 409 `hold_exists` with `hold_id`), windows and presale codes (409 `not_on_sale` first, then 403 `presale_code_required` / `wrong_presale_code`; codes compared case-insensitively with surrounding spaces trimmed (both sides upper-cased; a code of only spaces counts as none), as SHA-256 hashes with `subtle.ConstantTimeCompare`, every code compared), owned + requested ≤ `ticket_limit`, then one transaction creates the hold and claims (409 `tickets_unavailable`, listed; a racing second hold → 409 `hold_exists` with the winner's `hold_id`). Every hold transaction retries once on `40P01`, with a warning. 201 with `Location`; the body is the hold: `hold_id`, `event_id`, `status`, `expires_at`, `currency`, `total`, and `tickets` shaped like the catalog's ticket list (`section`, `row`, `number`, `price` in cents as held, `release`). Tests (`internal/checkout`, real Postgres): each check and code, the stale hold expired and its seat retaken, a taken seat rolling everything back, GET's 404 and four 410s, DELETE (another fan's 404, released, repeated, past expiry → `expired`), the deadlock retry (once, never twice), two POSTs from one fan at once (one hold, one 409 naming it, 5 rounds), five fans racing for overlapping seats (each seat in at most one hold, all or nothing, 10 rounds), the handler's shape checks and JSON; the server test checks all three routes answer RequireUser's 503 in an outage. Mutations: 19 of 19 caught. A live run against the seed data matched. **Claude's calls, reviewed 2026-12-03:** accepted: the error body's `details`; the 400 for tickets outside the event; `maxTicketsPerRequest` 50 and `presale_code` at most 100 characters (shape only); postponed events sell; the 201 body is the hold itself (no `{"hold": ...}` wrapper, like the catalog); `rush` waits for build step 4; DELETE of an active hold past its expiry ends it as `expired`, not `released` (both count toward anti-spinning). Changed by the owner: presale codes are **case-insensitive** (trimmed, upper-cased on both sides, still constant time), not case-sensitive.
3. `PATCH /holds`.
4. Rush detection, the hold length, rush on the event response.
5. The expiry worker (wake at the next expiry) and cache clearing.
6. `all_held`.
7. The rate limit, anti-spinning, the presale lockout. **The anti-spinning check goes after the stale-hold expiry** (owner's reminder, 2026-12-03), so the stale hold just expired is counted.
8. Postman, docs, the full run.

# Decided: seat map and availability (2026-11-19)

1. Build the whole experience in Phase 1: layout, sections summary with filters, section detail, and the ticket list with filters, sort and cursor paging.
2. The layout returns the image, the sections **and every seat**. It is cached (decision 7).
3. Fans see a seat as available or not, never `held` or `sold`, so held and sold counts don't leak.
4. Seats whose sale isn't open are shown with a reason: `available`, `presale` (code needed), `not_yet_on_sale` (with `on_sale_at`), or `unavailable` (sold, held, held back, no ticket).
5. `quantity=N` means at least N buyable tickets in the section, anywhere in it (upgrade below).
6. Presale tickets are included in the summary and the list, marked as presale. The code is checked by `POST /holds`, not when browsing.
7. The layout is cached twice: HTTP caching (`Cache-Control: public` + `ETag`, `304 Not Modified`) and Redis on the server.
8. `sort=best` is the highest `seat_rating` first, then the lowest price, then `ticket_id`.
9. *(see Caching plan)*
10. *(see Caching plan)*
11. *(see Caching plan)*
12. `quantity` above the event's `ticket_limit` returns `400 quantity_above_limit`: a fan could never buy that many.
13. For the sections summary and the ticket list, the "buyable now" rule (ticket `available`, event not cancelled, a window of its release open now) runs **in SQL**, so Postgres filters, counts and pages without sending every ticket to Go. Section detail applies the same rule in Go (`seatStatus`); a database test checks the two agree on the same data, including at the exact moment a window opens or closes. In SQL the rule, the filters and `quantity` are **written twice**, in `ListSectionAvailability` and `ListBuyableTickets` (decided 2026-11-21, for now); a database test checks that the summary's numbers per section always equal what the list returns, for every filter combination and at window edges, so the copies can't drift unnoticed. A shared SQL function was tried and set aside: sqlc 1.29 can only type a function's columns if it returns the rows of a table or view, which needed an empty placeholder view. Migration `20261120230000` created that function and view and was already pushed, so it stays (committed migrations are frozen); `20261122120000` drops them.
14. Query parameters are **strict** on these endpoints: a bad value **or an unknown parameter name** returns `400 invalid_query`, with `fields` naming each problem. Each parameter may appear once.
15. A cancelled event answers `200` with nothing for sale: every section at 0, an empty ticket list. Drafts are `404 event_not_found`, as everywhere.

## Caching plan (agreed 2026-11-19)

Strategy: **cache-aside** (check Redis; on a miss read Postgres, store, return). Redis is a pure cache: `allkeys-lfu`, no persistence, `REDIS_MAXMEMORY`.

| Data | Changes when | Cache |
|---|---|---|
| Layout (sections, rows, seats) | an organizer edits the venue | ✓ built. Redis 24h + deleted on edit (step 6); HTTP `max-age` 1h + `ETag` |
| Releases (prices) + sale windows | an organizer edits the sale | ✓ when building section detail: cache the **raw** prices and window times, never a computed status. Each request compares the windows with `now`, so a window opening never makes the cache stale. Deleted on edit. |
| Ticket status (available / held / sold) | every hold, release, expiry, payment | ✓ built for **section detail only**: 60s, deleted after every status change (decision 9 below; the delete calls come with steps 4–5). The summary and the ticket list read statuses live in SQL. **Phase 2:** during an on-sale, statuses change so often that the key is deleted almost as soon as it's written; if k6 shows section detail is the bottleneck, add a **1–2 second micro-cache** on top, which keeps working under that load. |

A stale status can't cause a double sale: claiming is one conditional `UPDATE ... WHERE ticket_status = 'available'`. Staleness only costs a fan a "just taken" answer.

**Ticket statuses: cached for section detail, with invalidation (decided 2026-11-19, decision 9 = A). The cache part is built (`CachedStore`); the invalidation calls come with holds (step 4) and payments (step 5).**
- Section detail combines three cached pieces, so a hit runs no query: its own section of the layout, `catalog:layout-section:v1:{layout_id}:{section_id}` (24h; never the whole layout, which is megabytes for a stadium, reviewed 2026-11-20), `catalog:event-sales:v2:{event_id}` (status, ticket limit, raw prices and window times, 24h), and `catalog:section-tickets:v1:{event_id}:{section_id}` (each ticket's seat, release and status, **60s**).
- **Step 6 must delete keys on every organizer change** (decided 2026-11-20): editing a layout deletes `catalog:layout:…` **and** every `catalog:layout-section:…` of it; editing releases or windows, changing `ticket_limit`, **publishing** a draft and **cancelling** an event delete `catalog:event-sales:…`. Until then, all three endpoints read the event's draft status and `ticket_limit` from that 24h entry; only "cancelled" is also checked live, in the SQL of the summary and the list. So after a cancel, section detail can disagree with them for up to 24h. Display only: holds (step 4) check everything live. **A draft is never cached** (2026-11-20), so a published event is never stuck behind a cached "not found".
- **Step 6, consistent reads:** the event-sales entry is built from three queries (event, releases, windows) without a shared snapshot, so an organizer edit committing between them could produce a mix. Read them in one `REPEATABLE READ` transaction once organizer edits exist (`database.WithSnapshot` exists since 2026-11-26).
- **The event page is micro-cached (decided 2026-11-27, after review: option C, 1 second):** the event page is the busiest page of an on-sale, and one of its five queries counts every ticket of the event on each view. `catalog.EventMicroCache` keeps the **whole `EventData`** (not only the stock counts, so the page stays the one snapshot below) **in each server's memory for 1 second** (`EventMicroCacheTTL`): each server runs the five queries about once a second per event, however many fans load the page. Stock shown is at most a second old, fine for a page view (holding a ticket checks for real). When an entry is missing or expired, the first request loads it and every request for the same event arriving meanwhile waits for that same load (stampede protection, written by hand like `/readyz`'s: `x/sync/singleflight` would hand every waiter the first caller's cancellation); the load runs apart from the first request's cancellation, with its own 5 s limit, and each request stops waiting when its own context ends. **When the last waiting request has left, the load is cancelled**, and a request that has already ended starts none (found in review, 2026-11-27): otherwise requests for many events that disconnect at once would leave loads running, each holding one of the pool's 10 connections, unseen by the in-progress cap. **The second counts from when the load started**, not when it ended (found the same day), so the data is never more than a second old however slow the load. A load that runs past its own 5 s limit gives every waiting request **503 `timeout` with `Retry-After: 1`**, logged at WARN (decided 2026-11-27, after review; `apperr.Unavailable`): the load's deadline isn't the request's, so it would otherwise be taken for a failing dependency, a 500 at ERROR. Errors are never kept. At most 10 000 events are held; past that, expired entries are swept, and new ones are served without being kept. Expired entries are also swept **every minute** (`EventMicroCache.RunCleanup`, started by `main`; found in review 2026-11-27: before it, an event viewed once stayed in memory until the bound was reached). A load still running is never swept. Rejected: only the stock counts in memory (the stock would be a moment apart from the rest of the page), and the stock counts in Redis (a round trip per view, and stampedes across servers).
- **The event page reads one snapshot (built 2026-11-26, after review):** `Repository.EventData`'s five queries (event, performers, matches, release stock, windows) run in one read-only `REPEATABLE READ` transaction (`database.WithSnapshot`), so the page can't pair one moment's releases with another's stock. The cost: one pool connection is held for the five queries plus `BEGIN` and `COMMIT`. Release stock counts only tickets whose seat is in the event's layout, the condition the "buyable now" rule uses (decision 13), so the page and the buyable lists can't disagree; written in the query, like the rest of that rule, with a database test.
- **Invalidation is explicit, after commit:** every SQL statement in `checkout` that changes a ticket's status returns its `event_id` and `section_id` (`RETURNING`); after `WithTx` commits, the service calls an `Invalidate(event, sections)` interface declared in checkout and implemented by the catalog cache. Every status change goes through one helper, with a test per code path (hold, edit hold, cancel, expiry, payment).
- **Keys are deleted, never updated**, so concurrent changes can't leave an older value last.
- The 60s TTL caps the one known race (a reader stores what it read just before a writer's delete). Micro-caching (above) is added on top in Phase 2 for the hot on-sale case.
- Rejected: a trigger + `NOTIFY`, because Postgres serializes the commits of transactions that notify, which would slow the hold path.
- Only section detail is cached; the summary and the ticket list take filters, so they read Postgres.

**Cache warming (refresh-ahead), built (decisions 10 = A, 11 = A).** A job in `cmd/worker` (a separate process) runs every minute. It finds events on sale (published or postponed) with a sale window (public or presale) opening in the next 15 minutes, or opened in the last 5 (in case the worker was down), and reloads into Redis each event's sale setup (`event-sales`, small, every run) and each layout with all its sections, so they can't expire in the middle of an on-sale (event-sales added 2026-11-20). A layout is reloaded only when the worker's **marker** `catalog:layout-warm:v1-v1:{layout_id}` (its version is the layout's and the section's, so bumping either one retires old markers) is missing or has **less than 12h left** (decided 2026-11-20; marker decided 2026-11-22). The marker is written only by the worker, with the same 24h lifetime, and only **after** the layout and every section were all written (a separate call: the bulk write is a pipeline, not all-or-nothing, and a marker saved next to half the sections would stop warming for 12h), so it proves the worker wrote all of them; checking the layout key instead was wrong, because a fan's request caches the layout without its sections: otherwise a stadium would be re-read from Postgres every minute for the ~20 minutes a sale is in the warming window. A run where every refresh fails returns an error (logged at ERROR); on shutdown the run stops at once. Section tickets are not warmed: they live 60s and change with every hold. **Phase 3: narrow it to high-demand events** (trending data or a `high_demand` flag) instead of every event.

Phase 2 addition:
- **Stampede protection** (`golang.org/x/sync/singleflight`): when a hot key is missing, one request loads it and the others wait for its result, instead of all querying Postgres at once.
- **Redis time limits for large values** (reviewed 2026-11-20): every call a request waits for has a 200ms limit (dial, write and read together; `ContextTimeoutEnabled` makes go-redis apply it to the network reads and writes). The worker's bulk write (`SetMany`) gets 2s, since no fan waits on it (decided 2026-11-20). A multi-MB stadium layout read over a real network might not fit in 200ms, and then the cache would silently be skipped for exactly the biggest objects: **measure with k6** and raise the read limit for large values if needed.
- **Layout responses** (reviewed 2026-11-20, deferred): `GET /layouts/{id}` decodes the cached layout, re-encodes it and hashes it for the `ETag` on every request, even when it answers `304`. For a stadium that is megabytes of work per request. Keep the finished response body and its `ETag` (in memory or in Redis) so a request only copies bytes. Browsers keep the layout for 1h, so revalidations are rare until then.

# Deferred

- **Adjacent seats for `quantity`** (upgrade of decision 5): `quantity=N` finds N seats next to each other in one row (a gaps-and-islands query with window functions). It needs the schema to say which seats are really adjacent (aisles, numeric seat positions) first.
- Waiting room, after holds work
- Venue add-ons
- Tables for transfers, listings, reviews and gallery images: added in later migrations
