-- +goose Up
-- When a hold ended (step 4, docs/api-design.md "Step 4 design" 4.3).
--
-- ended_at is set once, when a hold leaves 'active' (expired, released, or
-- converted when paid), and never changed afterwards: every query that ends
-- a hold does so only while it is still active. The anti-spinning limit
-- counts a fan's holds that ended without a purchase in the last hour by
-- it. updated_at can't serve: it moves on any later change.
ALTER TABLE holds
ADD COLUMN ended_at timestamptz;

-- Holds that already ended: the best known end is their last update.
UPDATE holds
SET
  ended_at = updated_at
WHERE
  hold_status <> 'active';

-- Postgres enforces it: an active hold has no end, an ended one has one.
ALTER TABLE holds
ADD CONSTRAINT holds_ended_at_iff_ended CHECK ((hold_status = 'active') = (ended_at IS NULL));

-- The anti-spinning count: one fan's holds for one event, by end time.
CREATE INDEX holds_user_event_ended_at_idx ON holds (user_id, event_id, ended_at);

-- +goose Down
DROP INDEX holds_user_event_ended_at_idx;

ALTER TABLE holds
DROP CONSTRAINT holds_ended_at_iff_ended;

ALTER TABLE holds
DROP COLUMN ended_at;
