-- +goose Up
-- Whether a hold was created in rush (step 4, docs/api-design.md "Step 4
-- design" 4.2): its length was then HOLD_DURATION_RUSH. Set once, when the
-- hold is created, and never changed (switching modes never touches an
-- existing hold); every hold response shows it (decided 2026-12-05).
-- A constant default: Postgres adds the column without rewriting the
-- table, and every existing hold was created before rush existed.
ALTER TABLE holds
ADD COLUMN rush boolean NOT NULL DEFAULT false;

-- +goose Down
ALTER TABLE holds
DROP COLUMN rush;
