-- Step 6, build step 4 (docs/api-design.md 6.7, R8): release names are
-- unique per event case-insensitively and trimmed, as venue names are.
-- The new index covers everything the exact constraint refused, so that
-- one goes.
--
-- An event that already has two names differing only in case or spaces
-- stops this migration (the index can't be built): intended. Rename one
-- of them by hand, then run it again. The seed has none.

-- +goose Up
CREATE UNIQUE INDEX releases_event_name_ci_key ON releases (event_id, lower(btrim(release_name)));

ALTER TABLE releases DROP CONSTRAINT releases_event_id_release_name_key;

-- +goose Down
ALTER TABLE releases ADD CONSTRAINT releases_event_id_release_name_key UNIQUE (event_id, release_name);

DROP INDEX releases_event_name_ci_key;
