# Ticketsmaster

A ticket-booking backend in Go, in the style of Ticketmaster. It is a learning and portfolio project: the goal is production-quality code and design, with the hard problems of ticketing done properly:

- **No seat is ever sold twice.** Tickets exist before they are sold, one row per seat per event. Claiming them is one conditional update, and every hold change locks rows in a fixed order.
- **Temporary holds.** A fan holds seats for a few minutes, or less when an event is in a rush. A background worker expires them and frees the seats.
- **Idempotent payments.** A pending payment is created before the provider is called, never while holding a lock. The provider's signed webhook turns the hold into an order in one transaction, and a repeated or late webhook can't charge twice or sell a seat twice. Money that can't become an order is refunded by a background job.
- **Behaving under load and failure.** Rate limits and lockouts are backed by Redis, with an in-memory fallback. The cache can fail without taking reads down (a circuit breaker), and every request has a deadline.

The full design, with every decision and the reasons for it, is in [docs/api-design.md](docs/api-design.md). Open items and deferred work are in [docs/open-items.md](docs/open-items.md).

## What works today

Phase 1, the core loop: one fan buys one ticket, end to end.

| Area | Endpoints |
|---|---|
| Catalog | event page, seat map (layout), sections, section detail, ticket list with filters and cursor paging |
| Fan accounts | signup, login, logout, logout everywhere, `GET` and `PATCH /me` (session cookies, argon2id) |
| Holds | `POST`, `GET`, `PATCH` and `DELETE /holds`, presale codes, rush holds, expiry |
| Payments | `POST /payments`, `GET /payments/{id}`, the provider webhook, refunds |
| Orders | `GET /orders`, `/orders/{id}`, `/orders/{id}/tickets`, `/tickets`, `/tickets/{id}` |

Payments go through **fakepay** (`cmd/fakepay`), a small fake payment provider built for this project. It has its own database schema and a checkout endpoint. Its webhooks are signed and sent from an outbox, with retries, and it has test knobs for late, repeated and out-of-order events.

The organizer side (creating venues, events and releases) comes next. Until then, the data comes from a seed script.

## Stack

Go, chi, PostgreSQL 17 (pgx, sqlc, goose), Redis 7.4 (a cache, and a second instance for rate limits), `log/slog`, Docker Compose, Postman for API checks.

```
cmd/api        the HTTP API (port 8081)
cmd/worker     background jobs: hold expiry, refunds, cache warming, session cleanup
cmd/fakepay    the fake payment provider (port 8090)
internal/      one package per feature (catalog, auth, checkout, orders) plus platform/ (shared infrastructure)
db/            migrations, sqlc queries, the dev seed
docs/          the design and the open items
```

## Running it locally

You need Go (see `go.mod`), Docker, [goose](https://github.com/pressly/goose), and optionally the Postman CLI.

1. **Configuration:** copy `.env.example` to `.env` and fill in the secrets it asks for. For payments, the API and fakepay share two values:
   - `PAYMENT_PROVIDER_API_KEY` must equal `FAKEPAY_API_KEY`;
   - `PAYMENT_WEBHOOK_SECRET` must equal `FAKEPAY_SECRET`.

   Point fakepay's webhook at the API with `FAKEPAY_WEBHOOK_URL=http://localhost:8081/api/v1/webhooks/fakepay`.
2. **Databases:** `docker compose up -d` starts Postgres on port 5433 and the two Redis servers on 6379 and 6380.
3. **Schema and data:**
   ```sh
   goose up
   goose -dir db/fakepay/migrations -table fakepay_goose_db_version up
   docker exec -i ticketsmaster-db-1 psql -U mohy -d ticketing -v ON_ERROR_STOP=1 < db/seed/dev.sql
   ```
   On Windows PowerShell, pipe the seed in with `Get-Content db\seed\dev.sql -Raw | docker exec -i ...`.
4. **Run:** each in its own terminal:
   ```sh
   go run ./cmd/api
   go run ./cmd/fakepay
   go run ./cmd/worker
   ```

## Tests

```sh
go test ./...                    # unit tests; database tests skip themselves
```

The database and Redis tests run when you set their URLs:

```sh
DATABASE_URL="postgres://mohy:dev@localhost:5433/ticketing?sslmode=disable" \
REDIS_URL="redis://localhost:6379/0" RATE_LIMIT_REDIS_URL="redis://localhost:6380/0" \
go test -race -count=1 ./...
```

They include race tests for the seat claims, the webhook against the expiry worker, and concurrent payments.

The Postman collection checks the API from outside, from the catalog through a purchase. Run it with the API and fakepay running, on a freshly reset seed:

```sh
postman collection run "postman/collections/Ticketsmaster API" -e postman/environments/Local.environment.yaml
```

The collection's description lists what to reset before each run.

## Roadmap

1. **Phase 1:** the core loop (above), then the organizer side.
2. **Phase 2:** CI, a k6 load test proving no seat is sold twice, metrics and tracing.
3. **Phase 3:** search, categories, artist and venue pages, trending events.
4. **Phase 4:** transfers, resale, a waiting room.
