-- Venues (shared) and layouts (per organization): step 6, build step 2
-- (docs/api-design.md 6.5).
--
-- Layouts get an owner, filled in from the events that use them. A layout
-- with no events, or with events of two organizations, has no clear owner:
-- the migration then stops with an error. Only the dev database has layouts
-- from before this migration; reseeding it fixes such a failure.

-- +goose Up
ALTER TABLE venues ADD COLUMN created_by_org bigint REFERENCES organizations (org_id);
ALTER TABLE layouts ADD COLUMN org_id bigint REFERENCES organizations (org_id);

-- +goose StatementBegin
DO $$
DECLARE
  bad bigint;
BEGIN
  SELECT e.layout_id INTO bad
  FROM events e
  GROUP BY e.layout_id
  HAVING count(DISTINCT e.org_id) > 1
  LIMIT 1;
  IF bad IS NOT NULL THEN
    RAISE EXCEPTION 'layout % is used by events of more than one organization; reseed the dev database', bad;
  END IF;

  UPDATE layouts l
  SET org_id = e.org_id
  FROM (SELECT DISTINCT layout_id, org_id FROM events) e
  WHERE e.layout_id = l.layout_id;

  SELECT layout_id INTO bad FROM layouts WHERE org_id IS NULL LIMIT 1;
  IF bad IS NOT NULL THEN
    RAISE EXCEPTION 'layout % has no events, so no owner; reseed the dev database', bad;
  END IF;
END
$$;
-- +goose StatementEnd

ALTER TABLE layouts ALTER COLUMN org_id SET NOT NULL;

-- Layouts aren't shared (V3): two organizations may each name a layout of
-- the same venue "Concert". The name is unique per organization and venue.
ALTER TABLE layouts DROP CONSTRAINT layouts_venue_id_layout_name_key;
ALTER TABLE layouts ADD CONSTRAINT layouts_org_venue_name_key UNIQUE (org_id, venue_id, layout_name);

-- One real place, one venue (V1): names compared ignoring case and outer
-- spaces, within a city. Creating a venue that exists answers 409
-- venue_exists with its ID.
CREATE UNIQUE INDEX venues_city_name_ci_key ON venues (city_id, lower(btrim(venue_name)));

-- The organization's layouts at a venue.
CREATE INDEX layouts_org_id_idx ON layouts (org_id, venue_id);

-- +goose Down
DROP INDEX IF EXISTS layouts_org_id_idx;
DROP INDEX IF EXISTS venues_city_name_ci_key;
ALTER TABLE layouts DROP CONSTRAINT IF EXISTS layouts_org_venue_name_key;
-- Fails if two organizations named a layout of one venue the same: rename
-- one first.
ALTER TABLE layouts ADD CONSTRAINT layouts_venue_id_layout_name_key UNIQUE (venue_id, layout_name);
ALTER TABLE layouts DROP COLUMN IF EXISTS org_id;
ALTER TABLE venues DROP COLUMN IF EXISTS created_by_org;
