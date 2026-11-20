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
- **Error body:** `{"error":{"code":"...","message":"...","fields":{...},"request_id":"..."}}`. `code` is stable and part of the contract; `fields` only appears for validation errors; `request_id` matches the `X-Request-ID` header.
- **Errors:**
  - Invalid or conflicting parameters → `400`
  - Not signed in → `401`
  - Someone else's resource, or a parent that doesn't exist → `404`
  - Wrong state for the action (e.g. accepting a cancelled transfer) → `409`
  - Expired hold → `410`
  - Rate limit or lockout → `429` with `Retry-After`
  - Request took longer than `REQUEST_TIMEOUT` (default 10s) → `503`, code `timeout`; safe to retry
- **Health checks** (outside `/api/v1`): `/healthz` is liveness and checks nothing. `/readyz` returns `{"status":"ok","checks":{"database":"ok","redis":"ok"}}`; each check is `ok`, `down` or `disabled` (not configured). Only the database decides the status code (`503` when it is down): Redis is a cache, so a Redis outage shows `"redis":"down"` with `200`.

## Rate limits

Token bucket per key: a bucket holds `LIMIT` tokens and refills `LIMIT` every `PERIOD`; each counted request takes one. Keys are `rule:parts`; emails are hashed. IPv6 clients are keyed by their `/64`. The client IP comes from the connection, or from `X-Forwarded-For` read right to left only when the request comes from `TRUSTED_PROXIES`.

Limited responses: `429`, `Retry-After` in seconds, and error code `rate_limited` (per client or action) or `challenge_required` (whole server busy; the frontend will show a CAPTCHA, Phase 4). Per-client and per-action limits send `X-RateLimit-Limit`, `X-RateLimit-Remaining` and `X-RateLimit-Reset` (seconds until full) on every response; the global limit doesn't, so total capacity isn't advertised.

| Tier | Applies to | Key | Rule (env, default) | Status |
|---|---|---|---|---|
| 0 | `/healthz`, `/readyz`, payment webhook (signature-checked instead) | | exempt | ✓ health |
| 1 | Every request, all clients together | none | `RATE_LIMIT_GLOBAL` 1000/1s and `RATE_LIMIT_GLOBAL_CONCURRENCY` 500 in progress | ✓ |
| 2 | Every request, anonymous | IP (`/64`) | `RATE_LIMIT_ANONYMOUS` 600/1m | ✓ |
| 2 | Every request, logged in | user | `RATE_LIMIT_USER` | step 3 |
| 3 | Specific actions (below) | per action | one env variable each | with each feature |

Tier 3 rules are added and reviewed with their feature. Failures-only rules use `Peek` before the action, `Allow` on failure, `Reset` on success; all others count every attempt.

| Endpoint | Counts | Key | Phase |
|---|---|---|---|
| `POST /auth/signup` | attempts | IP | 1 (step 3) |
| `POST /auth/login`, `POST /organizer/auth/login` | attempts by IP; **failures** with a timed lockout (keying to decide: email + IP vs email) | IP; email + IP; email | 1 (step 3) |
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
| POST | `/api/v1/auth/login` | Returns tokens | 1 |
| POST | `/api/v1/auth/logout` | Ends the session on the server | 1 |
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

- **Artists and teams:** created by organizers, or by a platform admin (`/admin/...`)?
- **`/me` for orders and tickets:** keep as is, or move to `/me/orders` and `/me/tickets`?
- **Token refresh and password reset:** add `POST /auth/refresh` and the password reset pair.
- **Insurance and delivery method:** drop, or add later as order fields.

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
13. For the sections summary and the ticket list, the "buyable now" rule (ticket `available`, event not cancelled, a window of its release open now) runs **in SQL**, so Postgres filters, counts and pages without sending every ticket to Go. Section detail applies the same rule in Go (`seatStatus`); a database test checks the two agree on the same data, including at the exact moment a window opens or closes. In SQL the rule, the filters and `quantity` live in **one function, `buyable_tickets(...)`** (migration `20261120230000`, decided 2026-11-20), which both queries read from, so the map and the list can't drift apart. Postgres inlines it, so it costs nothing. Its row type is declared by an empty view, `buyable_ticket`, because sqlc 1.29 can only read the columns of a function returning the rows of a table or view (`RETURNS TABLE` comes out as `interface{}`).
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
- **Step 6, consistent reads:** the event-sales entry is built from three queries (event, releases, windows) without a shared snapshot, so an organizer edit committing between them could produce a mix. Read them in one `REPEATABLE READ` transaction once organizer edits exist.
- **Invalidation is explicit, after commit:** every SQL statement in `checkout` that changes a ticket's status returns its `event_id` and `section_id` (`RETURNING`); after `WithTx` commits, the service calls an `Invalidate(event, sections)` interface declared in checkout and implemented by the catalog cache. Every status change goes through one helper, with a test per code path (hold, edit hold, cancel, expiry, payment).
- **Keys are deleted, never updated**, so concurrent changes can't leave an older value last.
- The 60s TTL caps the one known race (a reader stores what it read just before a writer's delete). Micro-caching (above) is added on top in Phase 2 for the hot on-sale case.
- Rejected: a trigger + `NOTIFY`, because Postgres serializes the commits of transactions that notify, which would slow the hold path.
- Only section detail is cached; the summary and the ticket list take filters, so they read Postgres.

**Cache warming (refresh-ahead), built (decisions 10 = A, 11 = A).** A job in `cmd/worker` (a separate process) runs every minute. It finds events on sale (published or postponed) with a sale window (public or presale) opening in the next 15 minutes, or opened in the last 5 (in case the worker was down), and reloads into Redis each event's sale setup (`event-sales`, small, every run) and each layout with all its sections, so they can't expire in the middle of an on-sale (event-sales added 2026-11-20). A layout is reloaded only when its entry is missing or has **less than 12h left** (decided 2026-11-20): otherwise a stadium would be re-read from Postgres every minute for the ~20 minutes a sale is in the warming window. A run where every refresh fails returns an error (logged at ERROR); on shutdown the run stops at once. Section tickets are not warmed: they live 60s and change with every hold. **Phase 3: narrow it to high-demand events** (trending data or a `high_demand` flag) instead of every event.

Phase 2 addition:
- **Stampede protection** (`golang.org/x/sync/singleflight`): when a hot key is missing, one request loads it and the others wait for its result, instead of all querying Postgres at once.
- **Redis time limits for large values** (reviewed 2026-11-20): every call a request waits for has a 200ms limit (dial, write and read together; `ContextTimeoutEnabled` makes go-redis apply it to the network reads and writes). The worker's bulk write (`SetMany`) gets 2s, since no fan waits on it (decided 2026-11-20). A multi-MB stadium layout read over a real network might not fit in 200ms, and then the cache would silently be skipped for exactly the biggest objects: **measure with k6** and raise the read limit for large values if needed.
- **Layout responses** (reviewed 2026-11-20, deferred): `GET /layouts/{id}` decodes the cached layout, re-encodes it and hashes it for the `ETag` on every request, even when it answers `304`. For a stadium that is megabytes of work per request. Keep the finished response body and its `ETag` (in memory or in Redis) so a request only copies bytes. Browsers keep the layout for 1h, so revalidations are rare until then.

# Deferred

- **Adjacent seats for `quantity`** (upgrade of decision 5): `quantity=N` finds N seats next to each other in one row (a gaps-and-islands query with window functions). It needs the schema to say which seats are really adjacent (aisles, numeric seat positions) first.
- Waiting room, after holds work
- Venue add-ons
- Tables for transfers, listings, reviews and gallery images: added in later migrations
