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
- **Request IDs:** every response has an `X-Request-ID` header. A valid incoming `X-Request-ID` (1–64 letters, digits, `-`, `_`, `.`) is kept; otherwise a UUID v7 is generated. The same ID is in every log line for that request.
- **Error body:** `{"error":{"code":"...","message":"...","fields":{...},"request_id":"..."}}`. `code` is stable and part of the contract; `fields` only appears for validation errors; `request_id` matches the `X-Request-ID` header.
- **Errors:**
  - Invalid or conflicting parameters → `400`
  - Not signed in → `401`
  - Someone else's resource, or a parent that doesn't exist → `404`
  - Wrong state for the action (e.g. accepting a cancelled transfer) → `409`
  - Expired hold → `410`
  - Rate limit or lockout → `429` with `Retry-After`
  - Request took longer than `REQUEST_TIMEOUT` (default 10s) → `503`, code `timeout`; safe to retry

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
| GET | `/api/v1/layouts/{layout_id}` | Seat map drawing: sections, rows, seats. Shared by every event using this layout, cached for a long time. | 1 |
| POST | `/api/v1/events/{event_id}/reviews` | Write a review: `rating`, `text`. Only ticket holders, after the event. Returns `201`. | 4 |

**Event page** (built ✓): `event_id`, `name`, `status`, `starts_at`, `ends_at`, `ticket_limit`, `layout_id`, `venue`, `category`, `subcategory`, `performers` (sorted by name; the schema has no headliner order), `matches` (both teams and times, for sports), `currency`, and calculated fields:
- `sale_status`, the first that applies: `cancelled`; `sold_out` (no ticket left in any release that has windows); `on_sale` (a public window is open, with tickets left); `presale` (only presale windows are open); `not_yet_on_sale` (a window opens later); `sales_ended` (tickets left, every window closed). Releases with no windows (held-back seats) never count.
- `on_sale_at`: the earliest **public** window start; `presale_at`: the earliest **presale** window start. Either is `null` if there is none.
- `min_price`, `max_price` (cents): over tickets still buyable, meaning available tickets in releases with a window open now or later. `null` if there are none.

Drafts return `404 event_not_found`, the same as a missing event. A non-positive or non-numeric ID returns `400 invalid_event_id`.

## Availability

| Method | Path | Purpose | Phase |
|---|---|---|---|
| GET | `/api/v1/events/{event_id}/sections?min_price=&max_price=&quantity=&release_type=` | Each section's available ticket count and price range | 1 |
| GET | `/api/v1/events/{event_id}/sections/{section_id}` | Every seat in the section with its ticket's ID, status, release and price | 1 |
| GET | `/api/v1/events/{event_id}/tickets?min_price=&max_price=&quantity=&release_type=&sort={price\|-price\|best}&limit=&cursor=` | List view of available tickets | 1 |

"Available" means status `available` **and** the ticket's release has a window open now.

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
- **Trending:** recomputes trending events and artists on a schedule and caches the results.
- **Refunds:** issues refunds when an event is cancelled, or when a payment succeeds after its hold already expired.

# Open decisions

- **Artists and teams:** created by organizers, or by a platform admin (`/admin/...`)?
- **Seats not on sale yet:** hidden from the seat map, or shown as unavailable with their on-sale time?
- **`quantity`:** any N free seats in a section, or N seats next to each other?
- **`/me` for orders and tickets:** keep as is, or move to `/me/orders` and `/me/tickets`?
- **Token refresh and password reset:** add `POST /auth/refresh` and the password reset pair.
- **Insurance and delivery method:** drop, or add later as order fields.

# Deferred

- Waiting room, after holds work
- Venue add-ons
- Tables for transfers, listings, reviews and gallery images: added in later migrations
