-- Step 6, build step 5c (docs/api-design.md 6.2, 6.8): a release's own
-- per-fan limit. NULL = none (only the event's ticket_limit applies). The
-- upper bound (at most the event's ticket_limit, itself at most 100) is the
-- application's: it spans two tables.

-- +goose Up
ALTER TABLE releases ADD COLUMN per_fan_limit INT CHECK (per_fan_limit > 0);

-- +goose Down
ALTER TABLE releases DROP COLUMN per_fan_limit;
