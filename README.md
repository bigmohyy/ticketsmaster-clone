# Ticketsmaster

[![CI](https://github.com/bigmohyy/ticketsmaster-clone/actions/workflows/ci.yml/badge.svg?branch=main)](https://github.com/bigmohyy/ticketsmaster-clone/actions/workflows/ci.yml)

A ticket-booking backend in Go, in the style of Ticketmaster. It is a learning and portfolio project: the goal is production-quality code and design, with the hard problems of ticketing done properly:

- **No seat is ever sold twice.** Tickets exist before they are sold, one row per seat per event. Claiming them is one conditional update, and every hold change locks rows in a fixed order.
- **Temporary holds.** A fan holds seats for a few minutes, or less when an event is in a rush. A background worker expires them and frees the seats.
- **Idempotent payments.** A pending payment is created before the provider is called, never while holding a lock. The provider's signed webhook turns the hold into an order in one transaction, and a repeated or late webhook can't charge twice or sell a seat twice. Money that can't become an order is refunded by a background job.
- **Behaving under load and failure.** Rate limits and lockouts are backed by Redis, with an in-memory fallback. The cache can fail without taking reads down (a circuit breaker), and every request has a deadline.

The full design, with every decision and the reasons for it, is in [docs/api-design.md](docs/api-design.md). Open items and deferred work are in [docs/open-items.md](docs/open-items.md). What to do when an alert fires is in [docs/runbook.md](docs/runbook.md).

## What works today

Phase 1, the core loop: an organizer puts an event on sale, and a fan buys a ticket, end to end.

| Area | Endpoints |
|---|---|
| Catalog | event page, seat map (layout), sections, section detail, ticket list with filters and cursor paging |
| Fan accounts | signup, login, logout, logout everywhere, `GET` and `PATCH /me` (session cookies, argon2id) |
| Holds | `POST`, `GET`, `PATCH` and `DELETE /holds`, presale codes, rush holds, expiry |
| Payments | `POST /payments`, `GET /payments/{id}`, the provider webhook, refunds |
| Orders | `GET /orders`, `/orders/{id}`, `/orders/{id}/tickets`, `/tickets`, `/tickets/{id}` |
| Organizers | login with roles (owner, manager, viewer), members, shared venues, layouts, events, releases and seat assignment, sale windows and presale codes, publish and unpublish, per-fan limits, matches (all under `/organizer`) |

Payments go through **fakepay** (`cmd/fakepay`), a small fake payment provider built for this project. It has its own database schema and a checkout endpoint. Its webhooks are signed and sent from an outbox, with retries, and it has test knobs for late, repeated and out-of-order events.

### The organizer side

An organization's staff are normal user accounts with a role in it: **owners** manage members, **managers** change venues, layouts, events and sales, and **viewers** only read. Organizer sessions have their own cookie, so a fan session never passes for one. There is no public organizer signup: an organization and its first owner are made from the command line, for an account that already exists:

```sh
go run ./cmd/orgadmin create -name "My Promoter" -owner someone@example.com
go run ./cmd/orgadmin add-owner -org 2 -owner someone@example.com
go run ./cmd/orgadmin create-team -name "My Team" -subcategory 8 -venue 1
```

The dev seed comes with one: **`owner@organizer.dev.test`**, an owner of Live Nation, and **`viewer@organizer.dev.test`**, an account in no organization (the Postman Organizer folder adds it as a viewer and removes it again). Both have the password **`organizer dev password`**. **They are for development only:** the seed empties every table and must never run outside a development database.

## Stack

Go, chi, PostgreSQL 17 (pgx, sqlc, goose), Redis 7.4 (a cache, and a second instance for rate limits), `log/slog`, Prometheus metrics and OpenTelemetry traces (Prometheus, Grafana and Jaeger locally), Docker Compose, Postman for API checks.

```
cmd/api        the HTTP API (port 8081)
cmd/worker     background jobs: hold expiry, refunds, cache warming, session cleanup
cmd/fakepay    the fake payment provider (port 8090)
cmd/orgadmin   creates organizations, their owners, and teams
internal/      one package per feature (catalog, auth, checkout, orders, organizer) plus platform/ (shared infrastructure)
db/            migrations, sqlc queries, the dev seed
observability/ Prometheus (scrape config, alert rules and their tests), Grafana (datasources, dashboards), Jaeger
docs/          the design, the open items and the alerts' runbook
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

## Observability

Each program serves Prometheus metrics on a port of its own (the API 9091, the worker 9092, fakepay 9093; on 127.0.0.1 unless `METRICS_ADDR` / `FAKEPAY_METRICS_ADDR` say otherwise) and sends OpenTelemetry traces when `OTEL_EXPORTER_OTLP_ENDPOINT` is set. A compose profile runs the rest locally:

```sh
docker compose --profile observability up -d   # Prometheus, Grafana, Jaeger, a Redis exporter per Redis
```

Then set `OTEL_EXPORTER_OTLP_ENDPOINT=http://localhost:4318` in `.env` and start the three programs.

- **Grafana**, <http://localhost:3000>: three dashboards in the Ticketsmaster folder. **API** (requests by route, errors by code, latency, rate limits, the pool, the breakers, fakepay's requests), **Checkout** (holds, payments, webhook events, orders, refunds), **Worker and dependencies** (job runs, every pool, both Redis servers, scrape health). Viewing and Explore need no login (Explore → Jaeger searches traces; Jaeger's own UI below does the same). Saving needs the admin login: `GRAFANA_ADMIN_PASSWORD` (`admin` if unset), read only when the `grafana-data` volume is first created, so changing it later means `docker volume rm ticketsmaster_grafana-data`.
- **Jaeger**, <http://localhost:16686>: every request, query, Redis call and provider call. A purchase is two traces: the payment's (the API's `POST /api/v1/payments` continuing into fakepay's `POST /sessions`) and the webhook's, which links to fakepay's delivery. Log lines carry `trace_id`, which Jaeger looks up directly. Its Service list holds only the programs that have sent spans: the API and the worker from their start, fakepay from its first call (its own jobs aren't traced), so reload the page after the first payment.
- **Prometheus**, <http://localhost:9090>: the raw metrics and the alert rules (`observability/prometheus/alerts.yml`, each tested in `alerts_test.yml`) on its Alerts page. Nothing sends alerts yet. Each rule links to its section of [docs/runbook.md](docs/runbook.md): what it means, where to look, what to do. A test checks that every metric the rules and dashboards read is one the programs serve, so a renamed metric can't leave a panel or an alert silently empty. Prometheus reads the rules only at start: after editing `alerts.yml`, run `docker compose --profile observability restart prometheus`.

On Linux, set `METRICS_ADDR=0.0.0.0` and `FAKEPAY_METRICS_ADDR=0.0.0.0`: a container there can't reach the host's 127.0.0.1.

## Load-test stack

A second copy of the system in Docker, for the k6 load tests (Phase 2 step 4, [docs/api-design.md](docs/api-design.md) 7.5): two API servers, the worker and fakepay, on a Postgres and two Redis servers of their own. It is a compose project of its own (`loadtest/compose.yaml`), so its commands never touch the development containers or their data. Its settings are in `loadtest/loadtest.env`, whose secrets are public and for this local stack only.

```sh
docker compose -f loadtest/compose.yaml up -d --build --wait   # build the image, migrate, start (about 30 s; the first build takes a few minutes)
go run ./loadtest/gen                                          # the load data and the fans' sessions (about 20 s)
go run ./loadtest/smoke                                        # both servers ready, one purchase through each, no ERROR logged
go run ./loadtest/run -fresh rush                              # wipe, start, generate, then the on-sale rush and the SQL check (about 5 minutes)
go run ./loadtest/run -fresh pay                               # payments under load: double taps, duplicate and failed webhooks (about 4 minutes)
go run ./loadtest/run -fresh -expiry pay                       # the same with short holds: late payments refunded, abandoned ones failed (about 6 minutes)
go run ./loadtest/run browse                                   # 300 fans browsing for 2 minutes, half logged in (-fans N, -duration D)
go run ./loadtest/run login                                    # 500 fans logging in within 10 s, then reading /me on the other server
go run ./loadtest/check                                        # the SQL check alone
docker compose -f loadtest/compose.yaml stop                   # pause, keeping the data
docker compose -f loadtest/compose.yaml down -v                # wipe: every container and all its data
```

The generator (`loadtest/gen`) fills the empty database: a 50,000-seat stadium with two events on it, the big event (a ticket for every seat, four price tiers, on sale since the day before) and the rush (300 tickets, high demand), and 10,000 fans (`fan-000001@loadtest.invalid` and on), each logged in already. It writes `loadtest/out/fans.csv` (each fan's session cookie) and `loadtest/out/manifest.json` (the IDs, counts and the fans' shared password), which git ignores. It writes only to the stack's Postgres, which is started with the setting `ticketsmaster.purpose=loadtest`, and only once per fresh stack: to generate again, wipe and start again. `go run ./loadtest/gen -h` lists the sizes it takes.

The rush (`go run ./loadtest/run rush`, `-fans N` for another size, 2,000 by default) starts every fan in the same second on the rush event, through both API servers: each lists the best seats, holds 1 to 4, pays through fakepay and waits for its order. k6 runs it from the stack's `lt-k6` container (`loadtest/k6/rush.js`). Then the SQL check must find nothing: no seat sold twice, no payment with two orders, nobody over a ticket limit, fakepay and the API agreeing on who paid. The report (tickets sold, fans' outcomes, answers by status, response times) and k6's summary are saved in `loadtest/out/results/`. Response times and errors never fail a run: step 5 sets limits. One rush per fresh stack, so `-fresh` wipes, starts and generates first.

Payments under load (`go run ./loadtest/run pay`, 500 fans by default) has every fan buy on the big event, each in a section of its own so they don't fight over seats, and pay in one of several ways by fan number: normally, with a double tap on Pay, with fakepay sending the webhook twice, failing its first 1 to 5 deliveries or sending it late, declined and then paid, or with the delivered event resent by the runner. With `-expiry` the stack runs with short holds and a short grace (`loadtest/compose.expiry.yaml`) and some fans pay just before their page ends, their webhook arriving after the worker has failed the payment (the money is refunded), or never pay. The runner then compares each fan's payments, holds and orders with what its behaviour must leave, and runs the SQL check; the report has a table by behaviour and fakepay's webhook numbers.

Browsing (`go run ./loadtest/run browse`) brings fans in over 30 seconds and keeps them for `-duration`: each walks the event page, the layout, the sections, a section's seats and a few pages of tickets, pausing like a person, half of them logged in. Login (`go run ./loadtest/run login`) has 500 fans log in within about 10 seconds, one in ten mistyping the password first, each then reading its account on the other server. Neither changes anything the SQL check reads, so neither needs `-fresh`.

**Reading a run.** Every run prints a report and saves it in `loadtest/out/results/`: the answers by endpoint and status, the response times as the fans measured them, each container's CPU and memory (from `docker stats`), and the SQL check, which is the only thing that fails a run (response times and errors are for step 5 to set limits on). To see a run in Grafana as well, start Prometheus on the stack and Grafana before the run: `$env:PROMETHEUS_CONFIG="prometheus-loadtest.yml"; docker compose --profile observability up -d prometheus grafana`. k6 then sends its own numbers to Prometheus during the run, and the report ends with a link to the *Ticketsmaster: load test* dashboard at the run's time: what the fans saw at the top, what both API servers, the database pools, Redis, checkout and the worker measured below.

The API servers are on <http://localhost:8181> and <http://localhost:8182>, fakepay on 8190, Postgres on 5435 (`loadtest`/`loadtest`), all on 127.0.0.1. To see the stack in Grafana, point Prometheus at it: `PROMETHEUS_CONFIG=prometheus-loadtest.yml docker compose --profile observability up -d prometheus` (unset the variable and run the same command to go back). The image is about 150 MB; the build cache takes about 2 GB more, which `docker builder prune` frees.

## Tests

```sh
go test ./...                    # unit tests; database tests skip themselves
```

The database and Redis tests run when you set their URLs:

```sh
DATABASE_URL="postgres://mohy:dev@localhost:5433/ticketing?sslmode=disable" \
REDIS_URL="redis://localhost:6379/0" RATE_LIMIT_REDIS_URL="redis://localhost:6380/0" \
go test -race -p 4 -count=1 ./...
```

They include race tests for the seat claims, the webhook against the expiry worker, and concurrent payments. `-p 4` runs four packages at a time: with every package at once (Go's default, one per CPU), the race detector and the end-to-end servers starve the machine, and tests fail on time limits rather than on the code. CI runs the same command.

Two load tests skip themselves under `-race` (it makes them several times slower, so their timings say nothing). Run them on their own, without it:

```sh
go test ./internal/checkout -run TestTotalsInALargeBacklog -count=1        # the worker's totals with 60,000 holds due
go test ./internal/organizer -run TestReplacingAHundredThousandSeatsInTime -count=1
```

The Postman collection checks the API from outside, from the catalog through a purchase, then an organizer's event from a draft to on sale and back. Run it with the API and fakepay running, on a freshly reset seed:

```sh
postman collection run "postman/collections/Ticketsmaster API" -e postman/environments/Local.environment.yaml
```

The collection's description lists what to reset before each run.

### CI

GitHub Actions runs three jobs on every push and every night ([`.github/workflows/ci.yml`](.github/workflows/ci.yml)):

- **Checks:** gofmt, build, `go vet`, [staticcheck](https://staticcheck.dev) (settings in `staticcheck.conf`), [govulncheck](https://go.dev/doc/security/vuln/) (known security holes our code can reach), the sqlc code up to date, no file named for one operating system, the tests that need no database, and the observability files (`promtool` checks Prometheus's config and runs the alert rules' tests; the compose file and the dashboards are validated).
- **Tests:** Postgres and both Redis servers from `docker-compose.yml`, every migration up, down to an empty database and up again, the seed, then the whole suite under `-race`.
- **Postman:** the API and fakepay built and started with throwaway secrets, the whole collection run with the Postman CLI, and no ERROR allowed in either server's log.

The same checks locally:

```sh
gofmt -l .
go vet ./...
go run honnef.co/go/tools/cmd/staticcheck@v0.8.2 ./...
go run golang.org/x/vuln/cmd/govulncheck@v1.11.0 ./...
```

## Roadmap

1. **Phase 1:** the core loop and the organizer side (above).
2. **Phase 2** (in progress): CI (done), end-to-end tests of the real servers (done), metrics, tracing, dashboards and alerts (done), a k6 load test proving no seat is sold twice across two API servers (its Docker stack and load data built), then tuning by the numbers.
3. **Phase 3:** search, categories, artist and venue pages, trending events.
4. **Phase 4:** transfers, resale, a waiting room.
