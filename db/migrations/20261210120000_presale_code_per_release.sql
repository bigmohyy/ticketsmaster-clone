-- +goose Up
-- A presale code belongs to one release of its event (decided 2026-12-10,
-- the third review of step 4 build step 7; docs/api-design.md "Step 4
-- design" 4.6). The presale lockout counts wrong codes per fan, event and
-- presale release, so with each code on one release that is a count per
-- code: guesses can't be multiplied over several releases sharing a code.
-- The trade-off: a presale covering several releases hands out one code
-- per release. One release may still use the same code in several windows.
--
-- The database enforces it, so no writer can get it wrong (the organizer
-- side, step 6, maps the violation to a clear error): each window carries
-- its release's event_id, kept right by a composite foreign key (as
-- tickets do), and an exclusion constraint refuses a code, compared as the
-- holds compare it (surrounding spaces ignored, any case), on two releases
-- of one event. It holds under concurrent writes, at any isolation level,
-- unlike a check in a trigger. btree_gist gives GiST the = and <> on plain
-- columns that the exclusion needs (a trusted extension: the database
-- owner may create it). btrim trims spaces only, where the holds also trim
-- other whitespace: the organizer side stores codes trimmed (step 6).
CREATE EXTENSION IF NOT EXISTS btree_gist;

ALTER TABLE release_windows
ADD COLUMN event_id bigint;

UPDATE release_windows w
SET
  event_id = r.event_id
FROM
  releases r
WHERE
  r.release_id = w.release_id;

ALTER TABLE release_windows
ALTER COLUMN event_id SET NOT NULL;

ALTER TABLE release_windows
ADD CONSTRAINT release_windows_release_event_fkey FOREIGN KEY (release_id, event_id) REFERENCES releases (release_id, event_id) ON DELETE CASCADE;

ALTER TABLE release_windows
ADD CONSTRAINT release_windows_presale_code_one_release EXCLUDE USING gist (
  event_id
  WITH
    =,
    (upper(btrim(presale_code)))
  WITH
    =,
    release_id
  WITH
    <>
)
WHERE
  (presale_code IS NOT NULL);

-- +goose Down
ALTER TABLE release_windows
DROP CONSTRAINT release_windows_presale_code_one_release;

ALTER TABLE release_windows
DROP CONSTRAINT release_windows_release_event_fkey;

ALTER TABLE release_windows
DROP COLUMN event_id;

-- btree_gist stays (decided 2026-12-11, the fourth review): other objects
-- may use it by then, and leaving an extension installed is harmless.
