# Runbook: the alerts

One section per alert in `observability/prometheus/alerts.yml`. Each rule's `runbook_url` points to its section here. Every section answers four questions: what the alert means, where to look first, what usually causes it, and what to do.

The places to look:
- **Grafana** at <http://localhost:3000>. Its dashboards are named below by title and panel: **API**, **Checkout**, and **Worker and dependencies**.
- **Prometheus** at <http://localhost:9090>, with the rules on its Alerts page.
- **Jaeger** at <http://localhost:16686>.
- **The programs' logs.** Every log line about a request carries `request_id`. When the request was traced, it also carries `trace_id`, which Jaeger's search box finds directly.

Nothing sends these alerts anywhere yet: they show on Prometheus's Alerts page and on the Worker dashboard's **Alerts firing** panel. A deploy will add an Alertmanager.

Prometheus reads `alerts.yml` only when it starts: after editing the rules, restart it (`docker compose --profile observability restart prometheus`), then check its Alerts page shows the change. A program started before a change to its metrics serves the old ones until it is restarted too.

The SQL below is for `psql` on the program's database (`docker exec -it ticketsmaster-db-1 psql -U mohy -d ticketing` in development). Every query is read-only, except the one marked as a write.

## APIHighErrorRate

**Means:** more than 1% of the API's requests answered 5xx for 5 minutes, while it served more than 0.5 requests a second. Fans are getting errors. (The floor is there so that, at a trickle of traffic, a single failed request can't fire it.)

**Look at:**
- The **API** dashboard: **5xx share** and **Errors per second by code**. The `code` label says which kind of failure.
- The API's log at `level=ERROR`. Follow a failing request's `trace_id` into Jaeger to see which query or call was slow or failed.

**Usual causes, by code:**
- `timeout` (503): the request ran out of its `REQUEST_TIMEOUT`. Postgres is slow or blocked; see [DatabasePoolWaiting](#databasepoolwaiting).
- `internal_error` (500): a bug, or a dependency failing in a way we don't expect. The ERROR line has the cause.
- `payment_provider_unavailable` (503): the provider is down or slow. Check fakepay (`curl http://localhost:8090/readyz`) and its log.
- `service_unavailable` (503): looking up the fan's session failed (the cache Redis and Postgres both unreachable for it, or Postgres failing). The API's log has the lookup's error, logged once every 10 s.

**Do:** fix the dependency named by the code. A 500 with no dependency behind it is a bug: keep the request ID and the trace.

## DependencyBreakerOpen

**Means:** a program's breaker for one Redis is open, and calls to that Redis are being skipped right now (the skipped-calls counter is rising). The `breaker` label says which Redis:
- `cache_redis`: the cache. Reads go to Postgres, so Postgres carries more load.
- `ratelimit_*`: the rate limit Redis. The limits are kept in each server's memory, so with several API servers each one allows the whole per-client budget.

The program keeps working either way. A breaker that is open but skips nothing (an idle program) doesn't fire.

**Look at:**
- The **API** dashboard's **Breakers** panel, and **Breakers, every program** on the Worker dashboard.
- The WARN line logged when it opened: `cache redis unavailable; skipping its calls, reads go to the database`, or the rate limit store's `... unavailable, using memory`. A breaker that closes logs `... is back` at INFO.
- [RedisDown](#redisdown) firing at the same time.

**Usual causes:** that Redis is down or restarting; it is too slow (the calls time out); or it refuses writes (`redis-limits` at its `maxmemory`, see [RedisLimitsMemoryHigh](#redislimitsmemoryhigh)).

**Do:**
1. `docker compose ps`.
2. `docker exec ticketsmaster-redis-1 redis-cli PING` for the cache; `ticketsmaster-redis-limits-1` for the limits.
3. Restart the container if it doesn't answer. The breaker probes again every 5 s and closes on its own.

## DatabasePoolWaiting

**Means:** a program's requests or jobs spend more than 0.1 s per second, averaged over 5 minutes, waiting for a free Postgres connection from its pool.

**Look at:**
- **Waiting for a connection** and **Pool connections** on the API dashboard.
- **Acquired connections by program** on the Worker dashboard.
- Slow traces in Jaeger: the waiting shows as time before the first query span.
- What Postgres is busy with:

```sql
SELECT pid, application_name, now() - query_start AS running, state, wait_event_type, wait_event, left(query, 120)
FROM pg_stat_activity
WHERE datname = current_database() AND state <> 'idle'
ORDER BY running DESC;
```

`application_name` says which program owns each connection: `ticketsmaster-api`, `ticketsmaster-worker` or `ticketsmaster-fakepay` (`cmd/orgadmin`: `ticketsmaster`).

**Usual causes:**
- More load than `DB_MAX_CONNS` (10 by default) can serve.
- Slow queries.
- Lock waits: many fans claiming the same seats, or a long organizer transaction (a seat assignment, a layout replaced).

**Do:**
- For lock waits, the query above shows `wait_event_type = Lock`. Find the transaction holding the lock.
- For load, raise `DB_MAX_CONNS`. Keep `WEBHOOK_MAX_CONCURRENT` below it, and every program's pool together below Postgres's `max_connections`.

## HoldsPastExpiry

**Means:** an active hold has been due for more than 60 s. It became due at its expiry, or later if a payment held it: when the payment's grace ended, or when the payment failed (a late failure webhook makes a hold due when it arrives). The hold-expiry job normally ends a hold within 30 s of becoming due, so it is behind or stuck. Until the hold ends, its seats can't be sold to anyone else.

It is critical even while the job drains a large burst of expiries, which it does by itself: the seats really can't be sold until then (decided 2026-12-29).

**Look at:**
- The **Checkout** dashboard: **Holds past expiry**, **Oldest past expiry** and **Hold expiry**.
- The Worker dashboard: **Job runs by result** for `hold-expiry`.
- The worker's log:
  - `hold expiry backlog: the run reached its time limit with holds still due; the next run starts in 1 s`: a burst of expiries. The job is catching up.
  - `hold expiry keeps skipping holds another transaction keeps locked (the hold or its tickets)`: a lock is in the way.
  - `job run failed` with `job=hold-expiry`.

**Usual causes:**
- The worker is down ([TargetDown](#targetdown)).
- The job is failing ([WorkerJobFailing](#workerjobfailing)).
- A backlog after a burst: this one clears by itself, so watch **Oldest past expiry** go down. The job lists the due holds 1,000 at a time, expires each in a transaction of its own, and runs again 1 s after a run that reached its time limit.
- A transaction holding a hold's or its tickets' locks.

**Do:**
- Start the worker if it is down.
- For locks, find the holder with the `pg_stat_activity` query in [DatabasePoolWaiting](#databasepoolwaiting).
- To see the holds that are due:

```sql
SELECT hold_id, event_id, user_id, expires_at, now() - expires_at AS past
FROM holds
WHERE hold_status = 'active' AND expires_at <= now()
ORDER BY expires_at
LIMIT 20;
```

(A hold whose payment is still within `PAYMENT_EXPIRY_GRACE` is in this list too, but isn't due yet.)

## RefundsOverdue

**Means:** money a fan is owed back has been waiting for longer than `REFUND_ALERT_AFTER`. The worker's refunds job should have sent the refund by now.

**Look at:**
- The **Checkout** dashboard: **Refunds owed**, **Refunds overdue**, and the **Refunds** panel (attempts by result).
- The worker's log: the `refunds: ...` lines, and the hourly ERROR `refunds owed for too long or given up on; a person must look`.
- The refunds owed, oldest first:

```sql
SELECT payment_id, payment_status, refund_due_at, refund_attempts, refund_next_at
FROM payments
WHERE refund_due_at IS NOT NULL AND payment_status <> 'refunded' AND refund_failed_at IS NULL
ORDER BY refund_due_at;
```

**Usual causes:**
- The refunds job is off. Without `PAYMENT_PROVIDER_API_KEY` (allowed outside production), the worker logs a WARN at start, and nothing is refunded.
- The provider is down or slow. Each try waits longer than the last, from `REFUND_RETRY_MIN` up to `REFUND_RETRY_MAX`.
- A wrong API key. The provider's 401 or 403 is logged at ERROR (throttled), and the refund stays queued.

**Do:** fix the key or the provider. The job retries on its own; `refund_next_at` says when the next try is due.

## RefundsGivenUp

**Means:** the provider refused a refund for good: a 4xx other than 401, 403, 408, 425 or 429. The worker stopped trying (`refund_failed_at` is set). A person must look at each one.

**Look at:**
- The worker's log line for that payment: the provider's answer.
- The given-up refunds:

```sql
SELECT payment_id, provider_session_id, refund_due_at, refund_attempts, refund_failed_at
FROM payments
WHERE refund_failed_at IS NOT NULL AND payment_status <> 'refunded';
```

**Do:** find out why the provider refused, then take one of two routes:
- Refund it at the provider: with fakepay, `POST /sessions/{id}/refund` with the API key. The provider's `payment.refunded` event closes it.
- Once the cause is fixed, hand it back to the job. First confirm at the provider that nothing was refunded for this payment: our refunds carry no idempotency key, so a refund the provider made without telling us would be made twice. (fakepay can't refund a session twice, a real provider could.) Then, with the payment's ID in place of `1234`. **This is a write:**

```sql
UPDATE payments
SET refund_failed_at = NULL, refund_next_at = now()
WHERE payment_id = 1234
  AND refund_failed_at IS NOT NULL
  AND payment_status IN ('succeeded', 'failed');
```

It must say `UPDATE 1`. `UPDATE 0` means the payment isn't a given-up refund (already refunded, or the wrong ID): nothing changed.

## WebhookEventErrors

**Means:** the API failed to handle at least one payment provider event in the last 10 minutes. It answered 5xx, so the provider will retry. While the events fail, payments don't become orders.

**Look at:**
- The API's log: the ERROR on `route=/api/v1/webhooks/fakepay`, and its trace.
- The **Checkout** dashboard's **Webhook events per minute**, by type and result.

**Usual causes:** Postgres failing or timing out (see [APIHighErrorRate](#apihigherrorrate)), or a bug in applying an event.

**Do:**
1. Fix the cause. fakepay retries each event until `FAKEPAY_RETRY_WINDOW` (10 min) has passed, waiting longer each time.
2. If deliveries kept failing for longer than `FAKEPAY_DISABLE_AFTER` (5 min), fakepay disabled the endpoint. Enable it again with `POST /endpoint/enable`.
3. Send any event that ran out of retries again with `POST /events/{id}/resend`. Both calls need the API key.

## CheckoutTotalsReadFailing

**Means:** the worker failed to read the checkout totals from Postgres for at least one scrape in the last 10 minutes. The totals are the holds, payments and refunds gauges, and those scrapes left them out. The alerts on them ([HoldsPastExpiry](#holdspastexpiry), [RefundsOverdue](#refundsoverdue), [RefundsGivenUp](#refundsgivenup)) see no data then, so they can't fire.

**Look at:**
- The worker's WARN: `metrics: reading the checkout totals failed; left out of the scrapes`, with the error.
- The **Totals read failures** panel on the Worker dashboard.

**Usual causes:** Postgres down or slow. The read has a 1 s time limit, so a busy database can fail it while the jobs still run. A very large hold backlog makes the read slower too (60,000 due holds read in about 0.1 s, checked by `TestTotalsInALargeBacklog`), so look at **Holds past expiry** in the same minutes.

**Do:** treat it as a database problem ([DatabasePoolWaiting](#databasepoolwaiting)). Until it's fixed, check the totals by hand with the queries in the sections above.

## WorkerJobFailing

**Means:** a worker job had a run end in an error, reach its own time limit, or panic, in the last 15 minutes. The `job_name` label says which job. Runs stopped by a shutdown don't count.

**Look at:**
- The worker's log: `job run failed` with `job=<name>` and the error (a panic's error starts with `panic:` and carries the stack).
- The Worker dashboard: **Job runs by result** and **Run time, p95**.

**Usual causes:** Postgres (every job), the cache Redis (warm-cache), the provider (refunds), a run with more work than its time limit allows, or a bug (a panic).

**Do:** read the error. Each run is one root trace in Jaeger (service `ticketsmaster-worker`, operation `job <name>`, such as `job hold-expiry`), with its queries under it.

## WorkerJobNotSucceeding

**Means:** a job's last successful run ended more than three times its interval ago (`worker_job_interval_seconds`, which the worker exports for each job):
- hold-expiry and refunds: 90 s, so the alert fires after 4.5 minutes;
- warm-cache: 1 minute, so after 3 minutes (a warning only: it just makes reads faster);
- the session cleanups: `SESSION_CLEANUP_INTERVAL`, 1 h by default, so after 3 hours.

Unlike [WorkerJobFailing](#workerjobfailing), this also catches a job that hangs or no longer runs at all.

**Look at:**
- The Worker dashboard's **Time since each job's last success**.
- The worker's log for that job: `job run failed`, or no lines at all.

**Usual causes:** the job keeps failing (WorkerJobFailing fires too), its runs keep reaching their time limit, or it is stuck. A job that has never succeeded since the worker started has no series, so WorkerJobFailing covers that case: its failed, timed-out and panicked runs.

**Do:** as for WorkerJobFailing. If the log shows nothing for that job, the worker may be stuck: capture its goroutines (send `SIGQUIT`, or run it under a debugger), then restart it.

## RedisLimitsMemoryHigh

**Means:** `redis-limits` uses more than 80% of its `maxmemory` (`RATE_LIMIT_REDIS_MAXMEMORY`, 512mb) for 5 minutes. It never evicts keys (`noeviction`). At 100% it refuses writes, and the API falls back to its in-memory limits ([DependencyBreakerOpen](#dependencybreakeropen)).

**Look at:** **Memory used and limit** and **Keys and clients** on the Worker dashboard.

**Usual causes:** more clients than the sizing assumed, since every limit key lives until its bucket refills, and the login ceiling keeps a key for every account that failed a login.

**Do:** raise `RATE_LIMIT_REDIS_MAXMEMORY` and recreate the container (`docker compose up -d redis-limits`; its data is in a volume). `docs/api-design.md` "Rate limits" has the sizing.

## RedisDown

**Means:** a Redis exporter answers, but its Redis doesn't (`redis_up == 0` for a minute). The `job` label says which Redis: `redis-cache` or `redis-limits`. The programs keep working without it: cache reads go to Postgres, and rate limits are kept in each server's memory.

**Look at:** `docker compose ps`; the Redis container's log (`docker logs ticketsmaster-redis-1`, or `ticketsmaster-redis-limits-1`).

**Usual causes:** the container stopped, restarted, or is still loading its data. `redis-limits` reads its AOF file at start.

**Do:** start or restart it (`docker compose up -d redis`, or `redis-limits`). The programs' breakers close on their own once it answers.

## TargetDown

**Means:** Prometheus couldn't scrape a target for 2 minutes: one of our programs (api, worker, fakepay), a Redis exporter, or Prometheus itself.

**Look at:** Prometheus's **Status → Targets** page, which shows the scrape error.

**Usual causes:**
- The program isn't running.
- Its metrics port isn't reachable from the Prometheus container. On Linux, set `METRICS_ADDR=0.0.0.0`, and `FAKEPAY_METRICS_ADDR` for fakepay: a container there can't reach the host's 127.0.0.1.
- A port taken by another program, so the program refused to start: its log says `listen for metrics`.

**Do:** start the program, or fix the address. Every other alert about that program is blind while its target is down.
