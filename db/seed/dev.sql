-- Development seed data for the catalog endpoints (Phase 1, step 2).
--
-- NEVER run this against production: it EMPTIES EVERY TABLE first.
--
-- Run it from the repo root (PowerShell), with Postgres up and migrations applied:
--   Get-Content db\seed\dev.sql -Raw | docker exec -i ticketsmaster-db-1 psql -U mohy -d ticketing -v ON_ERROR_STOP=1
--
-- It can be re-run at any time: everything happens in one transaction that
-- empties the tables, restarts the IDs and inserts the same data again. If
-- anything fails (including the checks at the end), nothing is changed.
--
-- The artists, teams and venue are real names. Every date, price, section,
-- seat, presale code and organizer email is invented for development.
-- Dates are relative to the day the script runs (New York local time), so
-- "on sale now" and "starts next week" stay true whenever it is re-run.
--
-- What it contains, and the case each part is there to exercise:
--
--   MetLife Stadium, with two layouts (layouts belong to venues and are
--   shared by events): "Concert - End Stage" and "Football", each
--   2 sections x 2 rows x 5 seats = 20 seats.
--
--   Metallica: M72 World Tour (published, in ~90 days, with Pantera)
--     Floor VIP Package  vip       $450.00  Floor row A     presale on now (code), public sale later
--     Floor Reserved     standard  $199.00  Floor row B 1-4 public sale on now
--     (Floor B5: no ticket at all, a seat this event doesn't sell)
--     Lower Level        standard  $129.50  111 row 1, row 2 seats 1-3  public sale starts in a week
--     Production Hold    standard  $129.50  111 row 2 seats 4-5  no windows: held back, not on sale
--
--   Metallica: M72 World Tour (Night 2): a DRAFT event. Fans must never see it.
--
--   New York Giants vs. New York Jets (published, NFL, in ~45 days), with its match row
--     Sideline Club  vip       $650.00  111 row 1   on sale now
--     Sideline       standard  $185.00  111 row 2   on sale now
--     End Zone       standard   $95.00  139 rows 1-2 on sale now
--
--   Two development accounts for the organizer side (step 6, build step 7),
--   both with the password "organizer dev password" (development only):
--     owner@organizer.dev.test    owner of Live Nation
--     viewer@organizer.dev.test   not a member: the Postman Organizer folder
--                                 adds them as a viewer and removes them again
--
-- Not seeded yet: fans, holds, payments, orders (steps 3 to 5). Every ticket
-- is therefore 'available'.

BEGIN;

TRUNCATE
  ticket_orders, tickets, orders, payments, payment_providers, holds,
  release_windows, releases, event_matches, event_artists, events,
  seats, sections, layouts, artist_tags, artists, tags, teams,
  subcategories, categories, venues, cities, org_sessions, organization_members,
  sessions, users, organizations
  RESTART IDENTITY CASCADE;

-- pg_temp.ny(days, local_time): that local time in New York, `days` days
-- from today (negative = in the past). A temporary function: it disappears
-- when this psql session ends.
CREATE FUNCTION pg_temp.ny(days int, local_time time) RETURNS timestamptz
LANGUAGE sql STABLE AS $$
  SELECT (date_trunc('day', now() AT TIME ZONE 'America/New_York')
          + make_interval(days => days)
          + local_time::interval)
         AT TIME ZONE 'America/New_York'
$$;

-- ---------------------------------------------------------------------
-- The payment provider: fakepay, the fake one (step 5). Its migration
-- inserts the row too; the TRUNCATE above removed it.
-- ---------------------------------------------------------------------
INSERT INTO payment_providers (provider_name) VALUES ('fakepay');

-- ---------------------------------------------------------------------
-- Organizers. An organization's staff are users with a role (step 6, M1).
-- Live Nation has one owner, a development account; the New York Giants
-- have none (give them one with go run ./cmd/orgadmin add-owner, after
-- that person signs up). The second account belongs to no organization.
-- Both passwords are "organizer dev password": DEVELOPMENT ONLY, which is
-- why the emails end in .test (a domain that can never exist).
-- ---------------------------------------------------------------------
INSERT INTO organizations (org_name) VALUES
  ('Live Nation'),
  ('New York Giants');

INSERT INTO users (email, password_hash, first_name, last_name) VALUES
  ('owner@organizer.dev.test',
   '$argon2id$v=19$m=19456,t=2,p=1$cQ6rLC49We7XrSlmhTb9Pw$L2RVceHVwytKISh7uw6BUAAgEOqDkHGtmyCwioKtN0w',
   'Olivia', 'Owner'),
  ('viewer@organizer.dev.test',
   '$argon2id$v=19$m=19456,t=2,p=1$cQ6rLC49We7XrSlmhTb9Pw$L2RVceHVwytKISh7uw6BUAAgEOqDkHGtmyCwioKtN0w',
   'Victor', 'Viewer');

INSERT INTO organization_members (org_id, user_id, member_role)
SELECT o.org_id, u.user_id, 'owner'
FROM organizations o, users u
WHERE o.org_name = 'Live Nation' AND u.email = 'owner@organizer.dev.test';

-- ---------------------------------------------------------------------
-- Place
-- ---------------------------------------------------------------------
INSERT INTO cities (city_name, country, latitude, longitude) VALUES
  ('East Rutherford', 'United States', 40.813611, -74.074444);

INSERT INTO venues (venue_name, city_id, venue_details)
SELECT
  'MetLife Stadium',
  city_id,
  '{"address": "1 MetLife Stadium Dr, East Rutherford, NJ 07073", "capacity": 82500, "opened": 2010}'::jsonb
FROM cities
WHERE city_name = 'East Rutherford';

-- ---------------------------------------------------------------------
-- Categories, as Ticketmaster groups them
-- ---------------------------------------------------------------------
INSERT INTO categories (category_name) VALUES
  ('Concerts'), ('Sports'), ('Arts & Theater'), ('Family');

INSERT INTO subcategories (category_id, subcategory_name)
SELECT c.category_id, v.subcategory_name
FROM (VALUES
  ('Concerts',       'Rock'),
  ('Concerts',       'Pop'),
  ('Concerts',       'Heavy Metal'),
  ('Concerts',       'Country'),
  ('Concerts',       'Hip-Hop/Rap'),
  ('Sports',         'NFL'),
  ('Sports',         'NBA'),
  ('Sports',         'MLS'),
  ('Arts & Theater', 'Musical'),
  ('Arts & Theater', 'Comedy'),
  ('Family',         'Circus'),
  ('Family',         'Ice Shows')
) AS v (category_name, subcategory_name)
JOIN categories c ON c.category_name = v.category_name;

-- ---------------------------------------------------------------------
-- Performers: artists with tags, and teams with their home venue
-- ---------------------------------------------------------------------
INSERT INTO tags (tag_name) VALUES
  ('Heavy Metal'), ('Thrash Metal'), ('Groove Metal');

INSERT INTO artists (artist_name, about) VALUES
  ('Metallica', 'American heavy metal band formed in Los Angeles in 1981.'),
  ('Pantera',   'American heavy metal band formed in Arlington, Texas, in 1981.');

INSERT INTO artist_tags (artist_id, tag_id)
SELECT a.artist_id, t.tag_id
FROM (VALUES
  ('Metallica', 'Heavy Metal'),
  ('Metallica', 'Thrash Metal'),
  ('Pantera',   'Heavy Metal'),
  ('Pantera',   'Groove Metal')
) AS v (artist_name, tag_name)
JOIN artists a ON a.artist_name = v.artist_name
JOIN tags t ON t.tag_name = v.tag_name;

INSERT INTO teams (team_name, subcategory_id, venue_id)
SELECT v.team_name, sc.subcategory_id, ve.venue_id
FROM (VALUES ('New York Giants'), ('New York Jets')) AS v (team_name)
CROSS JOIN subcategories sc
CROSS JOIN venues ve
WHERE sc.subcategory_name = 'NFL'
  AND ve.venue_name = 'MetLife Stadium';

-- ---------------------------------------------------------------------
-- Seating: one venue, two layouts, 20 seats each
-- ---------------------------------------------------------------------
-- Each layout belongs to the organization whose events use it (V3); the
-- venue itself has no creating organization (created_by_org NULL: nobody
-- can edit it through the API).
INSERT INTO layouts (org_id, venue_id, layout_name, image_path)
SELECT o.org_id, ve.venue_id, v.layout_name, v.image_path
FROM (VALUES
  ('Live Nation',     'Concert - End Stage', 'layouts/metlife-stadium/concert-end-stage.png'),
  ('New York Giants', 'Football',            'layouts/metlife-stadium/football.png')
) AS v (org_name, layout_name, image_path)
JOIN organizations o ON o.org_name = v.org_name
CROSS JOIN venues ve
WHERE ve.venue_name = 'MetLife Stadium'
ORDER BY v.layout_name; -- stable IDs (see Events below)

-- Section names may repeat across layouts ("Lower Level 111" exists in both).
INSERT INTO sections (layout_id, section_name)
SELECT l.layout_id, v.section_name
FROM (VALUES
  ('Concert - End Stage', 'Floor'),
  ('Concert - End Stage', 'Lower Level 111'),
  ('Football',            'Lower Level 111'),
  ('Football',            'Lower Level 139')
) AS v (layout_name, section_name)
JOIN layouts l ON l.layout_name = v.layout_name
ORDER BY l.layout_id, v.section_name;

-- Each listed row gets seats 1 to 5: 8 rows x 5 = 40 seats.
INSERT INTO seats (section_id, row_label, seat_number, seat_rating)
SELECT s.section_id, v.row_label, n::text, v.seat_rating
FROM (VALUES
  ('Concert - End Stage', 'Floor',           'A', 5),
  ('Concert - End Stage', 'Floor',           'B', 4),
  ('Concert - End Stage', 'Lower Level 111', '1', 3),
  ('Concert - End Stage', 'Lower Level 111', '2', 3),
  ('Football',            'Lower Level 111', '1', 5),
  ('Football',            'Lower Level 111', '2', 4),
  ('Football',            'Lower Level 139', '1', 3),
  ('Football',            'Lower Level 139', '2', 2)
) AS v (layout_name, section_name, row_label, seat_rating)
JOIN layouts l ON l.layout_name = v.layout_name
JOIN sections s ON s.layout_id = l.layout_id AND s.section_name = v.section_name
CROSS JOIN generate_series(1, 5) AS n
ORDER BY s.section_id, v.row_label, n; -- seat IDs follow the map: A1, A2, ... B5, then the next section

-- ---------------------------------------------------------------------
-- Events. The venue is taken from the layout, so the composite foreign
-- key (layout_id, venue_id) is satisfied by construction.
--
-- ORDER BY fixes the IDs: rows coming out of a join have no guaranteed
-- order, so without it the IDs could change between runs. With it, the
-- concert is always event 1, Night 2 is 2 and the football game is 3.
-- ---------------------------------------------------------------------
INSERT INTO events (
  org_id, venue_id, layout_id, subcategory_id,
  event_name, event_status, ticket_limit, starts_at, ends_at
)
SELECT
  o.org_id, l.venue_id, l.layout_id, sc.subcategory_id,
  v.event_name, v.event_status, v.ticket_limit,
  pg_temp.ny(v.in_days, v.starts), pg_temp.ny(v.in_days, v.ends)
FROM (VALUES
  (1, 'Live Nation',     'Concert - End Stage', 'Heavy Metal', 'Metallica: M72 World Tour',           'published', 6, 90, '19:30'::time, '23:30'::time),
  (2, 'Live Nation',     'Concert - End Stage', 'Heavy Metal', 'Metallica: M72 World Tour (Night 2)', 'draft',     6, 92, '19:30',       '23:30'),
  (3, 'New York Giants', 'Football',            'NFL',         'New York Giants vs. New York Jets',   'published', 8, 45, '13:00',       '16:30')
) AS v (ord, org_name, layout_name, subcategory_name, event_name, event_status, ticket_limit, in_days, starts, ends)
JOIN organizations o ON o.org_name = v.org_name
JOIN layouts l ON l.layout_name = v.layout_name
JOIN subcategories sc ON sc.subcategory_name = v.subcategory_name
ORDER BY v.ord;

INSERT INTO event_artists (event_id, artist_id)
SELECT e.event_id, a.artist_id
FROM events e
CROSS JOIN artists a
WHERE e.event_name LIKE 'Metallica: M72 World Tour%';

INSERT INTO event_matches (event_id, team1_id, team2_id, starts_at, ends_at)
SELECT e.event_id, home.team_id, away.team_id, e.starts_at, e.ends_at
FROM events e
JOIN teams home ON home.team_name = 'New York Giants'
JOIN teams away ON away.team_name = 'New York Jets'
WHERE e.event_name = 'New York Giants vs. New York Jets';

-- ---------------------------------------------------------------------
-- Releases (price tiers) and their sale windows
-- ---------------------------------------------------------------------
INSERT INTO releases (event_id, release_name, release_type, price)
SELECT e.event_id, v.release_name, v.release_type, v.price
FROM (VALUES
  ('Metallica: M72 World Tour',           'Floor VIP Package', 'vip',      450.00),
  ('Metallica: M72 World Tour',           'Floor Reserved',    'standard', 199.00),
  ('Metallica: M72 World Tour',           'Lower Level',       'standard', 129.50),
  ('Metallica: M72 World Tour',           'Production Hold',   'standard', 129.50),
  ('Metallica: M72 World Tour (Night 2)', 'General Admission', 'standard', 119.00),
  ('New York Giants vs. New York Jets',   'Sideline Club',     'vip',      650.00),
  ('New York Giants vs. New York Jets',   'Sideline',          'standard', 185.00),
  ('New York Giants vs. New York Jets',   'End Zone',          'standard',  95.00)
) AS v (event_name, release_name, release_type, price)
JOIN events e ON e.event_name = v.event_name
ORDER BY e.event_id, v.price DESC, v.release_name; -- stable IDs, as for events

-- Windows open at 10:00 New York time. A window without an end day closes
-- when the event starts. Production Hold and Night 2 get no windows.
-- A presale code belongs to one release of its event: no two releases of an
-- event share one (the database refuses it, decided 2026-12-10).
INSERT INTO release_windows (release_id, event_id, starts_at, ends_at, presale_code)
SELECT
  r.release_id,
  r.event_id,
  pg_temp.ny(v.opens_in_days, '10:00'),
  COALESCE(pg_temp.ny(v.closes_in_days, '10:00'), e.starts_at),
  v.presale_code
FROM (VALUES
  ('Metallica: M72 World Tour',         'Floor VIP Package', -2,    5, 'METALLICA26'), -- presale, on now
  ('Metallica: M72 World Tour',         'Floor VIP Package',  5, NULL, NULL),          -- public, opens in 5 days
  ('Metallica: M72 World Tour',         'Floor Reserved',    -1, NULL, NULL),          -- public, on now
  ('Metallica: M72 World Tour',         'Lower Level',        7, NULL, NULL),          -- public, opens in a week
  ('New York Giants vs. New York Jets', 'Sideline Club',     -3, NULL, NULL),
  ('New York Giants vs. New York Jets', 'Sideline',          -3, NULL, NULL),
  ('New York Giants vs. New York Jets', 'End Zone',          -3, NULL, NULL)
) AS v (event_name, release_name, opens_in_days, closes_in_days, presale_code)
JOIN events e ON e.event_name = v.event_name
JOIN releases r ON r.event_id = e.event_id AND r.release_name = v.release_name;

-- ---------------------------------------------------------------------
-- Tickets: one per seat on sale, all 'available'.
--
-- Seats are looked up only in the event's OWN layout (sections.layout_id =
-- events.layout_id). That is the rule "a ticket's seat is in its event's
-- layout", which the database can't enforce; the check at the end verifies
-- it. The release must belong to the same event, which the composite
-- foreign key (release_id, event_id) does enforce.
-- ---------------------------------------------------------------------
INSERT INTO tickets (event_id, seat_id, release_id)
SELECT e.event_id, st.seat_id, r.release_id
FROM (VALUES
  ('Metallica: M72 World Tour',         'Floor',           'A', 1, 5, 'Floor VIP Package'),
  ('Metallica: M72 World Tour',         'Floor',           'B', 1, 4, 'Floor Reserved'), -- B5 has no ticket
  ('Metallica: M72 World Tour',         'Lower Level 111', '1', 1, 5, 'Lower Level'),
  ('Metallica: M72 World Tour',         'Lower Level 111', '2', 1, 3, 'Lower Level'),
  ('Metallica: M72 World Tour',         'Lower Level 111', '2', 4, 5, 'Production Hold'),
  ('New York Giants vs. New York Jets', 'Lower Level 111', '1', 1, 5, 'Sideline Club'),
  ('New York Giants vs. New York Jets', 'Lower Level 111', '2', 1, 5, 'Sideline'),
  ('New York Giants vs. New York Jets', 'Lower Level 139', '1', 1, 5, 'End Zone'),
  ('New York Giants vs. New York Jets', 'Lower Level 139', '2', 1, 5, 'End Zone')
) AS v (event_name, section_name, row_label, first_seat, last_seat, release_name)
JOIN events e ON e.event_name = v.event_name
JOIN sections sec ON sec.layout_id = e.layout_id AND sec.section_name = v.section_name
JOIN seats st ON st.section_id = sec.section_id
  AND st.row_label = v.row_label
  AND st.seat_number::int BETWEEN v.first_seat AND v.last_seat
JOIN releases r ON r.event_id = e.event_id AND r.release_name = v.release_name
ORDER BY e.event_id, st.seat_id; -- stable IDs, as for events

-- ---------------------------------------------------------------------
-- Checks. A failed ASSERT aborts the transaction, so a broken seed never
-- lands in the database.
-- ---------------------------------------------------------------------
DO $$
DECLARE
  concert  bigint := (SELECT event_id FROM events WHERE event_name = 'Metallica: M72 World Tour');
  football bigint := (SELECT event_id FROM events WHERE event_name = 'New York Giants vs. New York Jets');
BEGIN
  ASSERT (SELECT count(*) FROM seats) = 40, 'expected 40 seats';
  ASSERT (SELECT count(*) FROM tickets WHERE event_id = concert) = 19, 'concert: expected 19 tickets';
  ASSERT (SELECT count(*) FROM tickets WHERE event_id = football) = 20, 'football: expected 20 tickets';
  ASSERT NOT EXISTS (
    SELECT 1 FROM tickets WHERE event_id NOT IN (concert, football)
  ), 'the draft event should have no tickets';

  ASSERT NOT EXISTS (
    SELECT 1
    FROM tickets t
    JOIN events e ON e.event_id = t.event_id
    JOIN seats st ON st.seat_id = t.seat_id
    JOIN sections sec ON sec.section_id = st.section_id
    WHERE sec.layout_id <> e.layout_id
  ), 'a ticket''s seat is outside its event''s layout';

  ASSERT (
    SELECT count(*)
    FROM releases r
    WHERE r.event_id = concert
      AND NOT EXISTS (SELECT 1 FROM release_windows w WHERE w.release_id = r.release_id)
  ) = 1, 'concert: expected exactly one release with no windows (Production Hold)';

  ASSERT (
    SELECT count(*)
    FROM events e
    JOIN sections sec ON sec.layout_id = e.layout_id
    JOIN seats st ON st.section_id = sec.section_id
    LEFT JOIN tickets t ON t.event_id = e.event_id AND t.seat_id = st.seat_id
    WHERE e.event_id = concert AND t.ticket_id IS NULL
  ) = 1, 'concert: expected exactly one seat without a ticket (Floor B5)';

  ASSERT NOT EXISTS (
    SELECT 1 FROM tickets WHERE ticket_status <> 'available'
  ), 'every seeded ticket should be available';

  ASSERT (SELECT count(*) FROM users) = 2, 'expected the two organizer accounts';
  ASSERT (
    SELECT count(*)
    FROM organization_members m
    JOIN organizations o ON o.org_id = m.org_id
    JOIN users u ON u.user_id = m.user_id
    WHERE o.org_name = 'Live Nation' AND u.email = 'owner@organizer.dev.test'
      AND m.member_role = 'owner'
  ) = 1 AND (SELECT count(*) FROM organization_members) = 1,
    'expected exactly one member: the owner of Live Nation';
END
$$;

COMMIT;

-- ---------------------------------------------------------------------
-- Summary, for a quick look after running
-- ---------------------------------------------------------------------
SELECT
  e.event_id,
  e.event_name,
  e.event_status,
  r.release_name,
  r.release_type,
  r.price,
  count(DISTINCT t.ticket_id) AS tickets,
  count(DISTINCT w.window_id) AS windows,
  min(w.starts_at) AT TIME ZONE 'America/New_York' AS first_window_opens_ny
FROM events e
JOIN releases r ON r.event_id = e.event_id
LEFT JOIN tickets t ON t.release_id = r.release_id
LEFT JOIN release_windows w ON w.release_id = r.release_id
GROUP BY e.event_id, e.event_name, e.event_status, r.release_id, r.release_name, r.release_type, r.price
ORDER BY e.event_id, r.price DESC, r.release_name;
