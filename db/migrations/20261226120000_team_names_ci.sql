-- Step 6, build step 6 fixes (docs/api-design.md 6.9, G6): team names are
-- unique per subcategory case-insensitively and trimmed, as venue and
-- release names are. The new index covers everything the exact constraint
-- refused, so that one goes.
--
-- A subcategory that already has two team names differing only in case or
-- spaces stops this migration (the index can't be built): intended. Rename
-- one of them by hand, then run it again. The seed has none.

-- +goose Up
CREATE UNIQUE INDEX teams_subcategory_name_ci_key ON teams (subcategory_id, lower(btrim(team_name)));

ALTER TABLE teams DROP CONSTRAINT teams_subcategory_id_team_name_key;

-- +goose Down
ALTER TABLE teams ADD CONSTRAINT teams_subcategory_id_team_name_key UNIQUE (subcategory_id, team_name);

DROP INDEX teams_subcategory_name_ci_key;
