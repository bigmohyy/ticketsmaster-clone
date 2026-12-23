-- Step 6, build step 3 (docs/api-design.md 6.6, D10): an event the
-- organizer expects to sell out at once. Its holds are rush holds from the
-- first minute (EventInRushPeriod).

-- +goose Up
ALTER TABLE events
  ADD COLUMN high_demand boolean NOT NULL DEFAULT false;

-- +goose Down
ALTER TABLE events
  DROP COLUMN high_demand;
