# Open items

One running list of everything still open: review findings not fixed yet, deferred work, and open design decisions. Updated every review round, so nothing gets dropped. Design questions themselves are argued in `docs/api-design.md` ("Open decisions"); this list only tracks them.

Last updated: 2026-12-23 (step 6 build step 1: final nits, committed). Before that: 2026-12-22 (step 6 build step 1: its review fixes). Before that: 2026-12-22 (step 6 build step 1: members and organizer login). Before that: 2026-12-22 (step 6 design agreed). Before that: 2026-12-21 (step 5 build step 7: the payments rate limit, the Postman Payments folder, the README). Before that: 2026-12-21 (step 5 build step 6: orders and tickets, and its fixes). Before that: 2026-12-20 (step 5 build step 5: its final nits; build step 5 committed). Before that: 2026-12-18 (step 5 build step 5: its follow-up 2). Before that: 2026-12-17 (step 5 build step 5: refunds, the grace period, D9, and its fixes). Before that: 2026-12-16 (step 5: closing the webhook work of build step 4: the dead `Malformed` branch removed, `DB_MAX_CONNS`; the "Production hardening" section). Before that: 2026-12-16 (step 5: the webhook work of build step 4 closed; new section "Production hardening"). Before that: 2026-12-16 (step 5: the third webhook follow-up of build step 4, 6 items). Before that: 2026-12-16 (step 5: the second webhook follow-up of build step 4, 8 items). Before that: 2026-12-16 (step 5: the webhook follow-up of build step 4, 8 items). Before that: 2026-12-15 (step 5: build step 4's review, then its commit). Before that: 2026-12-15 (step 5: build step 4, the webhook and the conversion). Before that: 2026-12-15 (step 5: build step 3's last review, after its commit). Before that: 2026-12-15 (step 5: build step 3's polish round, then its commit). Before that: 2026-12-15 (step 5: build step 3's last round before its commit). Before that: 2026-12-15 (step 5: build step 3's final fixes). Before that: 2026-12-14 (step 5: build step 3, `POST /payments`, and its review). Before that: 2026-12-14 (step 5: build step 2, fakepay, and its two reviews). Before that: 2026-12-09 (step 4: build step 5 committed as `48ae4bc`, the cache Redis's breaker as `346a194`, the rest of its review as `9d0508c`, the second and third review rounds as `3bd3116`; build step 6, `all_held`, as `6df6c5c`, its reviews as `7ecff0f`, `91e2748` and `13b9d0d`; build step 7 and its review after it).

## Review findings, not fixed yet

| Item | Where | Notes |
|---|---|---|
| None (2026-12-01) | | Step 3's findings are all closed. |

## Deferred work

| Item | When | Notes |
|---|---|---|
| Build the Cloudflare Turnstile verifier | Before the first deploy | Production refuses to start without it (`loginChallenges` in `cmd/api`). |
| A per-IP limit in memory in front of `ClientLimit`; revisit the accepted cost of the global-limit order | Phase 2, with k6 | `docs/api-design.md` "Rate limits". |
| Measure `redis-limits`' real key rate and size it again | Phase 2, with k6 | Decision 8's ~215 MB assumed the global limit caps new keys at 1000/s; it runs after `ClientLimit`, so it doesn't (noted 2026-11-29). |
| Alert when `redis-limits` nears its `maxmemory` | Phase 2 | Sized at 512mb (decision 8). The running dev container keeps 256mb until `docker compose up -d` recreates it. |
| End-to-end test: `run()` refactor and a real-server test | Phase 2 | The owner writes the cases. |
| Step 4: holds and their expiry job | Done (2026-12-11) | The full plan, agreed 2026-12-03: `docs/api-design.md` "Step 4 design" (4.1-4.11). Build step 1 (migration, queries, race tests) ✓, build step 2 (`POST`, `GET`, `DELETE /holds`) ✓ (calls reviewed), build step 3 (`PATCH /holds`) ✓ after six review rounds, 2026-12-03 to 2026-12-05 (each listed in 4.11), build step 4 (rush) ✓ after three review rounds (2026-12-06 to 2026-12-08), build step 5 (the expiry worker and seat cache clearing) ✓ after three review rounds (2026-12-08 to 2026-12-09); build step 6 (`all_held`) ✓ after three reviews (2026-12-09 to 2026-12-10); build step 7 (the rate limit, anti-spinning, the presale lockout) ✓ after four reviews (2026-12-10 to 2026-12-11); build step 8 (Postman, docs, the full run: 80 requests, 417 assertions, 0 failures) ✓ 2026-12-11. Step 4 complete. |
| Step 5: payments | Done (2026-12-21) | The plan, agreed 2026-12-13: `docs/api-design.md` "Step 5 design" (5.0-5.8). Build step 1 (the sold-ticket tests, the migrations) ✓ (`91c0876`), build step 2 (`cmd/fakepay`) ✓ after two reviews (2026-12-14, `d76d8ce`, `cce9ecf`); build step 3 (`POST /payments`, `GET /payments/{id}`, D8) ✓ after four review rounds (`ca14e8d`, `843f820`, 2026-12-15); build step 4 (the webhook and the conversion, 5.5c; migration `20261215120000_payment_refund_due`) ✓ after its review (2026-12-15: calls 2 = (a) with `order_id`, 3 = (a), and 10 fixes) and its follow-up (2026-12-16: the webhook's pool only around applying an event, early refunds parked, migration `20261216120000_payment_event_outcome`) and its second and third follow-ups (2026-12-16: an early refund fails the pending payment and ends its hold; malformed signed events 2xx, stored ignored, linked to our payment when the reference is ours, a success without `paid_at` a refund owed; `WEBHOOK_MAX_CONCURRENT` 3, below the pool); build step 5 (refunds, the grace period and D9 in the hold worker, 5.5d; migration `20261217120000_payment_refunds`) built 2026-12-17, waiting for review; next: build step 6 (`internal/orders`). Build step 6 (`internal/orders`, 5.5e) built 2026-12-21, with its fixes; build step 7 (`RATE_LIMIT_PAYMENTS`, the Postman Payments folder, the README; 5.5f) built 2026-12-21, rehearsed on a throwaway database (112 requests, 555 assertions, 0 failures); step 5 closes after the full run on the dev database. |
| Step 6: the organizer side | In progress | The plan, agreed 2026-12-22: `docs/api-design.md` "Step 6 design" (6.0-6.3): members (users in `organization_members` with roles), organizer sessions of their own, shared venues, per-organization layouts, events, releases and seats (locked in ticket ID order), windows, publish and back to draft (C′), the per-fan release limit (`per_fan_limit`), matches, the Postman Organizer folder. Build step 1 (members and organizer login) built 2026-12-22 (6.4), its review fixes done the same day, its final nits and the commit 2026-12-23; build step 2 (venues and layouts) next. |
| A "cancel payment" endpoint | Later | Decided 2026-12-13 (D8): until then `PATCH` and `DELETE` answer 409 `payment_in_progress` while a payment is in progress (pending with a `checkout_url`; a pending one without it is failed and the change goes on). Cancel with the provider; allow changes only after it confirms. |
| Tune the cache breaker's numbers | Phase 2, with k6 | 3 failures within 1 s open it, 5 s cool-down, 50 ms least budget (decided 2026-12-08, after review). Measure under load whether a busy pool or slow large values open it wrongly, and whether 3 in 1 s opens it fast enough. Also check that pipelined calls (`CountDistinct`, `SetMany`), which don't count toward opening it (decided 2026-12-08, case (a)), don't hold up the rush count or the warmer while Redis is stuck. Claude's four calls of the second round (the dial hook, no dead `ErrSkipped` checks on the bypassing calls, `LockoutFallback`'s `defer`, `statement_timeout` in the failing-hold tests) kept, noted for Phase 2. |
| Measure the event page's stock query under load | Phase 2, with k6 | `ListEventReleaseStock` (available, held and total per release, each with the layout condition) took about 62 ms for an event of 80,000 tickets (the third review of build step 6, 2026-12-10). The event micro-cache runs it at most once a second per event; measure it with k6 on a large event, and look at a per-release count kept up to date, or an index, only if it matters. |
| Versioned section cache keys | Phase 2, measured with k6 | Closes the seat map's refill race (4.7: a reader writing its copy after the clear shows a held seat as free for up to 60 s). Each section gets a version bumped on every change; readers cache under the version they read, so a stale copy is never read again. Build it together with live seat updates (they share the versions). Noted 2026-12-08. |
| Live seat updates over SSE for events in rush | Phase 2 | A snapshot plus versioned changes through Redis pub/sub, polling as the fallback. Build it together with the versioned section keys (they share the versions). Noted 2026-12-08. |
| Migrations on a large live table: the `NOT VALID` + `VALIDATE CONSTRAINT` and `CREATE INDEX CONCURRENTLY` pattern | Before production | `20261203120000_holds_ended_at` adds a CHECK and an index in one locking transaction: fine for dev. On a big `holds` table, add the constraint `NOT VALID` then validate it, and build the index `CONCURRENTLY` (outside a transaction: goose's `-- +goose NO TRANSACTION`). |
| Cancelling an event ends its active holds: a sweep, no event lock | Step 6 | Decided 2026-12-04 (gap C, option b): no lock on the event. POST and PATCH re-read the event in their transaction, but a cancel committing after that read isn't seen, so a hold can still be made or grown just after the cancel; and PATCH refuses only *adding* to a cancelled event (removing is allowed). So after the cancel commits, a sweep ends the event's active holds (each hold locked, ended, its tickets freed: hold row first, then tickets by ID), runs again later for stragglers, and the expiry worker ends anything left; payment refuses a cancelled event (step 5). |
| Changing an event's layout keeps its tickets consistent | Step 6 | Decided 2026-12-05: changing `events.layout_id` is either refused for an event that has tickets, or moves the tickets to the new layout's seats in the same transaction. The claim already refuses a ticket whose seat isn't in the event's layout (409 `tickets_unavailable`), but nothing else should ever see that state. |
| `TestRedisLockoutCountsAttempts` timed out once under full-suite load | Watch; Phase 2 CI | Seen once (2026-12-06), in a full `go test -race ./...` run with every package against Postgres and both Redis servers at once; it passed alone and on the next full run. If it recurs, give its Redis calls more time under `-race`, or run the Redis packages apart in CI. |
| `TestLogoutWithTheCacheBreakerOpen` (`internal/auth`) failed once under full-suite load | Watch; Phase 2 CI | Seen once (2026-12-14, the second review of fakepay), in a full `go test -race ./...` run; it passed 10 of 10 alone. **Seen again** 2026-12-15 (build step 4's full run, against a throwaway database): 5 cache entries missing the marker; it then passed 5 of 5 alone and with its whole package. Possibly load-dependent, like `TestRedisLockoutCountsAttempts` above: it opens the cache breaker with real failures and expects the logout to finish within the bypass's 200 ms. If it recurs, capture the full log and give it more room under `-race`, or run the Redis packages apart in CI. |
| `TestCannotServeRepliesOpenTheBreaker` (`internal/platform/cache`) failed once under full-suite load | Watch; Phase 2 CI | Seen once (2026-12-16, the webhook follow-up of build step 4): "-READONLY … three times: open false; want true", in a full `go test -race ./...` run with every package against Postgres and both Redis servers; it passed 5 of 5 alone and in the next full run. The package wasn't changed in that round. Likely the same load dependence as the other breaker tests: three failures must land within the breaker's 1 s window. Seen again 2026-12-21 (build step 7's full run under `-race`), then 4 of 4 alone. |
| When an event goes back to draft, decide whether its active holds are released | Step 6 (organizer side) | Until then a fan's hold of a draft event still answers `GET` 200, deliberately; `POST` and `PATCH` answer 404 `event_not_found` (decided 2026-12-03). **`POST /payments` pays for it** (build step 3: only a cancelled event is refused, per 5.1); decide that with the rest. |
| Free orders that skip the provider | Later (with step 6's free tickets, if any) | Since the review of build step 3, a hold whose tickets are all free is 409 `free_order_not_supported` before any payment is stored. A free order would convert at once, without a provider session. |
| A real provider's 409 for a concurrent request with the same idempotency key is "unavailable", not a refusal | When a real provider replaces fakepay | Last round of build step 3, item 7. Stripe-style providers answer 409 while another request with the same key is still running; that is temporary, so `HTTPProvider` must map it (by the provider's error code) to `ErrProviderUnavailable` (503, the payment kept pending), not `ProviderRefusedError` (which fails the payment). fakepay never sends it. |
| A real provider: an early `payment.refunded` is assumed to be a full refund | Before production with a real provider (one that allows partial refunds) | Follow-up 2 of build step 4, item 8, and follow-up 3, item 2. An early `payment.refunded` is assumed to be a full refund: fakepay only refunds in full, so there is no amount check now, and `payment_events` stores no amount. Before going to production with a real provider (one that allows partial refunds), compare the refund's amount and currency with the payment before ending the hold; on a mismatch, store it linked to the payment as `ignored`, log ERROR, don't park it, and leave the hold untouched. A refund applied to a payment that took money (succeeded, or failed owing it) is also applied as a whole refund (`refunded`); partial refunds (Phase 4's resale too) need the amount stored and compared. |
| Rolling back `20261216120000_payment_event_outcome` turns parked refunds into applied ones | Whenever that migration is rolled back | Follow-up 3 of build step 4, item 5 (moved here from the migration, which is committed and stays as it is). Its Down drops `payment_events.outcome`, and the code before it reads every stored event as applied: a parked refund then counts as an applied one (`PaymentEndedByProvider` takes it for the provider ending the payment) and is never applied to the payment's success, which would then owe a refund the provider has already made. Settle the parked refunds by hand before rolling back (`SELECT * FROM payment_events WHERE outcome = 'parked'`). |
| A provider-side refund after the order keeps the tickets | Phase 4 (transfers, resale) | 5.5c, decision 3 (option A): `payment.refunded` of a payment that became an order marks it `refunded`, logged at WARN; the order stays `paid` and its tickets sold. Cancelling them (order `refunded`, tickets back or void) touches sold tickets, with transfers and resale. |
| A real provider's event `session_id` is ignored | When a real provider replaces fakepay | Review of build step 4, item 10. The webhook finds the payment by our reference (`data.reference`, D5) and never reads `data.session_id`. A real provider may send only its own session or payment ID: then store it with the payment (when the page is stored) and look the payment up by it, or check the two agree. |
| A real provider's session should end a few seconds before the hold | When a real provider replaces fakepay | D6 (confirmed in the review of build step 3): the session ends at the same moment as the hold, since fakepay shares our database's clock. A real provider's clock differs; a payment accepted in its last second could reach us after the hold ended (D9 refunds it). |
| Given-up refunds stay in `payments_refunds_owed_idx` | Phase 2 | Build step 5 fixes, item 7: on purpose, since the hourly overdue check lists them until a person settles them (`refund_failed_at` reset, or the refund made by hand). If they ever pile up, narrow the index to `refund_failed_at IS NULL` and give the overdue check its own. |
| The refunds job is off in the worker without `PAYMENT_PROVIDER_API_KEY` | Dev setup | Build step 5: outside production an empty key turns it off (WARN at startup). To run it locally, give the worker the same `PAYMENT_PROVIDER_URL` and `PAYMENT_PROVIDER_API_KEY` as the API. |
| Refuse to publish an event whose releases have no sale windows | Step 6 (organizer side) | Until then such an event shows `not_yet_on_sale` with null sale dates and prices (decided 2026-12-09, build step 6's second review); an organizer publishing it by mistake would show a sale that never opens. |
| Tickets without a sale row vanish from `GET /tickets` | Before comps (step 6) or transfers (Phase 4) | Build step 6 fixes, item 3 (owner chose (a): no code change now). `ListUserTickets` and `GetUserTicket` inner-join the latest `ticket_orders` row; every sale today writes one (checked in `TestWebhookConvertsAPaidHold`). A comp or a transfer without a sale would hide the ticket: switch both to `LEFT JOIN LATERAL` with nullable price, currency and order_id, or add a transfers table that shows "received from". |
| A per-fan limit per release (`releases.per_fan_limit`) | Step 6, build step 5 | D12 (step 5 design) parked a presale cap here; the owner's version (2026-12-22, Step 6 design 6.2): any release type, counting the fan's held and sold tickets in the release, checked with `ticket_limit` under the same lock, `409 release_limit_reached`. |
| Organizer "high demand" flag per event, forcing rush holds from the first minute | Step 6 | Step 4 design 4.2. |
| Revisit anti-spinning with the Turnstile challenge: a challenge instead of 429 `hold_limit`, and whether to count holds or time held | When Turnstile exists | Step 4 design 4.5. It counts holds ended unpaid, not the time they held seats; kept for Phase 1 (decided 2026-12-10, the third review of build step 7). |
| The organizer's window endpoint answers a taken or malformed presale code clearly | Step 6 | A presale code belongs to one release of its event (decided 2026-12-10; 23P01, `release_windows_presale_code_one_release`), and is stored in one strict form (decided 2026-12-11; `^[A-Z0-9-]{1,100}$`, 23514, `release_windows_presale_code_format`). Upper-case and validate the code before storing it, and map both violations to a clear 409 / 400. |
| Personal per-fan presale codes (Verified Fan style) | Later, optional | A new table (code, user, release, used), issued by organizers (step 6 at the earliest). Not planned now. |
| Users can't be deleted once they're members or named in `created_by`/`updated_by` | When account deletion exists | `organization_members.user_id` and the `created_by`/`updated_by` columns (venues, layouts, events, releases, windows, matches) reference `users` with `ON DELETE RESTRICT` (the default), so deleting such an account fails. Decide then: remove their memberships first (keeping at least one owner), and set the audit columns to NULL or keep the account as a tombstone. |
| Inviting organizer members by email | Once the API sends emails | Step 6 M4 (A): an owner adds an existing user directly; an invitation the person accepts comes with email sending. |
| Early "seat taken" reject from the seat-status cache (it may only say "held"; Postgres decides every claim) | Phase 2, with the load tests | Step 4 design 4.1. |
| Email change, with email verification | With password reset | `PATCH /me` refuses `email` until then (`email_change_unavailable`, decided 2026-11-28). |
| Narrow cache warming to high-demand events | Phase 3 | It warms every event opening soon until then. |
| Test fixtures left behind by a test binary that dies | Accepted for now | `committedFixture` registers its cleanup before creating anything (2026-12-10), so a failing test leaves nothing; only a binary killed by `go test`'s `-timeout` or a crash skips every cleanup. Those rows all carry the `chk` prefix (checkout) or `Repo Test` names in rolled-back transactions (catalog: never committed). If it happens often: a sweep of `chk` fixtures older than an hour at the start of the checkout tests. **Mutation runs left such rows in the dev database twice (reviews 39 and 40, 2026-12-15; reseeded): a hanging mutant panics the binary however short its `-timeout`. Rule since then: mutations run only on a throwaway Postgres; the dev database gets the unmutated suite only.** |
| **Accepted risk:** no cap on webhook body reads | Before the first deploy (the allowlist and the proxy) | Decided 2026-12-16 (follow-up 2 of build step 4, item 4), **reviewers: don't raise this again.** The webhook reads the body and checks its signature outside its `WEBHOOK_MAX_CONCURRENT` pool (follow-up 1, item 1), so a slow or forged request holds no slot; but an unsigned flood can still cost a goroutine and up to 64 KiB each until the server's `ReadTimeout`. Accepted for now. For production: an allowlist of the provider's IP addresses on the webhook route, and a reverse proxy that buffers request bodies (nginx `proxy_request_buffering on`, or a buffering load balancer) and forwards only complete ones, which helps the fans' routes too. |
| Postman: about 7 signups per run against `RATE_LIMIT_SIGNUP` 10/1h per IP | Accepted for now | A second full run within the hour gets 429; documented in the collection. Run the API with a higher limit for that process, or wait. |

## Production hardening (before a real provider)

Decided 2026-12-16, closing the webhook work of build step 4: fakepay is our own provider and is assumed to send well-formed events, so malformed or hostile provider events are not fixed now; each is tracked here, to do before a real provider replaces fakepay. Reviewers: don't report these again (CLAUDE.md, review rules). The real-provider rows in "Deferred work" belong with them.

| Item | Why |
|---|---|
| **Real gap:** decode webhooks in two steps (`id` + `type` first) | Today the whole body is parsed into `webhookEvent`, so a new event type whose `data` doesn't fit our struct (a string where we expect a number) fails `json.Unmarshal` and gets 400 `invalid_json` instead of D16's 2xx for an unknown type, and the provider retries it until it gives up. Read `id` and `type` first, answer 2xx for an unknown type, and parse `data` only for the four we know. |
| `payments.failure_reason` column | `POST /payments` guesses why a payment ended from its stored events (`PaymentEndedByProvider`), which can give the wrong reason: for example the hold expired (the payment failed by the worker) and a refund arrived afterwards, so the fan is told the provider ended it. Record the reason on the payment when it fails (hold changed, released, expired, declined, session expired, refunded early) and read that. |
| `payment.succeeded` without `paid_at`: use the receive time as an upper bound | Today it is `refundInvalidEvent` (follow-up 3, item 1): never an order, a refund owed. The time we received the event is a safe upper bound for when the money moved: if that is still within the hold, the payment could convert instead of being refunded. |
| Unusable event IDs: log the reference; a reconciliation job | An event with a missing or over-long `id` is logged at ERROR and not stored (follow-up 2, item 5), so a real payment behind it can be lost. Log its reference (when usable), and build a reconciliation job that asks the provider for a payment's real status. |
| Early refunds: compare amount and currency (partial refunds) | See the real-provider row in "Deferred work": store the refund's amount; on a mismatch, store it linked as `ignored`, log ERROR, don't park it, leave the hold untouched. |
| Provider IP allowlist + body-buffering proxy | The accepted-risk row in "Deferred work": no cap on webhook body reads. |
- **A refund idempotency key** (build step 5 fixes, item 1, option b): no key is sent now (fakepay refunds by session and ignores repeats). With a real provider, send one that stays the same on every try for a payment's refund (e.g. `refund-<reference>`), so a retry after a timeout can't refund twice.
- **A session open longer than we asked** (follow-up of build step 5, item 3): a real provider may keep a session open longer than requested (a minimum session length). Store the provider's `ExpiresAt` and use it for the grace, or refuse a session that ends later than requested; otherwise a payment made after our hold ended is refunded rather than converted.

## Open design decisions (argued in `docs/api-design.md`)

- Ticket list speed for large events (measure in Phase 2).
- Artists and teams: created by organizers or a platform admin.
- Password reset (with email verification, then email change).
- **Unused since build step 7:** `sessionTokenHash` (D10), `Repository.DeleteOtherSessions` and its query `DeleteOtherUserSessions`, and the `UpdateUserPasswordHash` query (now only tests use it, to change a password behind the service's back). The password change ends every session and writes with `ChangeUserPassword`. **Decided 2026-11-28: kept for now** (for a later "log out my other devices"); revisit when that feature is planned.
- Insurance and delivery method.

## Closed in the last round (2026-12-23, step 6 build step 1: final nits, then the commit)

- The worker's session cleanup split into two jobs (`session-cleanup`, `org-session-cleanup`), each with its own deadline and error line.
- `Members.Add` and `ChangeRole` refuse an unknown role (`validation_failed`); test added.
- `DeleteMemberOrgSessions` moved into the organizer's queries and repository (packages follow transactions).
- `GET /organizer/members` stays unpaged: decision recorded (6.4).
- The fan session cache prefix bumped to `auth:session:v2:`.
- Test hooks moved to `export_test.go` (auth, organizer); `Sessions.DeleteAll` removed, with the store's and the cache decorator's `deleteUser`.

Evidence: `go vet ./...` clean; the full suite under `-race` on a throwaway Postgres with both Redis servers, 23 of 23 packages. No mutations (nits only, as agreed). The dev database still needs `goose up` for `20261222120000_organizer_members`.

## Closed earlier (2026-12-22, step 6 build step 1: its review fixes)

Owner decisions: call 1 = (a), one per-IP login bucket for both logins; call 2 = (a), organizer sessions stay cached; #7, the organizer session repository merged into `auth.Repository`.

- **Log out everywhere in one transaction** (fan and organizer sessions), both kinds marked in the cache after it. Test on committed data: the organizer delete failing leaves both kinds; a retry ends both.
- **`orgadmin add-owner`** promotes an existing member (`Members.MakeOwner`, sessions ended), says "already an owner", answers `organization_not_found` for an unknown `-org`; `create` says when the name is taken; arguments checked before connecting; a no-op `SessionMarker`. `cmd/orgadmin/main_test.go`: 13 argument cases.
- **Removal and role change lock the member's row** (`LockMember`, `FOR UPDATE`) before deleting sessions. Test: a login racing a removal waits, then fails, and no session is left.
- **Tests added:** the organizer session cleanup; a person in two organizations (role change and removal leave the other alone); a manager's 403 on POST, PATCH and DELETE `/members`; the cache markers of a removal, a password change and log out everywhere; logging in again ends the old organizer session; `NewOrgSessions` uses the organizer token context; the two logins share the per-IP bucket.
- **Small:** `CreateOrgSession` returns `member_role` and the login uses it; the organizer cache decoder refuses entries without an organization or with an unknown role (and fan entries with either); `OrgMe` in the service over `organizationName`; `get`'s doc comment restored; the user-deletion row above.
- **Call 1, corrected:** the two logins always shared one bucket (same rule, same key); the first report of build step 1 said otherwise.

Evidence: `go vet ./...` clean; the full suite under `-race` on a throwaway Postgres (all migrations and the seed) with both Redis servers, 23 of 23 packages; mutations 16 of 17 caught (`-timeout 120s`, throwaway database; the survivor, `CreateOrgSession` without `FOR SHARE`, is covered by the foreign key's own lock wait, 6.4). No new migration since build step 1: the dev database still needs `goose up` for `20261222120000_organizer_members`.

## Closed earlier (2026-12-22, step 6 build step 1: members and organizer login)

- Built: migration `20261222120000_organizer_members`, organizer sessions (`NewOrgSessions`, own token context, cache prefix and cookie), the organizer login sharing the fan login's lockout (D4), `GET /organizer/me`, the members endpoints with the role checks and the last-owner rule, `cmd/orgadmin`, the cleanup job for organizer sessions. `docs/api-design.md` 6.4.
- **Your dev database needs `goose up`** for the new migration before its tests pass (the test fixtures no longer insert an organization email or password hash).

Evidence: `go vet ./...` clean; the full suite under `-race` on a throwaway Postgres with both Redis servers, 22 of 22 packages; mutations 12 of 12 caught (`-timeout 120s`, throwaway database).

## Closed earlier (2026-12-21, step 5 build step 7)

Evidence: `go vet ./...` clean; the full suite under `-race` on a throwaway Postgres with both Redis servers, 20 of 21 packages at once and the cache package (the known flaky test) on its own; the rate limit's mutation caught; the full Postman run rehearsed on a throwaway database: 112 requests, 555 assertions, 0 failures; then the official run on the freshly reset dev database (the owner's `.env`, both Redis servers): 112 requests, 555 assertions, 0 failures, leaving one order, one sold ticket, no active hold and no refund owed.

- `POST /payments` has its per-user bucket, `RATE_LIMIT_PAYMENTS` 10/1m (D13; the row "no per-user bucket yet" is closed).
- The Postman Payments folder (30 requests): a declined payment, then a paid one, read back through orders and tickets (5.5f).
- A README.

## Closed earlier (2026-12-21, step 5 build step 6: orders and tickets)

Evidence: `go vet ./...` clean; `go test -race ./... -count=1` on a throwaway Postgres (all migrations and the seed) with both Redis servers: 21 of 21 packages ok; 17 of 17 mutations caught (`-timeout 120s`, throwaway database only).

- `internal/orders`: `GET /orders`, `/orders/{id}`, `/orders/{id}/tickets`, `/tickets`, `/tickets/{id}` (5.5e, decisions 1 to 7).
- The open decision "`/me` for orders and tickets" closed: `/orders` and `/tickets` (decision 1).
- **Stale rows removed** (done or decided earlier): "payments never hold the hold's row lock while calling the provider" (built in build step 3: lock, check, commit, then call); "payment checks the hold's expiry and the event under its lock" (built in build step 3); "limit the tickets one fan buys through a presale" (D12: `ticket_limit` only in step 5, a per-release `presale_limit` in step 6, now its own Step 6 row).
- Documented as expected (5.5e): a `paid` order with a `refunded` payment keeps valid tickets until Phase 4.
- **The fixes (same day, 7 items; owner decisions: tickets without a sale = (a), sections length first, the receipt's release live, the hold line shape):** cursor times limited to years 1-9999; page-edge, exact page count, resale, receipt sort and padded-cursor tests; the every-sold-ticket-has-a-sale check; the receipt's section sort; ticket lines with `section`/`release` objects and IDs. Evidence: full suite under `-race` on a throwaway Postgres, 21 of 21 packages; 7 of 7 mutations caught.

## Closed earlier (2026-12-17, step 5 build step 5: refunds, the grace period, D9)

Evidence: `go vet ./...` clean; `go test -race ./... -count=1` on a throwaway Postgres (all migrations, the seed) with both Redis servers: 20 of 20 packages ok (four timing tests, `TestLogoutWithTheCacheBreakerOpen`, `TestHoldsWithTheCacheBreakerOpen` and two in `platform/cache`, failed once under full-suite load in the fixes' run and passed when their packages were rerun: the load-dependent rows above); 12 of 12 mutations caught in the first round, 15 of 15 in the fixes (throwaway Postgres only, `-timeout 120s`): closing on any refund answer, 429 as a refusal, an uncapped backoff, the expiry list and the next wake-up ignoring the grace, abandonment never seen, the session ID not saved by the webhook or by `openSession`, the worker expiring a paying hold, a refusal not given up, the config's min ≤ max check, the overdue check skipped.

- **D9 (was OPEN):** the worker skips a hold whose payment is in progress until its session ended `PAYMENT_EXPIRY_GRACE` ago, then fails the payment and expires the hold in one transaction; it wakes at the end of the grace (5.5d, decision 2).
- **The refunds job (was deferred):** `checkout.Refunder` in the worker gives back every `refund_due_at`: short claim, provider call with no lock, short save; "refunded" closes it through `refundTookMoney`; a 4xx but 408/425/429 gives up (`refund_failed_at`); an hourly ERROR for refunds overdue or given up (5.5d, decisions 3 to 5).
- `provider_session_id` saved from `CreateSession` and from the webhook while NULL (decision 1).
- Settings `PAYMENT_EXPIRY_GRACE`, `REFUND_RETRY_MIN`, `REFUND_RETRY_MAX`, `REFUND_ALERT_AFTER` (decision 6); the worker reads the provider URL and key.
- **The fixes (same day; owner decisions: idempotency key = (b), 401/403 = retry):** no refund idempotency key now (a Production hardening row); 401/403 keep the refund queued (`refund_auth_failed`, ERROR throttled) and the first succeeding call makes them all due; claim exclusivity, refunded-not-reclaimed, cut and failed calls, webhook-during-a-refused-call tests; `REFUND_RETRY_MIN` 7s-24h, `REFUND_RETRY_MAX` ≤ 7d, `REFUND_ALERT_AFTER` ≤ 30d, `PAYMENT_EXPIRY_GRACE` ≤ 1h; an unstarted payment's hold expired at once (test); no ERROR when the shutdown cuts a save; the migration's header (old refunds have no session; the index keeps given-up ones); 5.5d's grace vs fakepay's retries. New rows: given-up refunds in the index (Phase 2); the refunds job off without the key in dev.
- **The follow-up (same day, 6 items):** a succeeded payment on an active hold fails the expiry (ERROR, no silent 1 s loop); `POST /payments` commits an abandoned payment's failure before answering `payment_attempts_exhausted` or `free_order_not_supported`; a Production hardening row for a session kept open longer than asked; a 401/403 on a refund the webhook closed counts refunded; `close` needs `refund_due_at` and logs ERROR for an order's payment; the Refunder uses repository methods only. Evidence: the full suite under `-race` on a throwaway Postgres, 20 of 20 packages; 6 of 6 mutations caught.
- **Follow-up 2 (2026-12-18, 4 items):** the broken settled state answers 409 `payment_in_progress` again (`Unwrap`, test: DELETE and PATCH, within and past the expiry); the "make 401/403 refunds due on success" feature removed with its column `refund_auth_failed`, 401/403 refunds on the normal backoff; the `abandoned` reason when `POST /payments` refuses after failing an abandoned payment; the worker's overdue-check ERROR throttled. Evidence: full suite under `-race` on a throwaway Postgres, 20 of 20 packages; 5 of 5 mutations caught.
- **Final nits (2026-12-20):** the worker builds every job before starting any; grace checks rewritten so `payments_pending_expiry_idx` applies (checked with `EXPLAIN`); `abandoned` requires a session end; docs and comments. Full suite under `-race` on a throwaway Postgres, 20 of 20 packages.
- The migration lost `refund_auth_failed` again: the dev database needs `goose down` then `goose up` once more (nothing in it owes a refund), or its database tests fail on the extra column.

## Closed earlier (2026-12-16, step 5: closing the webhook work of build step 4)

Evidence: `go vet ./...` clean; `go test -race ./... -count=1` against the dev database and both Redis servers: 20 of 20 packages ok.

- The dead `Malformed` branch in `applyEvent` and its `logEvent` case removed: `HandleEvent` sends every malformed event except a success without `paid_at` for our payment to `ignoreMalformed` (stored with no payment, ERROR), so a direct caller can't get one applied (`TestWebhookSuccessWithoutPaidAt`).
- `DB_MAX_CONNS` (default 10, 1 to 1000): `config.PoolOptions()` sizes the API's pool (cmd/api opens it with these) and `WEBHOOK_MAX_CONCURRENT` must be below the same number; the variable that shadowed `max` is renamed (`TestLoadDBMaxConns`). The worker and fakepay keep `database.DefaultOptions()`.
- The "Production hardening (before a real provider)" section, and CLAUDE.md's review rule on fakepay's events.

## Closed earlier (2026-12-16, step 5: the third webhook follow-up of build step 4, 6 items)

Evidence: `go vet ./...` clean; `go test -race ./... -count=1` against the dev database and both Redis servers: 20 of 20 packages ok; 8 of 8 new mutations caught (O1-O8), on a throwaway Postgres (both migration sets and the seed, removed afterwards) with `-timeout 120s`.

- 1: a malformed event whose reference is ours is stored linked to the payment; a `payment.succeeded` without `paid_at` is a "can't become an order" reason, `invalid_event`: succeeded, a refund owed, no `paid_at`, the hold ended, ERROR (`TestWebhookSuccessWithoutPaidAt`, which also covers another malformed event of ours: linked, ignored, ERROR).
- 2: no amount check on an early refund: documented in 5.5c's follow-up 3 and in the real-provider row above (with the exact rule for a real provider).
- 3: `PaymentEndedByProvider` counts a parked `payment.refunded`; `errPaymentEndedByProvider`'s message now fits an ended hold (`TestStartPaymentWhenTheProviderEndedItFirst` runs a decline and an early refund, the page arriving or refused).
- 4: the unknown-type WARN cuts the type and the id to 100 bytes on a character boundary (`TestWebhookUnknownTypeLogTruncated`).
- 5: the migration edit reverted (`git checkout`); its rollback warning is a row above.
- 6: api-design decision 5, the `HandleEvent` bullet, `WEBHOOK_MAX_CONCURRENT` (decision 6, the review list), the comment on `TestWebhookUnknownAndInvalidEvents`.

## Closed earlier (2026-12-16, step 5: the second webhook follow-up of build step 4, 8 items)

Evidence: `go vet ./...` clean; `go test -race ./... -count=1 -timeout 500s` against the dev database (migration `20261216120000` applied) and both Redis servers: 20 of 20 packages ok; the new and changed tests 5 runs in a row under `-race`; 18 of 18 new mutations caught (N1-N18; N4 and N18 survived at first and got tests), plus last round's lock mutations L1-L2 and parked-refund mutations M5, M7, M9, M10, M14, all caught again. Every mutation ran on a throwaway Postgres (both migration sets and the seed, removed afterwards) with `-timeout 120s`; nothing mutated touched the dev database.

- 1: `payment.refunded` on the hold's pending payment parks the refund, fails the payment, ends an active hold (released, or expired past its expiry) and frees its tickets, the seat cache cleared after the commit (`endForEarlyRefund`, WARN). On a failed payment it only parks. `TestWebhookRefundParkedBeforeTheSuccess` (rewritten: hold released, ticket free; the success then refunded, no order, nothing owed), `TestWebhookRefundOfAFailedPaymentWhileAnotherPays` (A's refund while B pends: the hold stays, B then converts), `TestWebhookEarlyRefundPastTheExpiry` (expired, not released); `TestWebhookRefundWithNoSuccessEver` now expects the provider's later expiry ignored; `TestWebhookHandler` covers it over HTTP.
- 2: one log line when a success applies a parked refund (`logParkedRefundApplied`): already refunded, nothing owed, with the reason; ERROR for a wrong amount or tickets that don't add up, WARN for an order kept, INFO otherwise; never "a refund is owed". Tests assert one line and no "a refund is owed" (`TestWebhookRefundBeforeALateSuccess`, `TestWebhookRefundParkedBeforeTheSuccess`, `TestWebhookParkedRefundAndAWrongAmount`).
- 3: `WEBHOOK_MAX_CONCURRENT` defaults to 3 and must be below the database pool's 10 connections (9 accepted; 10, 11, 1001 refused).
- 4: no cap on body reads: the accepted-risk row in "Deferred work" (replacing the reverse-proxy row).
- 5: a signed event of a known type that can never be valid → 2xx `ignored`, stored `ignored` with no payment, ERROR; an unusable `id` → ERROR only, not stored; unknown types 2xx whatever their fields (`TestWebhookEventValidate`, `TestWebhookUnknownAndInvalidEvents`, `TestWebhookHandler`).
- 6: a second success on a failed payment already owing a refund → `ignored`, no second "a refund is owed" (`TestWebhookSuccessOnAFailedPayment`).
- 7: CLAUDE.md, Architecture rules → Handlers: the webhook is now written as the second recorded exception, next to `PATCH /me`.
- 8: `TestWebhookPoolTakenOnlyToApplyAnEvent/a failed event gives its slot back` (an error, then a panic, then 200); the migration's Down comment (a rollback makes parked refunds read as applied: settle them by hand first; reverted in follow-up 3, now an open-items row); `refused()` logs "already settled (refunded)" (`TestRefusedAfterTheWebhookRefunded`); the open-items row on partial refunds; `TestWebhookSuccessAndRefundAtOnce` (both orders made certain: the second event is seen waiting on `LockHoldForWebhook`; refund first → released, refunded, no order; success first → converted, refunded, order kept).

## Closed earlier (2026-12-16, step 5: the webhook follow-up of build step 4, 8 items)

Evidence: `go vet ./...` clean; `go test -race ./... -count=1` on a throwaway Postgres (both migration sets, migration `20261216120000` included, and the seed) with both Redis servers: 20 of 20 packages ok on the final run (the run before it failed once in `internal/platform/cache`, unchanged this round: the new watch row above). The new and changed tests 5 runs in a row (`-race -count=5`). The migration's Down and Up rerun on the throwaway database (a stored event with no payment comes back `ignored`). **18 of 18 mutations caught**, all on the throwaway database with `-timeout 120s`: 16 new (the slot taken before reading the body; no slot at all; `webhook_busy` without Retry-After; the webhook back in the shared pool; parked refunds never applied; an early refund ignored instead of parked; the parked and the ignored outcomes not stored; a parked refund marked applied without refunding; `refundedSold` always set; `PaymentEndedByProvider` counting ignored events; `pageAlreadySettled` without refunded; the tickets-mismatch ERROR logged inside the transaction; every parked refund applied; an unknown reference stored as applied; parking only for a pending payment), and last round's two lock mutations (the hold's `FOR UPDATE` removed, the locks reversed) rerun against the narrower lock-order probe.

- 1: the webhook's pool lives in `WebhookHandler`: the body is read and the signature checked first, a `WEBHOOK_MAX_CONCURRENT` slot taken without waiting only around `HandleEvent`; over it, 429 `webhook_busy` with `Retry-After: 1`. The route no longer wraps `httpx.ConcurrencyLimit`; `server.New` no longer needs the setting (`TestWebhookPoolTakenOnlyToApplyAnEvent`: 3 bodies that never end don't keep a signed event out of a pool of 1; with the slot busy, a signed event gets 429 and a forged one 401; `TestWebhookHasItsOwnConcurrencyPool` in the server: hanging webhook bodies hold no slot, shared or the webhook's). The deploy row above: a body-buffering proxy.
- 2: early refunds parked: migration `20261216120000_payment_event_outcome` adds `payment_events.outcome` (`applied` / `ignored` / `parked`, CHECK, no default; rows before it backfilled, no payment → `ignored`). `payment.refunded` for a pending payment, or a failed one owing nothing → stored `parked`, 200 `{"result":"parked"}`; the success's transaction applies it (`ApplyParkedRefunds`: the oldest `applied`, any other `ignored`), the payment going on to `refunded`, nothing owed (`TestWebhookRefundParkedBeforeTheSuccess`, `TestWebhookRefundBeforeALateSuccess`, `TestWebhookRefundWithNoSuccessEver`, `TestWebhookTwoParkedRefunds`, the handler test). **`event_too_early` is gone:** its only use was `payment.refunded`, and no other event answers 409, so nothing can be redelivered forever.
- 3: `PaymentEndedByProvider` counts only `applied` events (`TestStartPaymentIgnoredProviderEndingDoesntCount`: a provider failure arriving after a PATCH failed the payment is ignored, and the page answers with the hold change's message).
- 4: the "after its order" WARN only when the refunded payment itself has the order (`PaymentHasOrder`; `TestWebhookRefundOfAnotherPaymentOnAConvertedHold`).
- 5: `pageAlreadySettled` returns a succeeded or refunded payment, with its `order_id`; `refused()` logs the refunded case on its own line (`TestStartPaymentAfterTheWebhookRefunded`).
- 6: docs and comments: `POST /payments` answers 201 when this request created the row, even if the webhook settled it before its page was stored; 200 when it found one.
- 7: CLAUDE.md's Architecture rules already recorded the webhook handler's exception (raw body for the signature, then `Unmarshal` + `Validate`); it now also says the pool is taken only around applying the event.
- 8: the test fixture inserts tickets `ORDER BY st.seat_id` (ticket IDs follow the seats: the `TestCreateHold` flake); the lock-order probe counts only a backend blocked by the webhook's own transaction (`pg_blocking_pids`, its last statement `LockHoldForWebhook`); every "can't become an order" case checks that nothing is logged before the commit (the new `webhookBeforeCommit` hook); the stale dev-setup row for `20261215120000` removed.

## Closed earlier (2026-12-15, step 5 build step 4: its review, calls 2 and 3 and 10 fixes, then the commit)

Evidence: `go vet ./...` clean; `go test -race ./... -count=1` on a throwaway Postgres (both migration sets and the seed; your dev database lacks `20261215120000`), 20 of 20 packages ok on the final run (both Redis servers too); the new race tests (`TestWebhookAndTheExpiryWorkerInEitherOrder`, `TestWebhookLockOrderAgainstHoldChanges`) 5 runs in a row, the 8-run stress race seeing both winners every time; **20 of 20 mutations caught**, on the throwaway database only, each with `-timeout 120s` (listed in api-design 5.5c, "Review of build step 4"; M12, M13 and M19 rerun after fixing their packages' unmutated tests, which had been failing: their first "caught" proved nothing). The dev database was reseeded first (a reviewer's mutation run had left event `chkdnlexgkb95swvemi7baf4wrv` with a pending payment).

- Call 2 = (a) with `order_id`: payment responses carry `order_id`, null when none; `succeeded` with a null `order_id` = money owed back (`TestPaymentOrderIDNullWhenTheMoneyIsOwed`, the wrong amount arriving before the page is stored).
- Call 3 = (a): `payment.refunded` only from a payment that took money (succeeded, or failed with a refund owed); otherwise 409 `event_too_early`, not stored (`TestWebhookRefundBeforeALateSuccess`, `TestWebhookSuccessOnAFailedPayment`).
- 1: `POST /payments` on a converted hold reads through its order, any status (`TestWebhookRefund`: convert, refund, 200 refunded).
- 4: `WEBHOOK_MAX_CONCURRENT` (10), the webhook out of the shared cap (`TestWebhookHasItsOwnConcurrencyPool`, both directions).
- 5: the worker race in either order, made exact, and the lock order against PATCH, DELETE and `POST /payments`, read from `pg_stat_activity` (catches a reversed lock order and a missing `FOR UPDATE`).
- 6: D7's wording (a provider-ended payment without a page isn't an attempt).
- 7: `refused()`'s success and provider-ended lines; the tickets-mismatch ERROR after the commit with both sums; `hold_ended` at WARN tested; `errPaymentEndedByProvider`'s own message (`TestStartPaymentWhenTheProviderEndedItFirst`, `TestRefusedAfterTheWebhookSucceeded`).
- 8: `POST /payments` after conversion → 200, tests and docs agree.
- 9: `webhookEvent.Validate()` (`TestWebhookEventValidate`); CLAUDE.md says why the handler reads raw bytes.
- 10: `paid_at == expires_at` converts; `TestRefundSession`'s comment restored; the `session_id` row above.

## Closed earlier (2026-12-15, step 5 build step 4: the webhook and the conversion)

Evidence: `go vet ./...` clean; `go test -race ./... -count=1` against a throwaway Postgres (your dev database lacks the new migration) and both Redis servers: 19 of 20 packages ok on the first run, `internal/auth`'s known flaky test the one failure (its row above), then 5 of 5 alone; the final run, with every change in, 20 of 20; 29 of 29 mutations caught (60–120 s timeouts; one first survived because the test built its oversized body from the constant it tested, fixed). End to end with the real `cmd/api` and `cmd/fakepay` on the throwaway database (seeded, no Redis, generated secrets): a paid hold converted, a decline, `send_twice`. Throwaway container `ts-throwaway-step5b4` started and removed.

- The two build step 4 rows: `POST /payments` on a converted hold → 200 with its succeeded payment, and `pageAlreadySettled` → 200 when the webhook succeeded the payment first (`TestWebhookConvertsAPaidHold`, `TestStartPaymentAfterTheWebhookConverted`); the webhook never touches `checkout_url` (no query of it writes the column; the conversion test checks the page is kept).
- Decisions 1 to 8 of 2026-12-15 built as decided (api-design 5.5c), D4 and D16 amended there.
- The 5.3 race tests: the webhook against the expiry worker (both orders seen, run to run) and the same event twice at once.

## Closed earlier (2026-12-15, step 5 build step 3: its last review, 4 items)

Evidence: `go vet ./...` clean; `go test -race ./... -count=1` against the dev database and both Redis servers: 20 packages ok; 3 of 3 mutations caught (short `-timeout`).

- Item 1: no code change; the D9 row in "Deferred work" is now marked **OPEN** for build step 5, after build step 4's webhook, with both halves spelled out: the worker skipping a hold whose payment is in progress, and the safety net for a webhook that never arrives (D15's payment-expiry job, `session_expires_at + PAYMENT_EXPIRY_GRACE`).
- Item 2: `GetSession`, `LockSession`, `SetSessionStatus` filter by `endpoint_id` (fakepay's queries, sqlc regenerated). `TestSessionsBelongToTheirEndpoint`: a second endpoint's service gets 404 `session_not_found` for read, complete and refund; the session stays open, then paid with one event. Mutations: `GetSession` and `LockSession` without the filter, both caught. `SetSessionStatus`'s filter is a second guard behind `LockSession`'s, so no test can reach it alone.
- Item 3: `PAYMENT_PROVIDER_API_KEY` trimmed. Tested: `" k-secret"`, `"k-secret\r"`, `"\tk-secret\r\n"` all load as `k-secret`; spaces only → required. The previous round's header test moved its line breaks inside the key (`k-sec\rret`, `\n`, `\r\n`, DEL), since trimming removes them at the ends. Mutation: no trim, caught.
- Item 4: `row = paymentRow{}` in the retry reset. Every path that reads `row` after the transaction sets it first, so no test can tell; it keeps a retried transaction from ever seeing the first try's row.

## Closed earlier (2026-12-15, step 5 build step 3: the polish round, 8 items, then the commit)

Evidence: `go vet ./...` clean; `go test -race ./... -count=1` against the dev database and both Redis servers: 20 packages ok; 11 of 11 mutations caught, each run with a short `-timeout` (60–120 s).

- Item 1: fakepay's jitter only shortens a wait (`backoff`: wait × (1 − 0.2 × jitter)). `TestBackoffNeverExceedsRetryMax` (every attempt 1–40, six jitters: never above `RETRY_MAX`, at least 0.8 × it at the cap); `TestFailingEndpointIsDisabledAtTheFirstRetryAfterDisableAfter` in 5 cases, `DISABLE_AFTER` 5 min and at the bound (8 min), the jitter at 0, 0.5 and ~1: disabled at the first failed retry past it, the event still pending, before the 10-min window ends, no wait above 2 min. Mutations: the old ±20% and a lengthening jitter, both caught.
- Item 2: docs: `DeliveryPolicy`'s comment, CLAUDE.md's fakepay line (jitter only shortens) and its domain line in D6's wording, api-design 5.5b's `POST /payments` paragraph (the order of the checks; in progress → 200 past the expiry; without a page → the payment failed and the hold expired, 410), 5.6 and 5.5b's settings (`PAYMENT_MAX_ROWS_PER_HOLD` 10), the 5.5 table (jitter), open-items' worker row ("in progress (pending with a page)"), `.env.example`.
- Item 3: `PAYMENT_PROVIDER_API_KEY` checked with `httpguts.ValidHeaderFieldValue`; `golang.org/x/net` v0.62.0 (already selected in the module graph) added to `go.mod`'s direct requirements with `go get`, no `go mod tidy`. Tested: `\r`, `\n`, DEL refused without the key in the message; a space and a tab accepted. (A NUL can't be put in a Windows environment variable, so it isn't a case.)
- Item 4: `logUnstartedPaymentFailed(ctx, payment, hold, reason)`, `stopReason` changed / released / expired, in the message and as `reason=`; `wantFailedLogged` checks it in all six tests. Mutations: each call site given another reason, caught (5).
- Item 5: the message "…its hold was changed, released or expired while it was starting."; `TestExpiryWhileTheSessionOpens` (the worker's `expire` run in the provider hook: the hold expired, the ticket free, the payment failed without a page, 409 naming the expiry). Mutation: the old message, caught.
- Item 6: `TestPaymentsHandlerProviderDropsTheConnection` (real `HTTPProvider`, a hijacked connection closed mid-body). Mutation: a failed read as a plain error (500), caught.
- Item 7: documented in 5.5b (the cancelled event's check comes before the live payment and the expiry; the worker still expires the hold).
- Item 8: a standing rule for our and the reviewers' mutation runs (Claude's memory); this round's runs used it.

## Closed earlier (2026-12-15, step 5 build step 3: the last round before its commit, 7 items)

Evidence: `go vet ./...` clean; **all 20 packages pass under `-race`** against the dev database and both Redis servers. **21 mutations, 21 caught** (four first matched two places in `config.go` and one broke the build; rewritten, then caught): the unstarted payment returned past expiry, a payment in progress refused past expiry, the payment not failed, the hold not ended, the seat cache not cleared, no log line, the row cap ignored or off by one, rows below attempts accepted, rows counted only with pages, the worker leaving unstarted payments pending or failing paged ones or not logging, a mid-read cancel reported as unavailable, a provider URL with a user, a query, an empty `?`, a fragment, or a port without a host, the rows setting unchecked against the attempts or above 100.

- Item 1: `POST /payments` on a hold past its expiry fails a pending payment without a page and expires the hold (tickets freed, seat cache cleared, 410), as PATCH's `expirePastHold`; `NewPayments` takes the `SeatCache` (wired in `main`). The worker fails a hold's pending payments without a page when it expires the hold, in the same transaction (`FailUnstartedHoldPayments`). `TestStartPaymentPastExpiryFailsTheUnstartedPayment`, `TestExpirerFailsUnstartedPayments` (a paged payment left pending).
- Item 2: the live payment is looked at before the expiry: in progress → 200 even past `expires_at`, the hold untouched (`TestStartPaymentInProgressPastExpiry`).
- Item 3 (owner chose (a)): `PAYMENT_MAX_ROWS_PER_HOLD` (10; from the attempts limit to 100), counted with the attempts in `CountHoldPayments`, checked under the hold's lock before the insert, 409 `payment_attempts_exhausted`; a 503's retry reuses the row (`TestStartPaymentRowCap`, `TestNewPaymentsPolicy`, `TestLoadPayments`, `.env.example`).
- Item 4: `TestPatchFindsTheHoldExpiredUnderItsLock` (one line), `TestPatchRefusedAfterFailingThePayment` (no line, still pending), the wrong comment fixed, log checks in the PATCH and stale-hold subtests, `TestRefusedAfterAPatchFailedThePayment` (refused()'s third case), `TestHTTPProvider` 500 and 407, 424, 426, 428, 430, 499.
- Item 5: `PAYMENT_PROVIDER_URL` needs a host name (`u.Hostname()`) and refuses a user, a query (even an empty `?`) and a fragment.
- Item 6: a failed read of the provider's answer returns `ctx.Err()` when the request ended (tested by cancelling mid-body).
- Item 7: two new rows (a real provider's concurrent-request 409; the webhook never clears `checkout_url`).

## Closed earlier (2026-12-15, step 5 build step 3: final fixes, 8 items)

Evidence: `go vet ./...` clean; **all 20 packages pass under `-race`** against the dev database and both Redis servers (then `checkout` and `config` again under `-race` after the log assertions were added). **14 mutations, 14 caught**: unstarted payments counted, nothing counted, 408 / 425 / 429 / 5xx as refusals, 599 as unexpected, the refusal logged as failed when it wasn't, the other call's page not logged, the old message, the log written inside the transaction, DELETE not logging, the failed ID lost, `https://` without a host accepted.

- Item 1 (the owner chose (a)): `CountHoldPayments` counts only payments with a `checkout_url`; ones failed without a page stay failed but don't count. `TestUnstartedPaymentsAreNotAttempts`: four PATCH-failed unstarted payments (over the limit of 3), then `POST /payments` starts one; the same after four refusals. `TestStartPaymentRefusedSession` now expects the refusal kept, not counted. D7 and 5.5b updated. `POST /payments` has **no bucket of its own** (per-client limit only): new row.
- Item 2: 408, 425, 429 and 5xx (500 to 599) → `ErrProviderUnavailable` (503, pending kept); only other 4xx are refusals; the dead `>= 500` condition is gone (the switch's cases are now disjoint); `(*ProviderRefusedError).Error` documented. `TestHTTPProvider`: 408, 425, 599, a 400 refusal.
- Item 3: the refusal's 409 `payment_not_started` says "Your hold is still yours; it may have been extended. Try again or release it."; the extension is kept. The other `payment_not_started` (the hold changed or released while the page was opening) keeps its own message, since that hold may be gone.
- Item 4: `refuseWhilePaying` returns the failed payment's ID; PATCH, PATCH past expiry, DELETE and `POST /holds`' stale hold log it after their commit (`logUnstartedPaymentFailed`), so a rolled-back attempt logs nothing (PATCH past expiry logs once, not twice: tested). `refused()` logs "the payment failed" only when it did; otherwise that another call's page was returned, or that a change to the hold had already failed it (tested with `captureLogs`).
- Item 5: the presale code counted before `payment_in_progress` in `PATCH` is documented as intended (5.5b, D8 bullet).
- Item 6: D9 and the "cancel payment" row say *in progress* (pending with a `checkout_url`); 5.5b's `TestStartPaymentProviderDown` line says an unreadable answer is the 500.
- Item 7: `TestLoadPayments` refuses `https://` (dev and production) and `https:///sessions`; `TestPatchWhileTheSessionOpens` (the same hook as `TestReleaseWhileTheSessionOpens`): the PATCH goes on, the payment fails, the page is never stored or returned, the hold keeps both tickets.
- Item 8: `pageAlreadySettled` → 200 for a succeeded payment, added to the build step 4 row.

## Closed earlier (2026-12-14, step 5 build step 3: its review)

Evidence: `go vet ./...` clean; **all 20 packages pass under `-race`** against the dev database and both Redis servers. **19 mutations, 18 caught**; the survivor is equivalent (the lifetime's "under `HOLD_DURATION`" reported only when "over 2h" didn't fire: both can't happen at once). One mutation (failing a refused payment that already had a page) first survived; `TestStartPaymentRefusedAfterAnotherCallsPage` now catches it. The generated code was regenerated and compared after the mutations: unchanged.

- Call 1a: a provider refusal (any 4xx but 429, `ProviderRefusedError`; since the final fixes, 408 and 425 are "unavailable" too) fails the payment, only while pending without a page, counted as an attempt (changed in the final fixes: no longer counted) → 409 `payment_not_started`, the hold usable (`TestStartPaymentRefusedSession`). This also covers a hold at `HOLD_MAX_LIFETIME` (fakepay refuses a session already over, `TestHTTPProviderAgainstFakepay`): the old row "a hold near `HOLD_MAX_LIFETIME` gets a very short checkout session" is closed by it.
- Call 1b: a $0 hold → 409 `free_order_not_supported`, nothing stored (`TestStartPaymentFreeHold`). New row: free orders that skip the provider.
- The API refuses to start when `PAYMENT_PROVIDER_URL` is set and `PAYMENT_PROVIDER_API_KEY` is empty, in every environment (`TestLoadPayments`).
- "In progress" = pending with a `checkout_url`, on all four paths (PATCH, DELETE, PATCH past expiry, `POST /holds`' stale hold); a pending payment without one is failed in the same transaction and the path goes on (`refuseWhilePaying`, which now locks the payment row under the hold's; `TestUnstartedPaymentDoesNotBlockTheHold`, five subtests). `SetPaymentCheckoutURL` writes only while pending; a page that arrives too late → 409 `payment_not_started` (`TestReleaseWhileTheSessionOpens`, the DELETE vs `POST /payments` race).
- Call 3: the session ends with the hold, no margin; D6 notes a real provider's clock. New row for a real provider.
- Call 4: `POST /payments` on a hold whose payment succeeded → 200, in build step 4 (D7). New row.
- Fixes: `SetPaymentCheckoutURL` requires `payment_status = 'pending'` and "the first URL stands" is tested (B18, `TestStartPaymentFirstPageStands`); the lifetime checks are separate `if`s (a new case with two problems at once); `REQUEST_TIMEOUT` > the provider's 5 s + 2 s (`config.PaymentProviderTimeout`, passed to `NewHTTPProvider`; `500ms` and `7s` now refused); `PAYMENT_PROVIDER_URL` must be https in production; fakepay's `FAKEPAY_DISABLE_AFTER` ≤ `RETRY_WINDOW` − `RETRY_MAX` (`8m` accepted, `8m1s` refused with the defaults); `TestStartPaymentCallsTheProviderWithoutTheLock` records the first error and that the call happened (B25); `TestNewPaymentsPolicy` (B22); `TestPaymentsHandlerProviderAnswers` (503 + `Retry-After: 5` over HTTP, no cause in the body); a comment on `GetEndpointDisabled`.
- `TestPatchRacingStartPayment` now has three outcomes (PATCH first; the page first, PATCH 409; PATCH in between, the payment failed and `POST /payments` 409), each checked against the seats held.

## Closed earlier (2026-12-14, step 5 build step 2: fakepay's second review, 15 items)

Evidence: `go vet ./...` clean; **all 20 packages pass under `-race`** against the dev database and both Redis servers (fakepay twice more on its own). **19 of 19 mutations caught** (one first broke the build instead of the test, rewritten to keep its parameter, then caught). The dev database already had the rewritten fakepay migration (`deliver_until`, `held_until`); nothing was pending. Docker's engine hung during this round (Postgres accepted connections but answered nothing); Docker Desktop was restarted at your request.

- **Call 1:** `FAKEPAY_DISABLE_AFTER` (5m): disabled at the first failed delivery more than that after `failing_since`; any 2xx clears it; `LoadConfig` refuses `DISABLE_AFTER >= RETRY_WINDOW`; re-enabling manual. Tests: `TestFailingEndpointIsDisabledAtTheFirstRetryAfterDisableAfter` (the default waits, time moved by `elapse`: disabled exactly at the first failed retry past 5 min, the event still inside its window), `TestEndpointDisabledAfterFailingForDisableAfter` (a success resets; exactly 5 min is not yet past), `TestLoadConfigDisableAfterInsideTheWindow`.
- **Call 2:** a simulated failure whose retry would land at or after `deliver_until` sends for real (the claim returns `deliver_until` and its own time). Test: `TestDeliveryKnobs` with `RETRY_BASE=1m`, five failures asked for: three simulated, then a real send, delivered.
- **Call 3:** a shutdown-cut send gives its claim back (`ReleaseClaim`: unclaimed, due now). Test: `TestDeliveryCutOffByShutdownRecordsNothing`, then past its window it is sent and delivered, not exhausted.
- **Item 4:** `CreateSession` looks the reference up first (`TestCreateSessionRetryAfterItsExpiry`).
- **Items 5 to 10:** resend → 409 `endpoint_disabled` (`TestResendEvent`); the recording queries and `ReleaseClaim` match `claimed_at` (`TestRecordingNeedsTheClaim`); `expire-sessions` on `jobs.RunScheduled`; a 2xx on a settled event still `EndpointSucceeded` (`TestRecordingOnASettledEventChangesNothing`); counts added after the commit; `Verify` skips empty parts (`TestVerify`: a trailing and a doubled comma, `,,` alone still malformed).
- **Tests 11 and 12:** every `DeliverDue` call has a deadline (`bounded`: it caught my own new test, whose 10 s send timeout didn't fit the run, as `More` instead of a hang); M20 (invalid bytes between characters), M28 (a key with `+`, `/` and padding), M38 to M40 (a resend resets attempts, `fail_first`, `held_until`), M41 (a leased claim past its window isn't swept), each caught by its mutation.
- **Docs 13 to 15:** the local CLAUDE.md's fakepay line; api-design 5.5 (the table, the stale `held_back` and test names, "31 s" true for the defaults only, a "Second review" paragraph) and 5.6 (`FAKEPAY_DISABLE_AFTER`); `.env.example`; the `TestLogoutWithTheCacheBreakerOpen` row above.

## Closed earlier (2026-12-14, step 5 build step 2: fakepay's first review, 25 items)

Evidence: `go vet ./...` clean. `internal/fakepay` and `internal/platform/webhooksig` pass under `-race`, twice in one run and four times in another, against **a throwaway Postgres 17** (`tm-verify-pg`, port 5434: every migration's Up part, ours and fakepay's; removed afterwards). The other 19 packages pass under `-race` against the dev database and both Redis servers. The rewritten second fakepay migration was also checked there: Down from it, Down from its first draft with a row in the outbox (the dev database's state), and Up again, which backfilled `deliver_until` on that row. **32 of 32 mutations caught**, after two tests were strengthened and three added; each one restores a bug the review named, or breaks a new rule. End to end with the binary on the throwaway database: a merchant answering in 1.2 s, over the old 500 ms run deadline, got the event once, recorded as delivered (200, 1205 ms); a second instance on the same port exited with `listen: … bind` and left endpoint 1's URL unchanged.

- **Calls 1 to 3:** `hold_back_seconds` (0 to 3600, then sent anyway; `outbox.held_until`); retries until `FAKEPAY_RETRY_WINDOW` (10m), each wait at most 2 min (`FAKEPAY_RETRY_MAX`), a last attempt at the window's end; the endpoint disabled only after failing for longer than the window (`endpoints.failing_since`), `POST /endpoint/enable` and `POST /events/{id}/resend` behind the API key; `DecodeSecret` in `webhooksig`. Tests: `TestDeliveryRetriesUntilTheWindowEnds`, `TestDeliveryWindowStopsUnrecordedAttempts`, `TestEndpointDisabledAfterFailingForTheWindow`, `TestResendEvent`, `TestDeliveryHeldBackIsSentWhenItsHoldEnds`, `TestDecodeSecret` (moved), `TestRouter`.
- **C1:** `fakepay.RunDelivery` on `jobs.RunScheduled`, each run the send timeout + 5 s; `DeliverDue` claims only while a whole send fits; only the parent's cancellation is the shutdown; a run ending on its own deadline returns nil (`More`). Tests: `TestRunDeliveryWithASlowMerchant` (the real wiring, an 800 ms merchant; fails with the old 500 ms deadline), `TestDeliveryRunDeadline`.
- **Items 5 to 7:** `storableText` (`TestStorableText`: gzip bytes, a NUL, a 2- and a 4-byte character cut at byte 2048, 2 KB of invalid bytes; `TestDeliveryStoresABinaryAnswer` end to end on Postgres); `fail_first_deliveries` at most 5 (handler and a CHECK); the knob seconds checked as integers (`9223372036854775` and the int64 maximum refused).
- **Items 8 to 18:** the pending guards (`TestRecordingOnASettledEventChangesNothing`); recording within 5 s after the shutdown; `amount_cents` > 0; the outcome in the service; `EnsureEndpoint` one upsert on ID 1 (the sequence set past it); `net.Listen` first; the disable warning only on the change; the lifetime check in the service (`TestCreateSessionExpiry`); case-insensitive `Bearer`; `sessions_open_expiry_idx`; helpers that never lock others' rows (the deliverer, the expiry job and `makeDue` work on one endpoint; `TestDeliveryStaysOnItsEndpoint`, `TestExpireDue`).
- **Test gaps 19 to 22:** M18 (`TestDeliveryAnsweredDuringShutdownIsRecorded`, through a test-only `afterSend` hook); `TestClaimLeasesOneEvent`'s comment and 5.5 now say its catch depends on the plan; `TestExpireDue` runs over three batches; the knob bounds in `TestRouter`.
- **Docs 23 to 25:** the stale "dev database still needs fakepay's migrations" line removed (they were applied 2026-12-14); 5.3 notes that the "two deliveries at once" race test stays in-process; 5.5 has a table of the event types, endpoints, delivery, endpoint health and knobs; `.env.example` has the new keys. The project CLAUDE.md (local) records that fakepay calls sqlc directly, without a repository layer.
- **Found while testing:** a failure that starts a run set `disabled` to NULL (`false OR NULL`): `COALESCE`.
- **Claude's calls** (details in api-design 5.5 "Review of build step 2"): the window counts from when an event is first due, not from `created_at` (a 60-minute delay or hold-back would otherwise exhaust an event before its first attempt with a 10-minute window); only an event claimed and never recorded, or one waiting on a disabled endpoint, is exhausted unsent; the uncommitted second migration was edited rather than a third added.
- **The dev database needed the rewritten migration** (down, then up): done 2026-12-14. The old endpoint row from the first end-to-end run stays (unused); fakepay's own is now ID 1.

## Closed earlier (2026-12-14, step 5 build step 2: fakepay)

Evidence: `go vet` clean; `internal/fakepay` passes under `-race` against **a throwaway Postgres 17** (`tm-verify-pg`, port 5434: every migration, ours and fakepay's two, the seed, fakepay's second migration down and up again; removed afterwards); every other package (19) passes under `-race` against the dev database and both Redis servers. 15 of 15 mutations caught (after the tests below were fixed); the claim regression caught with the old query. End to end with the binary: a session created and paid, the webhook received, the signature checked independently.

- Built: `cmd/fakepay`, `internal/fakepay`, `internal/platform/webhooksig`, fakepay's sqlc entry and second migration (the knobs); details and *Claude's calls* in api-design 5.5 "Built (build step 2)". `.env.example` has the `FAKEPAY_*` keys.
- Found by the tests, fixed: **the claim leased every due event while returning one** (a `FROM` subquery rescanned per outer row; now a `MATERIALIZED` CTE; `TestClaimLeasesOneEvent`).
- Found by mutations, fixed: three tests didn't check what they claimed. The shutdown test couldn't tell recording from not (recording now runs with `context.WithoutCancel`, so a send the merchant answered is recorded; only a cut-off send records nothing); the redirect test's 302 had no `Location` (now one leading to a 200); the disable test's numbers came out the same with or without the reset (now 2 failures, a success, 2 failures: still enabled).
- **The `C:` drive was full** (43 MB free) during the run: the linker failed. Claude removed its own leftovers only; the run used Go temp and cache folders on `D:\gotmp-claude`, which a safety check kept Claude from deleting afterwards: delete it by hand.

## Closed earlier (2026-12-14, step 5 build step 1)

Evidence: `go vet` clean; every package passes under `-race` (18 of 18) against **a throwaway Postgres 17** (`tm-verify-pg`, port 5434: every migration's Up part, ours and fakepay's, the seed, then both new migrations' Down and Up again; removed afterwards) and both Redis servers. The dev database needs `goose up` and fakepay's migration (`goose -dir db/fakepay/migrations -table fakepay_goose_db_version postgres "<url>" up`), then the seed reset, before its database tests pass. Mutations: `FreeAllHoldTickets` without its `held` filter → both new tests fail (the query test; DELETE, the worker and the POST expiring a stale hold); `FreeHoldTickets` without it → the query test fails (a PATCH naming the sold ticket is refused earlier, 400 `tickets_not_in_hold`, a second guard, tested too).

- The step 5 plan written into api-design ("Step 5 design", agreed 2026-12-13), replacing the draft.
- The open-items row "a test that freeing a hold's tickets never touches a sold ticket" closed: `TestFreeingNeverTouchesASoldTicket` (internal/db: both freeing queries, the sold ticket still pointing at the hold, named by ID or not) and `TestFreeingAHoldNeverTouchesASoldTicket` (checkout: DELETE, the expiry worker, a POST expiring the stale hold, a PATCH).
- Migration `20261213120000_payments_checkout`: `payments.checkout_url`, `session_expires_at`, `paid_at`; `payment_events` (`UNIQUE (provider_id, provider_event_id)`, `payment_id` nullable); `payments_pending_expiry_idx`; the `fakepay` provider row (and in the seed, which empties the table). Test: `TestPaymentEventsStoredOnce`.
- Corrected from the attached SQL, mechanically: the real column names (`payment_providers.provider_id` and `provider_name`, `payments.payment_id` and `payment_status`), `payment_event_id` as the key (the schema's `<table>_id` style), `ON DELETE RESTRICT` as elsewhere.
- **Left out: `payments_pending_hold_idx`.** `payments` already has two indexes on `hold_id` (`payments_hold_id_idx`, and `payments_one_live_per_hold_idx` WHERE pending or succeeded); `EXPLAIN` of `WHERE hold_id = $1 AND payment_status = 'pending'` uses the live-payment index (Postgres proves the predicate). A third would only slow writes. Add it back if you prefer it anyway.
- fakepay's migration `db/fakepay/migrations/20261213120000_fakepay_init.sql`: schema `fakepay`, the attached tables, names schema-qualified instead of `SET search_path` (a session setting would outlast the migration on goose's connection), its own goose version table in public (goose creates it before the schema exists).

## Closed earlier (2026-12-11, step 4 build step 8: step 4 complete)

Evidence: the full Postman run on a fresh seed (the owner reloaded it, `goose up` included): 80 requests, 417 assertions, 0 failures; no ERROR in the API's log; afterwards the run's one hold is released and every ticket of the seed available again. The API ran with `CORS_ALLOWED_ORIGINS=http://localhost:5173` and the limits Redis, set for the process (`.env` untouched; a random `RATE_LIMIT_KEY_SECRET` made for it and never written down).

- Build step 8: the Postman Holds folder (29 requests, the four choices agreed 2026-12-11: the main flow plus the errors visible from outside; fans signed up per run; every hold released; expiry and rush in the Go tests); the event page's hold terms checked (`rush` a boolean, `hold_duration_seconds > 0`); the collection's run notes (9 signups a run). Details in api-design 4.11 step 8.
- Found while running it, fixed in the collection: the Postman CLI sends the stored session cookie back (alone, or after a request's own `Cookie`), so fan B's signup ended fan A's session. A root script now empties the cookie jar before every request, for the URL with its variables resolved (the first attempt, with `{{base_url}}` unresolved, cleared nothing; checked against a local echo server both times). The two failed runs dirtied the dev data; the owner reset it each time.

## Closed earlier (2026-12-11, step 4 build step 7, the fourth review)

Evidence: `go vet` clean; every package passes under `-race` (18 of 18) against **a throwaway Postgres 17** (`tm-verify-pg`, port 5434: every migration's Up part, the seed, then both new migrations' Down and Up again over the seeded data, `btree_gist` left in place by the Down; removed afterwards) and both Redis servers; the dev database needs `goose up` (the format migration) before its database tests pass. 7 of 7 mutations caught (M11: the key whose attempt failed refunded too; M12: refunds stopping at the first failure; the dates' fallback only when both are missing; no presale fallback; no held public window open now; a later public window before an open held one; a failed reset not refunded).

- Presale codes, option (a), strict: migration `20261211120000_presale_code_format`, the CHECK `presale_code ~ '^[A-Z0-9-]{1,100}$'`; the holds keep trimming and upper-casing what fans type. The seed already complies (`METALLICA26`); one checkout test stored `Fans2026` and now stores `FANS2026` (the fan still types ` fANS2026 `). Test: `TestPresaleCodeFormat` ('VIP' + tab, ' VIP', 'vip', '', a non-breaking space after and before, a space or underscore inside, a dotted capital I, 101 characters refused; 100 allowed). api-design 4.6 corrected (the constraint compares codes already stored in that form).
- Call 1: `not_yet_on_sale`'s dates fall back to releases with no tickets yet one at a time (the reviewer's case: `presale_at` from R1 with tickets, `on_sale_at` from R2 with none yet, the price from R1).
- Call 2: beside a presale (and `all_held` falling back to presale), `on_sale_at` is a public window open now whose tickets are all held before one opening later (the reviewer's case).
- The reset-then-refund race: accepted and documented (`checkPresaleCode`, 4.5 step 5): it needs the release's right code, and codes are unique per release.
- Fix 3: the reset failure's WARN is throttled (`presaleResetFailures`, once per 10 s); the comment says `LockoutFallback.Reset` tries `redis-limits` even during the cool-down, so an outage fails every reset (the attempt then given back).
- Fix 4: the first migration's Down leaves `btree_gist` (an edit to a committed migration's Down only, as asked; no database ran it except the throwaway).
- Fix 5: comments: `ListEventReleaseStock` (rule 5, sqlc regenerated), the api-design `sale_status` bullet already had the new rule 5; `expiry.go` (only a short batch makes a failing run complete); `checkPresaleCode` (the `Reset` exception named).
- Fix 6: `TestPresaleStoreFailureRefundsTheCountedKeys` (M11: the fan club's count starts at one earlier failure and stays 1), `TestPresaleRefundFailureRefundsTheOthers` (M12).
- Not closed: step 4 stays in progress until build step 8 (the Postman Holds folder, docs, the full run) is discussed and done.

## Closed earlier (2026-12-10, step 4 build step 7, the third review: decision 1 and fixes 2 to 8)

Evidence: `go vet` clean; every package passes under `-race` against **a throwaway Postgres 17** (container `tm-verify-pg`, port 5434: every migration's Up part applied with psql, the new one's Down and Up again over data, the seed loaded; removed afterwards) and both Redis servers; the dev database needs `goose up` and the seed reset before its tests pass. 13 of 13 mutations caught (a short batch with a failure left incomplete; a failed reset not refunded; no refund when the store fails on the second key; the spin wait from the oldest hold; no tickets yet only when later; `on_sale_at` from any open public window; `presale_at` from the earliest presale ever; a `sold_out` date; the `not_yet_on_sale` price with no-tickets releases; no fallback to no-tickets releases; dates from any later window; `all_held` always like presale; a partial match's refunds dropped).

- Decision 1: a presale code belongs to one release of its event (instead of a per-event ceiling). Enforced by migration `20261210120000_presale_code_per_release`: `release_windows.event_id` with a composite foreign key, and the exclusion constraint `release_windows_presale_code_one_release` (`btree_gist`; codes compared as `upper(btrim(code))`). *Claude's call:* the constraint rather than a trigger or an application check. Trade-off recorded in 4.6: a presale over several releases hands out one code per release. The seed already complies (one code), with a comment; the test fixtures now give `event_id`, and `availability_db_test` gives its second presale its own code. Test: `TestPresaleCodeBelongsToOneRelease`. Step 6 noted (Deferred work).
- Fix 2: the event page's dates follow the status (`saleDates(status, …)`); the `not_yet_on_sale` price range from the same releases as its dates (public and presale, replacing public first). *Claude's calls:* `all_held` (left out of the list) mirrors its price range, like `on_sale` or `presale`; a window already open gives no "next" date. Test: `TestEventPageDatesFollowTheStatus` (the lead's `presale_at` case, the `sold_out` with a date to come, the reviewer's R1/R2). Postman's concert test now expects `presale_at` null.
- Fix 3: a release with no tickets yet counts toward `not_yet_on_sale` with its window open now or later (`TestSaleStatus`, `TestEventPageAllHeld`).
- Fix 4: a right code whose `Reset` fails gives the attempt back (`TestPresaleResetFailureGivesTheAttemptBack`: count 2, not 3); `refundPresale` tries every release and logs each failure with its event and release.
- Fix 5: a short batch marks the expiry run complete even when a hold failed (`TestExpirerSkipsAFailingHold` checks a stale count is forgotten).
- Fix 6: `TestPresaleStoreFailureRefundsTheCountedKeys` (the store failing on the second release: 500, the first's attempt given back); `TestCreateHoldSpinLimit` spreads `ended_at` (10 to 50 minutes, then a sixth at 5 → 20 minutes, where the oldest would say 10 and the newest 55).
- Fix 7: the "presale code locked" warning names the `release_ids`.
- Fix 8: 4.1 says "per fan, event and presale release"; "fail closed" reworded (4.5 step 5, `checkPresaleCode`): a `redis-limits` outage falls back to memory, as for login, and only a store error past it fails a request.
- Anti-spinning counting holds, not time held: kept for Phase 1; revisit with Turnstile (Deferred work).

## Closed earlier (2026-12-10, step 4 build step 7, the second review)

Evidence: `go vet` clean; every package passes under `-race` against Postgres and both Redis servers; 4 of 4 mutations caught (an unfinished run keeping the counts of the holds it didn't skip, as before: `TestExpirerTriedHoldEndsItsSkipSeries` fails with "count 4 kept" and the hold reported stuck; a hold the run was stopped on counted as tried: `TestExpirerStopDuringAHoldKeepsItsCount`, added after this mutation survived; `on_sale_at` without the release filter: 2 cases of `TestEventPageOnSaleAtSkipsSoldOutReleases` fail; the filter without "no tickets yet": its R1 case fails).

- Fix 1: expiry skip streaks. Each run records the holds it tried; a tried hold it didn't skip (expired, found extended or ended, failed) loses its count even when the run is unfinished. Before, an unfinished run kept the count of every hold it didn't skip, so a hold found extended carried its old count into a new series and could be reported stuck after one skip. A hold the run was stopped on wasn't tried: its count is kept. A test hook (`Expirer.beforeExpire`, nil in production) runs before each hold. Tests: `TestExpirerTriedHoldEndsItsSkipSeries` (4 skips, an unfinished run finding the hold extended, then one skip → count 1, not stuck), `TestExpirerStopDuringAHoldKeepsItsCount`. Docs: 4.8, `ExpirySkipWarnAfter`, `ExpireDue`.
- Fix 2: `on_sale_at` for `not_yet_on_sale` uses only the public windows of releases rule 5 counts (`unsold`: available or held tickets, or none yet), the filter `saleStatus` now shares. The reviewer's case: R1, sold out, with a public window in 2 days, and R2, with tickets, in 5 days → 5 days (was 2). Test: `TestEventPageOnSaleAtSkipsSoldOutReleases` (that case, R1 with no tickets yet, R1 held, only a presale left → null). Docs: the event page fields, 4.6.
- Fix 3: the presale lockout is described as "per fan, event and presale release" in `UpdateHold`'s doc comment, `presaleFan`'s doc, `HoldPolicy` and `Service.presale`, `cmd/api/main.go`, `.env.example`, and api-design build step 7 (keys `<user>:<event>:<release>`).

## Closed earlier (2026-12-10, step 4 build step 7 and its review)

Evidence: `go vet` clean; every package passes under `-race` against Postgres and both Redis servers; build step 7: 17 of 17 mutations caught; its review: 8 of 8 (a refund instead of the reset, caught by the concurrency test alone 2 of 2 runs once its store holds both attempts until both are counted, where the first version missed it 3 of 3; a partial match counted; no `release_ids`; one key per event; a code matching none not counted; a locked release's request keeping the others' attempts; `Peek` ignored for a missing code).

- Built: `RATE_LIMIT_HOLDS` (20/1m per user, POST and PATCH one bucket, `httpx.ByUser`); anti-spinning (`HOLD_SPIN_LIMIT` 5/1h, POST after the stale hold's expiry, `HoldSpinRetryIn`, 429 `hold_limit`, Retry-After from the limit-th most recent); the presale lockout (4.5 step 5). The calls accepted: Retry-After from the limit-th most recent; the spin period 1s to 24h; anti-spinning POST's alone; the holds rate limit failing open.
- Fix 1: a right code resets the count instead of giving one attempt back (`TestPresaleRightCodesAtOnceLeaveNoLock`, `TestPresaleLockoutResetsOnARightCode`). Decided with it: codes stay shared and reusable (A), and the count is per fan + event + presale release, so a fan who knows one presale's code can't reset their guesses at another's (`TestPresaleLockoutPerRelease`).
- Fix 2: a code matching some of the request's presale releases but not all → 403 `wrong_presale_code` with `release_ids`, not counted; one matching none counts for each; documented (4.5 step 5) that another presale's tickets are added with PATCH and its code.
- Fix 3: `HOLD_SPIN_LIMIT`'s count 1 to 1000 at startup ("HOLD_SPIN_LIMIT's count must be between 1 and 1000, got 1001"; 1000/1s accepted).
- Fix 4: the `HOLD_SPIN_LIMIT` comments in `config.go` and `.env.example`: the fan waits until the limit-th most recent unpaid hold leaves the period.
- New rows: a per-fan presale purchase limit (step 5); personal per-fan codes (later, optional).

## Closed earlier (2026-12-10, step 4 build step 6, the third review)

Evidence: `go vet` and gofmt clean; sqlc regenerated (`ListEventReleaseStock` gained `total_tickets`; `LockHoldForExpiry` uses `NOWAIT`); every package passes under `-race` against Postgres and both Redis servers; 15 of 15 mutations caught, one after fixing the test it exposed (rule 5 without "no tickets yet", or for every later release; rule 6 only for open windows; no windows → `sales_ended`; `on_sale_at` not moved for `not_yet_on_sale`, or moved to a window that started, a presale, or the last one rather than the earliest: that one was missed until `TestEventPageNotYetOnSaleDate` listed the windows in the other order; the `not_yet_on_sale` range not public first, or without the presale fallback; the `all_held` fallback counting later releases; the total without its layout condition, or not mapped; `SKIP LOCKED` back, or `NOWAIT` removed). After the full run, no checkout fixture was left in the database. The Postman collection was not run (it needs the server and a fresh seed; the owner is reseeding).

- Status rules: the 8 rules (4.6), the first true winning; rule 5 now includes a later window whose release has no tickets yet, rule 6 is "open now or later, all sold", rule 7 no windows, rule 8 every window closed. The stock query returns each release's total (`ReleaseStock.TotalTickets`). Tests: the presale sold everything and the public sale later → `sold_out`; a later window with no tickets yet → `not_yet_on_sale`; every window closed → `sales_ended`; more in 4.6. The `SaleEnded` comment (model.go) and the others updated.
- #2 (a): a `not_yet_on_sale` event's `on_sale_at` is the earliest public window that hasn't started (`nextPublicStart`, `TestEventPageNotYetOnSaleDate`); its price range prefers public releases, like `all_held`.
- #3: `LockHoldForExpiry` locks with `FOR UPDATE NOWAIT`: a locked hold returns `55P03` at once and counts as skipped (`TestExpirerSkipsALockedHold`: skipped, under 400 ms). `TestExpirerReportsAHoldSkippedRunAfterRun` runs twice, the hold's tickets locked and **its row locked**, for 5 runs: in `Stuck` on the 5th either way. The worker's two log lines name locked holds, not only their tickets.
- Cleanup: why `committedFixture`'s cleanup didn't run: it was registered only after `newFixture` returned, and found the rows by the event ID read last; a fixture failing after its rows were inserted (reading its IDs or tickets) left them all behind. **Proven:** with a `t.Fatal` injected right after the insert, the old code left the fixture in the database and the new one left nothing. Now the tag is chosen first, the cleanup registered before anything is created, and it deletes by the tag. What no `t.Cleanup` can cover (a binary killed by `-timeout`): a new "Accepted for now" row. The leftover from the proof was deleted with the fixture's own cleanup statements.
- Minor: `TestEventPageAllHeld` has a sold ticket (and a stage with every ticket sold → `sold_out`); the `all_held` presale fallback leaves out held tickets of releases opening later (`TestPriceRangeFollowsTheStatus`); 4.8's "5 runs in a row" says it counts across unfinished runs (runs stopped before the hold neither count nor break the series) and names the Info line's `skipped` field (also in the `ExpirySkipWarnAfter` comment); the dead `!st.publicOpen` removed; 4.6's "Built" paragraph marks the old rule 7 and `heldPriceRange` as replaced; CLAUDE.md: a finished skip-only run logs Info, a Warn only at the time limit; a new Phase 2 row for the stock query (about 62 ms for 80,000 tickets).

## Closed earlier (2026-12-09, step 4 build step 6, the second review)

Evidence: `go vet` and gofmt clean; sqlc regenerated (only the query's comment changed); every package passes under `-race` against Postgres and both Redis servers; 12 of 12 mutations caught (on_sale priced with presale or later tickets; presale priced with releases that also have a public window, or later ones; all_held without public first, mixing presale in, or without the presale fallback; not_yet_on_sale priced without held tickets, or with empty releases; a cancelled or ended event priced; no windows → sales_ended; "no windows" read per release; the lowest price never lowered). The Postman collection was not run this round (it needs the server and a fresh seed); the concert's expected range is updated to 19900-19900.

- Fixes 1 and 3: the price range follows the status, one rule in Go (`priceRange(status, ...)`, `heldPriceRange` removed): on_sale → available tickets in public windows open now; presale → available tickets in releases with only presale windows open now; all_held → held tickets in public windows open now, else in presale windows open now; not_yet_on_sale → available and held tickets in windows opening later; sold_out, sales_ended, cancelled → null. `TestPriceRangeFollowsTheStatus` (the reviewer's not_yet_on_sale with only held tickets, priced; the VIP presale + Standard public all_held, 19900-19900; each case checks `saleStatus` too), `TestEventPageAllHeldPriceRange` now 19900-19900 and on_sale 1000-1000. The seed concert's page changes from 12950-45000 to 19900-19900 (Postman updated). Documented with `min_price` and in 4.6.
- Fix 2: a published event with no sale windows at all → `not_yet_on_sale`, sale dates and prices null (`TestEventPageWithNoSaleWindows`; `TestSaleStatus`: no windows, no releases, and a held-back release next to a closed one still `sales_ended`). Refusing to publish such an event: a new deferred row for step 6.
- Fix 4: the 4.6 intro and the `ListEventReleaseStock` comment give the 7-rule order; the SQL/Go agreement test mention removed; sqlc regenerated.
- Fix 5: `TestEventPageAllHeldPriceRange` checks the second `EventPage` error with `t.Fatal`.

## Closed earlier (2026-12-09, step 4 build step 6 review)

Evidence: `go vet` and gofmt clean; every package passes under `-race` against Postgres and both Redis servers; 10 of 10 mutations caught (held before presale; later before held; held tickets in a later release counted as all_held; held tickets ignored by "opening later"; closed releases deciding; sold_out without an open window; the all_held price range not used, or counting later releases; the held count without its layout condition; the held count not mapped). The first build's 7 of 7 (2026-12-09) are covered by these.

- Fix 1: `saleStatus` decides by tickets that can be bought now or later, the first rule winning: cancelled, on_sale, presale (placed after on_sale by the owner: the review's list left it out), all_held, not_yet_on_sale, sold_out, sales_ended; closed releases never decide (`TestSaleStatus`, the reviewer's two cases, "tickets left in a closed release decide" replaced). The status exists only in Go, so no SQL/Go pair to compare: `TestEventPageAllHeld` checks the stock query through `EventPage` on the real schema. 4.6 and the `sale_status` list updated.
- Fix 2: `TestEventPageAllHeld` (and `TestEventDataReadsEverything`) take the hold's ID from `INSERT ... RETURNING hold_id` (`newHold`).
- Fix 3: an `all_held` event's price range is its held tickets' in releases with a window open now (`heldPriceRange`, `TestEventPageAllHeldPriceRange`, and the DB test); documented with `min_price`.
- Fix 4: the `SaleStatus` constants in the rule's order.
- Fix 5: `docs/guide/02-request-flows.md` updated (the rule, the price range, line references); `docs/guide/` added to `.gitignore` (the owner's choice: local only).

## Closed earlier (2026-12-09, step 4 build step 5, the third review round)

Evidence: `go vet` and gofmt clean; every package passes under `-race` against Postgres and both Redis servers; 15 of 15 mutations caught (a lock timeout of 0 accepted; the timeout back at 2 s; a stuck hold reported every run, or its count not carried across runs, or a stopped run forgetting the counts it didn't reach; `set_config(..., false)`, a session-wide lock timeout leaking into the pool; the 1 s wait after a run with only skips; a time limit with only skips as an ERROR; no Warn for a stuck hold; the marker and the slide's delete failures unthrottled; "can't serve" replies as answers; the window inclusive of a nanosecond more; a bypassing call without its 200 ms; the markers' `SetMany` with its 2 s).

- Decided: pipeline case (a), documented in the Caching plan and the breaker's comment (Deferred work: checked with k6). Claude's four calls of the second round kept, noted for Phase 2.
- Worker 1: the expiry lock timeout lowered to 500 ms (`TestExpirerSkipsAHoldPastTheLockTimeout` pins it).
- Worker 2: a run reaching its time limit with only skips (Expired 0, Failed 0, Skipped > 0) logs a Warn, not an ERROR, and waits 5 s (`TestExpireHoldsBacklog`, "time limit, only skipped").
- Worker 3: skips are counted per hold across runs, and a hold skipped 5 runs in a row (`checkout.ExpirySkipWarnAfter`) is reported once in a Warn naming it (`TestExpirerReportsAHoldSkippedRunAfterRun`, `TestExpirerSkipCountsAcrossRuns`, `TestExpireHoldsReportsStuckHolds`); a finished run whose only due holds were skipped waits 5 s, not 1 s (`holdExpirySkippedWait`, *Claude's call: the value*; `TestExpireHoldsWaitAndLogging`).
- Worker 4: a lock timeout under 1 ms is refused (`lockTimeoutSetting`, `TestLockTimeoutSetting`).
- Breaker 5: the bypassing calls' failures (the slide's delete, the markers) are logged at most every 10 s (`TestBypassedCallFailuresAreThrottled`); a slide may wait 200 ms during an outage (documented).
- Breaker 6: the dial hook's comment corrected for go-redis v9.23 (dials on a detached context with their own 200 ms); its checks kept, marked defensive.
- Breaker 7: doc comments on `DialHook`, `ProcessHook`, `ProcessPipelineHook`.
- Breaker 8: go-redis's `IsLoadingError`, `IsMasterDownError`, `IsReadOnlyError`, `IsOOMError`, `IsMaxClientsError` instead of the prefix list; `TestCannotServeRepliesOpenTheBreaker` sends each reply from a fake server through the real client (go-redis returns them as its own typed errors; a hand-made reply wrapped in another error is not recognized by its matchers, so the unit cases stay unwrapped).
- Tests: log out everywhere and the password change with the breaker open (`SetMany`, `TestLogoutWithTheCacheBreakerOpen`); the bypass keeps its 200 ms (`TestBypassKeepsItsTimeLimit`, `TestBypassingCallsKeepTheirTimeLimit`); the lock timeout doesn't leak after a commit or a rollback (`TestExpiryLockTimeoutDoesNotLeak`, one pool connection); the 1 s window pinned (`TestBreakerFailureWindowIsOneSecond`).
- Docs: the slowdown reworded in 4.7 and below (mostly Docker on this machine; about 2 ms per hold from the lock timeout's round trip).

## Closed earlier (2026-12-08, step 4 build step 5, the second review round)

Evidence: `go vet` and gofmt clean; every package passes under `-race` against Postgres and both Redis servers; 21 of 21 mutations caught (the bypass ignored; the marker or the slide's delete through the breaker; opening at 1 failure, or ignoring the 1 s window; a pool timeout or a bare deadline counted as a failure; "can't serve" replies as answers; a dial error counted twice; no dial hook, so an unreachable Redis never opens it; the probe outcome without its `defer`, in the cache, `Fallback` and `LockoutFallback`; the opening line throttled; `WarmLayout` reloading after a skipped read; the warmer or the unreadable-entry delete logging skipped calls; a lock timeout as a failure; no lock timeout set; the backlog path with failures; skipped holds missing from the Info line). `TestExpiryWithTheCacheRedisStuck`: 7 to 9 of 1,000 seat clears waited for the stuck Redis (3 to open the breaker, one probe per 5 s); the whole run took 22 to 35 s, Postgres's time: 16 to 20 ms per hold that day against about 6.5 ms earlier, mostly Docker on this machine, about 2 ms of it the lock timeout's extra round trip; so the test counts waiting clears instead of a fixed time.

- Decision 1 (A): the "deleted" markers (logout, log out everywhere, the password change) and the slide's cache delete bypass the breaker (`cache.BypassBreaker`), with their 200 ms limit; `TestLogoutWithTheCacheBreakerOpen` (a real Redis behind a proxy that drops its clients: the breaker open, Redis back, the marker written and the token refused at once; the slide's delete too). The Caching plan corrected.
- Decision 2: pool waits (`ErrPoolTimeout`, `ErrPoolExhausted`, a deadline before a connection) are not failures; 3 failures within 1 s open it; `LOADING`, `MASTERDOWN`, `READONLY`, `OOM` and max clients count. *Claude's call, for review:* go-redis returns the same bare deadline for a call that waited for a dial as for one in the pool's queue, so a go-redis dial hook counts each failed dial once instead; without it, an unreachable (blackholed) Redis would never open the breaker. A call that sees a dial error doesn't count it again. Tuning in Phase 2 (Deferred work).
- Decision 3: the backlog path only when nothing failed; otherwise ERROR with the first failure (`TestExpireHoldsBacklog`).
- Fix 4: the probe's outcome in a `defer` in the cache breaker, `Fallback` and also `LockoutFallback` (the same code path) (`TestPanicInTheProbeFreesIt`, `TestProbePanicReleasesTheProbe`).
- Fix 5: `WarmLayout` returns at a skipped TTL read (`TestWarmingWithTheCacheBreakerOpen`: no Postgres read of the layout).
- Fix 6: no per-call log of skipped calls in the warmer and the unreadable-entry delete (`TestUnreadableEntryDeleteSkippedIsNotLogged`). The slide's delete and the markers (`session_cache.go` 209, 267) now bypass the breaker (decision 1), so they never get `ErrSkipped`: a check there would be dead code, so none was added.
- Fix 7: `calls_not_sent` (was `calls_skipped`); the opening line always written, the still-open lines throttled (`TestBreakerLogs`).
- Fix 8: a 2 s lock timeout per expiry transaction (500 ms since the third round); a hold past it is skipped until the next run (`ExpiryResult.Skipped`), not a failure (`TestExpirerSkipsAHoldPastTheLockTimeout`); documented in 4.8. The failing-hold tests now use `statement_timeout`.
- Fix 9: SKIP LOCKED with batches of 1 and 2; catalog's real write failures still logged (`TestCachedStoreSurvivesAFailedWrite`); `TestRunScheduledRejectsAnInvalidSchedule` has its own 5 s deadline.
- Also: `TestForgetSectionTicketsOnRedis` opens its connection first (it failed once under the whole suite: a first connection slower than 200 ms).

## Closed earlier (2026-12-08, step 4 build step 5 review, the rest)

Evidence: `go vet` and gofmt clean; every package passes under `-race` against Postgres and both Redis servers; 10 of 10 mutations caught (`LockHoldForExpiry` without `SKIP LOCKED`, which hangs `TestExpirerSkipsALockedHold`; the listing without its cursor, which loops on a locked hold; the backlog as an error, without progress, or on another deadline; the stopped error without its first failure; `RunScheduled` without its schedule check; a runner waking every `MinWait`; the worker's clear inside the transaction; the forgetter deleting another key than `SectionTickets` reads).

- Decided: `SKIP LOCKED` now (4.8): a locked hold is skipped this run, not waited for; tested without `SET LOCAL lock_timeout` (`TestExpirerSkipsALockedHold`). *Claude's call:* the listing pages by `(expires_at, hold_id)` within a run, so a skipped hold isn't listed again in it (`ListExpiredHolds` gained a cursor; sqlc regenerated).
- Decided: the seat map's refill race documented in 4.7 next to the failure case (up to 60 s; claims stay correct); closed later by versioned keys (Deferred work).
- Decided: clearing when the commit's result is unknown kept as it is (60 s TTL), documented in 4.7.
- Fix 1: `TestForgetSectionTicketsOnRedis` goes through `CachedStore.SectionTickets` (fill, clear, read from the database again); 4.11's claim corrected.
- Fix 2: a run reaching its time limit after expiring holds logs a backlog Warn and the next run starts after 1 s (`TestExpireHoldsBacklog`).
- Fix 3: the stopped run's error has the counts and the first failure (`TestExpirerStoppedErrorSaysWhatHappened`).
- Fix 4: `RunScheduled` panics on an invalid schedule (`TestRunScheduledRejectsAnInvalidSchedule`).
- Fix 5: the worker's startup warning without `REDIS_URL` says seat caches won't be cleared.
- Fix 6: `TestHoldExpiryTimeLimit`; the wait-bounds test checks its run count; the wake test fails a worker checking every second (it counts runs: 2); `TestSeatClearsHappenAfterTheCommit`.
- Fix 7: doc comments of their own for `ExpiryMinWait` and `ExpiryMaxWait`; `LockHold`'s comment no longer says the worker uses it; CLAUDE.md's worker command.
- New in Deferred work: payments never call the provider under the hold's lock (step 5); versioned section keys and live seat updates over SSE (Phase 2).

## Closed earlier (2026-12-08, step 4 build step 5 review, group 2: the cache Redis's breaker)

Evidence: `go vet` and gofmt clean; every package passes under `-race` against Postgres and both Redis servers; 13 of 13 mutations caught (no breaker at all, which fails the 1,000-hold test; no cool-down; several probes at once; a probe whose caller left keeping the probe slot; an error reply, a cancellation, a short caller deadline or a connection error counted wrongly; skipped calls not counted; an answer not closing it; `Ping` through the breaker; catalog warning per skipped call; a skipped `Get` reporting found). **`TestExpiryWithTheCacheRedisStuck`: 1,000 due holds with the cache Redis stuck expired in 6.5 s** (each call would wait 200 ms without the breaker: over 3 minutes). Design and Claude's calls: `docs/api-design.md` "Caching plan" (the breaker), 4.7, 4.11 build step 5.

- The breaker in `platform/cache` (option B): a timeout or connection error opens it for 5 s, one probe after, misses and the caller's cancellation never count; `Ping` and `RunID` bypass it.
- Every caller unchanged: a skipped call returns what a failed one does (`TestCatalogWithTheCacheBreakerOpen`, `TestSessionsWithTheCacheBreakerOpen`, `TestHoldsWithTheCacheBreakerOpen` each compare the two).
- *Claude's calls, for review:* a caller deadline with less than 50 ms left isn't blamed on Redis; catalog's unthrottled per-call warnings skip `cache.ErrSkipped` (the breaker logs the outage); `Ping`/`RunID` outside the breaker; an answer from any call closes it (like the limits breaker).
- Accepted (api-design "Caching plan"): under an intermittent fault, one timeout skips calls for 5 s although Redis may already answer.

## Closed earlier (2026-12-08, step 4 build step 5: the expiry worker and seat cache clearing, committed `48ae4bc`)

Evidence: `go vet` and gofmt clean; every package passes under `-race` against Postgres and both Redis servers; 16 of 16 mutations caught (no clear after POST's claim, the stale-hold expiry, DELETE, the PATCH's past-expiry expiry or the worker's expiry; PATCH clearing only the claimed sections; a rolled-back claim clearing; the clear on the request's context; the worker expiring without the re-check under the lock, stopping at the first failing hold, listing only one batch; the runner without its minimum wait, or the minimum after a panic; the job's wait 0 with no active hold or after a failure; the forgetter without deduplication). Decisions and Claude's calls: `docs/api-design.md` 4.7, 4.8, 4.11 build step 5.

## Closed earlier (2026-12-08, step 4 build step 4, rush's third review)

Evidence: `go vet` clean; every package passes under `-race` against Postgres and both Redis servers; 11 of 11 mutations caught (the flag read warned after the request ended, the count's and the flag write's warnings skipped after it, no healing of a flag without an expiry, healing at exactly 30 minutes, a 28-minute threshold, the write warned on the read's throttle, `created_at` from the API's clock, `WithHoldTerms` skipping a deadline, logging a cancelled load, a deadline failing the page).

- Call: the "request has ended" guard only on the flag's read; the count's and the flag write's failures always logged (`TestRushCountOutlivesTheRequest`, 4.2).
- `countForRush` stays synchronous: the reply waits at most about 400 ms, only while the cache Redis is slow; documented as the decided trade-off (4.2, its comment).
- `WithHoldTerms` logs every failure but a cancelled load; a lookup past the load's 5 s deadline serves null terms, kept a second, not a 503 (`TestWithHoldTermsLogsAllButCancel`, `TestHoldTermsPastTheLoadDeadline`).
- `TestRushFlagRewrite` asserts the literal 30 and 29 minutes (at least a minute apart) and 29 m ± 1 s; a flag with more than 30 minutes left (no expiry) is rewritten.
- `TestCreateHoldReturnsCreatedAt`; `TestRushFailuresThrottledPerKind` (the read and the write failing, the count working: one warning each).
- Every `UnixNano` fixture name in the tests has a random part (`rand.Uint64`), so parallel runs can't collide.
- Docs: 4.11 names `TestRushFlagRewrite`; CLAUDE.md's `cache/` line lists `CountDistinct`.

## Closed earlier (2026-12-08, step 4 build step 4, rush's second review)

Evidence: `go vet` clean; every package passes under `-race` against Postgres and both Redis servers; 9 of 9 mutations caught (the flag rewritten only when missing, rewritten always, the count on the request's context, a warning after the request ended for the count and for the read, the minute from the API's clock, one throttle shared by two kinds, a failed lookup failing the page, the rush length compared with an invalid HOLD_DURATION).

- Decision A: the rush state stays in the cache Redis, accepted (4.2): losing it costs only fairness; the time rule is the floor.
- Decision (a): `CountDistinct` returns the flag's time left; the flag is rewritten when missing or under 29 minutes left (`TestRushFlagRewrite`).
- The event page survives a failed rush lookup: `rush` and `hold_duration_seconds` null, logged once per 10 s (`TestWithHoldTerms`, `TestGetEventResponse`).
- `countForRush` outlives the request (`context.WithoutCancel`, 1 s), no warning once the request has ended, the flag's read too (`TestRushCountOutlivesTheRequest`); the minute from the hold's `created_at`; one throttled log per kind of failure (`TestRushWithoutRedis`).
- Config: the rush default and the length comparison only against a valid `HOLD_DURATION` (`TestLoadHoldRush`).
- Tests: `TestHoldEndpointsSayRush`, `TestNewServiceChecksThePolicy`, `TestThrottledConcurrent`, the moved comment, `TestRedisTTL`'s cleanup.
- Docs: 4.2, the event page's fields, the neutral `CountDistinct` comment, build step 8's `hold_duration_seconds > 0`.

## Closed earlier (2026-12-06, step 4 build step 4, rush and its review)

Evidence: `go vet` clean; every package passes under `-race` against Postgres and both Redis servers; 9 of 9 mutations caught (counting before the commit, a fan counted twice, the flag only at the rate exactly, the flag always written, a cancelled event looked up, the rush default not the shorter, an equal rush length refused, a third run, the period's edge inclusive).

- Rush built (4.2, 4.11 build step 4): the time rule over any window of the event, `holds.rush` (migration applied by the owner), the event page's terms in the micro-cache's load, Redis failures logged once per 10 s.
- Review: a fan counts only after the claim commits, distinct fans per minute in a HyperLogLog (`TestRushFlagFromDemand`); the flag written whenever at or above the rate and missing (`TestRushFlagWriteRetried`, now part of `TestRushFlagRewrite`); `HOLD_DURATION_RUSH` ≤ `HOLD_DURATION`, default the shorter of 5m and it, an error naming both (`TestLoadHoldRush`); a cancelled event's terms not looked up (`TestWithHoldTerms`); the key `checkout:holdrate:v1:<event>-<minute>`; a table-driven `TestEventInRushPeriod`.
- Build step 3: the re-run limit (`TestUpdateHoldRerunsOnlyOnce`), the PATCH claim's layout condition in the docs, the double-submit rollback regression (`TestDoubleSubmitFirstRollsBackSecondCarriesOn`), the stale `LockHoldForExpiry` comment in a test, this file's date.
- The `TestRedisLockoutCountsAttempts` timeout noted above.

## Closed earlier (2026-12-05, step 4 build step 3, sixth review)

Evidence: `go vet` clean; every package passes under `-race` against Postgres and both Redis servers; 4 of 5 mutations caught (an extended hold expired anyway, no re-run, the hold created after the window re-check, the claim ignoring the layout with a seat of another event's layout); the fifth, `expirePastHold` without its ended check, is equivalent: an ended hold is never past its expiry, so the re-run answers the same 410 from its fresh read (the check saves that run).

- Call 1: `expirePastHold` locks with `LockHold` and re-checks from the fresh state: not found → 404, ended → its 410, past expiry → expired, extended meanwhile → the PATCH runs once more (`TestUpdateHoldRerunsWhenTheExpiryWasExtended`). Step 5's payment row: it refuses to extend a hold already past its expiry.
- Call 2: POST inserts its hold right after re-reading the event; documented in `CreateHold` and 4.4 item 2 (the wait bounded by `REQUEST_TIMEOUT`); `TestDoubleSubmitAnswersHoldExists` with a window closed meanwhile.
- The DB layout case uses a seat of a layout another event uses; the auth body estimate and `TestAuthLargestBodyFits` at 12 bytes per name character; the cleanup deletes `<tag>` and `<tag>-moved` by name.
- Comments: `DecodeJSONMax` (unless invalid JSON comes first), the signup `Validate` (64 KiB), section 3's sentence order, this file's step 4 row; `checkout.sql` and `repository.go` re-wrapped, sqlc regenerated.
- Step 6 row: changing an event's layout is refused with tickets, or moves them in the same transaction.

## Closed earlier (2026-12-05, step 4 build step 3, fifth review)

Evidence: `go vet` clean; every package passes under `-race` against Postgres and both Redis servers; 9 of 9 mutations caught (the count before the hold, no early limit under the lock, the windows before the hold checks, the claim ignoring the layout, expirePastHold always answering expired, trailing excess not routed, each auth endpoint on 1 MB).

- The early `ticket_limit` refusal repeated under the lock after the event's checks, so the order matches (`TestUpdateHoldOrderUnderTheLock`, with the hold checks before the sale).
- Auth bodies (signup, login, `PATCH /me`) at most 64 KiB (`TestAuthBodyLimit`, `TestAuthLargestBodyFits`).
- `ClaimTickets` claims only tickets with a seat in the event's layout (`TestCreateHoldEventMovedToAnotherLayout`, `TestUpdateHoldEventMovedToAnotherLayout`, `TestClaimTickets`).
- Seats in an expired, not yet swept hold count as taken: accepted and documented (`takenElsewhere`, POST's claim, 4.4 item 3); the worker closes the gap.
- POST creates the hold before counting: a double submit gets 409 `hold_exists` naming the hold (`TestDoubleSubmitAnswersHoldExists`).
- `expirePastHold` locks with `LockHoldForExpiry` and answers the hold's state as it then is (`TestExpirePastHoldAnswersTheStateItFinds`, hook `beforeExpire`, Claude's call).
- `TestHoldBodyLimit` asserts at most `maxBodyBytes`+1 bytes read; `DecodeJSONMax` answers `body_too_large` for excess after the value (`TestDecodeJSONMaxUsesItsLimit`).
- Docs: 4.4 (a moved ticket or layout refused by the claim, not seen by the re-reads), 4.5 POST step 8 (the hold before the count) and PATCH, 4.11, the auth body cap (3.x).

## Closed earlier (2026-12-04, step 4 build step 3, fourth review)

Evidence: `go vet` clean; every package passes under `-race` against Postgres and both Redis servers; 6 of 6 mutations caught.

- Gap C (an event cancelled mid-request): decided for step 6 (the sweep, no event lock) and step 5 (payment re-checks the event); both rows above.
- Gaps A/B (a ticket moved to another release mid-request): `ClaimTickets` claims a ticket only while it is still in the release that was checked (`release_ids`), else 409 `tickets_unavailable` (`TestCreateHoldTicketMovedToAnotherRelease`, `TestUpdateHoldTicketMovedToAnotherRelease`, a case in `TestClaimTickets`).
- The order under the lock matches the order before it (the event, the hold checks, the sale).
- `Validate`'s overlap check linear and only for lists within `maxTicketsPerRequest` (`TestUpdateHoldRequestOverlapOfOversizedLists`); hold bodies at most 8 KiB through `httpx.DecodeJSONMax` (`TestHoldBodyLimit`, `TestDecodeJSONMaxUsesItsLimit`). The auth endpoints turned out to have no smaller limit of their own (they use `DecodeJSON`'s 1 MB, and cap the password at 4 KiB after decoding); not changed.
- Tests: the empty check under the lock (`TestUpdateHoldEmptyCheckUnderTheLock`), removing from a cancelled event (`TestUpdateHoldRemoveFromACancelledEvent`).
- Docs: 4.11's PATCH order, "never refused for `ticket_limit`" (4.5, 4.11), 4.4 (committed changes are seen; only time passing is judged at the transaction's start), 4.5 POST step 8 and PATCH (re-reads, the code compared again); build step 7: count wrong presale codes only before the lock.
- Nits: the hooks comments ("its functions are unset in production"), the long comment line wrapped.

## Closed earlier (2026-12-03, step 4 build step 3, third review)

Evidence: `go vet` clean; every package passes under `-race` against Postgres and both Redis servers; 12 of 12 mutations caught.

- Test hooks (`testHooks`, `export_test.go`): `afterHoldRead`, `beforeLock` in PATCH, `beforeCreate` in POST (Claude's call, for review).
- PATCH in POST's order: cancelled before the early `ticket_limit_exceeded` (a case in `TestUpdateHoldChecks`).
- The early limit refusal only when the hold grows; a 3-for-3 swap over a lowered limit passes (`TestUpdateHoldOverALoweredLimit`).
- The past-expiry check under the lock, proven with the hook (`TestUpdateHoldChecksUnderTheLock`).
- The event and the windows re-read in the transaction, PATCH and POST (`TestUpdateHoldChecksUnderTheLock`, `TestCreateHoldChecksInTheTransaction`); a window closing during the wait judged at the transaction's start, accepted and documented (4.4 item 3).
- `hold_would_be_empty` refused early too (`TestUpdateHoldRefusalsLockNothing`).
- The add/remove overlap reported with the list's other problem (`TestUpdateHoldRequestOverlapWithAnotherProblem`).
- The snapshot proven on every run (`TestUpdateHoldReadsOneSnapshot`).
- Docs: the early refusals (4.5, 4.11), the `now()` consequences (4.4), the snapshot mutation note; the hold-ID sequence comment in `TestNextHoldExpiry`.

## Closed earlier (2026-12-03, step 4 build step 3, second review)

Evidence: `go vet` clean; every package passes under `-race` against Postgres and both Redis servers; `TestUpdateAgainstRelease -count=60` (600 races) passes; 7 of 7 mutations caught.

- Rulings: the four calls accepted; GET of a hold of a draft event stays 200, deliberately (documented in `GetHold`, 4.5, and `TestGetHoldOfADraftEvent`); the release of such holds is an open item for step 6.
- PATCH's unlocked reads in one snapshot. Evidence: without it, 2 of 600 races answered `tickets_not_in_hold` instead of `hold_released`; with it, 0.
- Lock flooding: `len(add) > ticket_limit` and added tickets taken elsewhere refused before any lock (`TestUpdateHoldRefusalsLockNothing`; order cases in `TestUpdateHoldChecks`).
- The claim test claims really available tickets (`TestClaimTickets`; mutation "claim ignores the hold" now caught there).
- The probe in the suite: `TestUpdateHoldThatExpiresWhileWaitingForTheLock`, asserting 200 (decided 2026-12-03: keep `now()`).
- `TestLockTicketsDoesNotDeadlock` (two forced plans; removing `ORDER BY` caught).
- The freed-count guard in `UpdateHold` (untestable without a fake: it guards what can't happen).
- `CountTicketsTowardLimit`'s hold side counts only `held` (`TestCountTicketsTowardLimit`, a sold ticket keeping its `hold_id`).
- `Repository.nextHoldExpiry` with `TestNextHoldExpiry` (none active, ended only, the earliest, one already due).
- `openWindow.StartsAt` commented for build step 4; comments fixed (`TestSwapAgainstAnotherFansPatch`, `ClaimTickets`: its hold check relies on the caller holding the hold's lock; `api-design.md` 4.4 item 3).

## Closed earlier (2026-12-03, step 4 build step 3 review)

Evidence: `go vet` clean; every package passes under `-race` against Postgres and both Redis servers; 15 of 16 mutations caught, the 16th (removing `LockTickets`) equivalent and explained in `docs/api-design.md` 4.11, build step 3.

- Decision (a): a ticket whose seat isn't in the event's layout is 400 `tickets_not_in_event`, in POST and PATCH. Tests: `TestCreateHoldTicketsNotInEvent`, a `TestUpdateHoldChecks` case.
- PATCH's order: ended or past expiry → 410 first (the expiring still done, in its own transaction); `tickets_already_in_hold` (and `tickets_not_in_hold`) before the sale-window and presale checks; a draft event → 404 as in POST. Tests: the order cases in `TestUpdateHoldChecks`.
- `ticket_limit` refuses only a change that makes the hold bigger. Test: `TestUpdateHoldOverALoweredLimit`.
- One sorted `LockTickets` of added ∪ removed before any change. Test: `TestSwapAgainstAnotherFansPatch` (deadlock retries counted: none; locking only the added tickets gives 14-15 in 30 rounds); `TestSwapAgainstOverlappingClaims`.
- `FreeAllHoldTickets` / `FreeHoldTickets` (a no-op for an empty list); `ClaimTickets` requires an active hold of the event (DB test).
- `CountTicketsTowardLimit`: two indexed counts summed; `NextHoldExpiry`: the earliest `expires_at` only.
- Tests: Postgres's clock (`TestHoldsUsePostgresClock`); the re-check under the lock (`TestUpdateHoldRechecksUnderTheLock`); race tests use new fans each round (independent of the anti-spinning limit).
- The repository keeps `section_id` and `starts_at`.
- Docs: 4.5 and 4.11 item 3 ("ended or past expiry → 410", every error code listed).
- The leftover fixture `holddnb6x10hedtk` (event 4615 and its 6 users) deleted; so was `chkdnb8u0ubng00`, left by a test run killed during the mutation checks.

## Closed earlier (2026-12-01, build step 9: step 3 complete)

- The full Postman run on a fresh seed (the owner reloaded it): 51 requests, 270 assertions, 0 failures; no ERROR in the API's log.
- Untested `MarkDeleted` failing after a password change: `TestPasswordChangeWhenMarkingDeletedFails` (the change is made, the failure logged at WARN, a cached copy of an old session still answers until its entry expires: the accepted risk, now pinned).
- `PATCH /me` through the real router: `TestMeThroughTheRouter` (401, CheckOrigin's 403, a name change without a cookie, a password change with a new cookie ending the old one). A 401 can't prove `RequireUser` is on the route (the handler answers 401 too; moving `/me` out of the group passed it), so `TestProtectedRouteDuringASessionOutage` checks `/me` answers 503; that mutation fails it now.
- `docs/api-design.md` 3.8 lists the files as built; build step 9 marked ✓.

## Closed earlier (2026-11-30, build step 8)

- The worker's `session-cleanup` job: `auth.SessionCleaner`, batches of 1,000 with no pause and no cap per run, expired sessions deleted at once (options 1A, 2A, 3A, 6A); every `SESSION_CLEANUP_INTERVAL` (default 1h, 1m to 24h; 5B). One Info line per run that deleted something (4A); errors always logged at ERROR, with the count deleted before them.
- Review fixes (2026-11-30):
  - The job starts last in the worker, after every setup step that can fail (a later failure closed the pool under a running DELETE). Not testable as a unit; the comment says why.
  - `ORDER BY expires_at` in `DeleteExpiredSessions`: each batch walks the index. Evidence: `EXPLAIN ANALYZE` on 300k sessions in a rolled-back transaction, an index scan to pick the batch, the primary key to delete it, about 5 ms; without the order, a sequential scan to pick it. The query comment no longer says the DELETE can wait for a sliding session (SKIP LOCKED skips it; the DELETE's own expiry check stays as a safeguard).
  - A run ends only on a batch deleting none (`TestSessionCleanerGoesOnAfterAShortBatch`); the cutoff is read once (`TestSessionCleanerReadsTheCutoffOnce`); a batch cut off by the deadline says "stopped" (`TestSessionCleanerCutOffMidBatchSaysStopped`).
  - Clocks: every server keeps its clock synced (NTP), documented on `SessionCleaner` and in build step 8.
  - `cmd/worker` has tests: `TestCleanSessionsLogging`; both jobs' Info lines carry `job=`.
  - `MarkDeleted`'s comment covers the unknown commit and the rollback; the rollback side effect (every device of the fan logged out for up to 5 minutes when cancelled between the delete and the commit) is accepted and written in 3.5.
  - The refund table has "hashing busy at the re-check: counted".
  - Evidence: 6 mutations (stop on a short batch, "failed" when cut off, the cutoff per batch, a refund at the re-check, a log line on an empty run, no `job=`), each caught; `go vet` clean, every package passes under `-race`.
- Second review fixes (2026-12-01):
  - Two stale comments in `internal/db/auth_queries_test.go` (a run ends on a batch deleting none; the cleanup skips the locked row, the DELETE's own expiry check is the safeguard).
  - The measurements labelled before and after the fix, in the query comment and build step 8. The scan before the fix: the review saw a bitmap heap scan over every expired row, our run a sequential scan; both are written down, since the plan depends on the data and neither was bounded by the batch.
  - The logged count can be up to one batch short when the deadline cuts a batch off; noted on `DeleteExpired` and in build step 8.
  - Documented: a huge backlog slows batch by batch while a long transaction blocks vacuum (the review's 600k rows: 23 ms to about 1.1 s a batch, 520 s in all).
  - `SKIP LOCKED` is now proven: `TestDeleteExpiredSessionsSparesASessionExtendedMeanwhile` requires the cleanup to finish while the slide holds the lock. Evidence: removing `SKIP LOCKED` fails it.
  - The cleaner tests touch only their own rows (sessions expiring in 1990, the cutoff just after), so they can't lock another package's committed rows; their counts are exact now.
  - "Stopped" only when the error is the cancellation itself (`errors.Is(err, ctx.Err())`). Evidence: `TestSessionCleanerFailureNearTheDeadlineSaysFailed`, which the old rule fails.

## Closed earlier (2026-11-30, the final password-change limits)

Evidence: `go vet` clean; every package passes under `-race` against Postgres and both Redis servers; 10 mutations of `me.go` and `service.go`, each caught by a test (named below).

- **Two counters, two jobs.** `password_check`: 5 wrong current passwords per 15 minutes. The change-attempt limit: **20 per hour** (`RATE_LIMIT_PASSWORD_CHANGE`, default `20/1h`), every attempt that ran argon2, right or wrong; message "Too many password change attempts." Tests: `TestPasswordChangeLimit` (20 succeed, the 21st is refused before any hashing; mutation "no limit" caught), `TestLoadRateLimits` and `TestLoadAuthDefaults` (the defaults 20/1h and 5/15m).
- **Refunds only when no argon2 ran**: busy at the first hash, the check already locked, a database error before the check, the request cancelled before any work (refunded under `context.WithoutCancel`). Once the current password is compared, the attempt counts. Test: `TestPasswordChangeLimitRefundsOnlyWhenNothingWasHashed`, one subtest per case (5 refunded, 4 counted: wrong password, busy at the new hash, a database error after the check, a conflict); mutations "refund after the new hash", "after a write error", "after a conflict", "no refund before the check", "no refund when cancelled" each caught.
- **Never reset**, not by a success, not by logout-all. **Logout-all resets nothing**: the `password_check` reset, `endedOwn` and `LogoutAll`'s token argument are gone. After a theft, logout-all ends the thief's cookie at once; the fan waits at most 15 minutes to change the password. Test: `TestLogoutAllResetsNothing`, at the default limits (the limit-10 workaround is gone); mutation "logout-all resets" caught.
- **The retry's re-check is exempt from the lockout** (the same password, only after the first check succeeded, at most once). Test: `TestPasswordChangeAfterAReHash` asserts no attempt is left; mutation "re-check counted" caught.
- **Each counter has its own memory table** (`NewMemoryCeiling`: never evicts a count at its limit). `docs/api-design.md` "Rate limits" lists every memory table.
- **Store errors fail closed** for both counters, like login's lockout. Test: `TestPasswordChangeLimitFailsClosed`; mutation "fail open" caught.
- **A commit whose result is unknown:** the sessions `deleteUser` listed are always marked deleted. Test: `TestPasswordChangeMarksSessionsWhenTheCommitIsUnknown` (a commit that succeeds but reports an error); mutation "mark only on success" caught.
- **Accepted:** the new password is checked against the names validation read, not a name another tab changes in between (noted in `writePasswordChange` and 3.5).
- **`PATCH /me` has no `Validate()`**: the exception and its reason are in `CLAUDE.md`'s architecture rules.
- Tests use `fillHasher` (`t.Cleanup` frees the hashing slots even when a test stops early) instead of hand-made slot loops; `testChangeLimit` is the default 20/1h.
- `TestCheckRedisServersDifferLogsOnlyTheRealError` (timed out once on 2026-11-29 under the full `-race` run: the cache client's 200 ms per call, dial included): it opens the connection first and retries a check whose cache call timed out. It passed every full run since; add it back here if it fails again.
- Docs: D9's signature (`LogoutAll(ctx, userID)`) is true again; review labels replaced by dates; `.env.example` describes the final rule.

## Closed earlier (2026-11-29, two review rounds of build step 7)

- The password-change limit became a lockout count instead of a token bucket, in a memory table of its own; its refund rule was narrowed to "no argon2 ran". A logout-all reset was built, then dropped on 2026-11-30 (a stale cached cookie could trigger it again and again; resetting the change count let a fan loop change, logout-all, login).
- Invalid requests never reach the limit (`TestPasswordChangeLimitIgnoresInvalidRequests`; counting before validation now fails it).
- The password change returns the names read inside the transaction; the 409 claims only that the account changed again; an account gone on the retry is 401, not 500.
- The refund log says "lockout refund failed" (the rule field names which); the `TestLoginWhenHashingIsBusy` comment back above its test; two stale comments in `me_test.go`; the stale Redis sizing (decision 8, `docker-compose.yml`) marked for Phase 2; three hashes with the retry.

## Closed earlier (2026-11-28, the first review of build step 7)

- No daily ceiling on wrong current passwords (decided 2026-11-28, option A): then about 120 guesses a day; with the final limits of 2026-11-30 (5 per 15 minutes, 20 attempts an hour), about 480. Accepted against the 15-character minimum and the blocklist; logout-all ends a cookie-only thief.
- `CLAUDE.md` stays local, in `.gitignore` (the owner's choice, 2026-11-28): its updates are for the working sessions, not the repository.

- Password changes limited per user (`RATE_LIMIT_PASSWORD_CHANGE`, then 5/1h): before any hashing, not reset by a success (a lockout count since 2026-11-29, 20/1h since 2026-11-30).
- A re-hash during a password change no longer answers a false `wrong_current_password`: the hash is read and the current password checked again, once; a second change in between is 409 `password_change_conflict`.
- `PATCH /me` validated in the service: every field problem at once, each under its own field.
- `TestPasswordChangeOrderStopsARacingLogin` pins the statement order on the service (it fails with the delete moved first); the test-only `afterPasswordCheck` field is gone (a test `Conn` makes things happen inside the transaction instead).
- Missing tests: the ceiling unchanged by challenge refusals; busy answers leave no key in Redis; 12 tries from one IP compare 5; a verifier that hangs. The `ChallengeVerifier` doc says errors must never contain the token.
- `UpdateUserProfile` has no email parameter; stale comments and docs about the old password-change procedure; the misplaced test comments (`assertMarker` and three more); 3.5 notes the ~36 emails an hour per IP; stale text about counts per email, the lockout's INCR, 256mb, and changing `RATE_LIMIT_KEY_SECRET`; the session_reads pointer; per-server Redis sizing; the Postman notes.
- `main` logs only the Redis error that happened (no `<nil>`); long comment lines rewrapped; `redisx_test.go` formatted.

## Closed earlier (2026-11-28, build step 7)

- `GET /me` and `PATCH /me`, with the decisions agreed before building: a per-user lockout on wrong current passwords (1A), no email change for now, every session ended on a password change with a new cookie (4B), 400 for an empty `PATCH` (5A) and for the same password (6A).
- `ChangeUserPassword`: a password change writes only over the hash it checked, so a change racing another device's change can't overwrite it.

## Closed earlier on 2026-11-28

- Micro-cache: expired entries swept every minute (`EventMicroCache.RunCleanup`), with tests.
- Flaky `TestRedisRefillsOverTime`: one token a second instead of every 100 ms (Redis keeps its own clock, so no fake clock); passed 20 runs in a row under `-race`.
- The missing Refund tests: the session store failing after a right password, the ceiling store failing, the ceiling refunded on a busy hasher and on the password race, and `LockoutFallback.Refund` refunding in memory during an outage.
- D1 and D14 rewritten with the current reasoning (the global rate runs after `ClientLimit`, so only the in-progress cap and the pool bound a lookup); the same fix in `session_reads.go` and `session_cache.go`.
- Stale comments: `httpx/timeout.go` (the event page's detached load keeps its connection), `WithSnapshot` (in a test's transaction it is neither read-only nor REPEATABLE READ).
- Dates: the micro-cache's "decided 2026-11-26" now matches the doc (2026-11-27).

## Closed on 2026-11-27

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
