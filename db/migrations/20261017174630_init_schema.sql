-- +goose Up
CREATE TABLE
  organizations (
    org_id BIGSERIAL PRIMARY KEY,
    org_name text NOT NULL UNIQUE,
    org_email text NOT NULL UNIQUE,
    password_hash text NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now (),
    updated_at timestamptz NOT NULL DEFAULT now (),
    CHECK (org_email = lower(org_email))
  );

CREATE TABLE
  users (
    user_id BIGSERIAL PRIMARY KEY,
    email text NOT NULL UNIQUE,
    password_hash text NOT NULL,
    first_name text NOT NULL,
    last_name text NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now (),
    updated_at timestamptz NOT NULL DEFAULT now (),
    CHECK (email = lower(email))
  );

CREATE TABLE
  cities (
    city_id BIGSERIAL PRIMARY KEY,
    city_name text NOT NULL,
    country text NOT NULL,
    latitude numeric(8, 6) CHECK (latitude BETWEEN -90 AND 90),
    longitude numeric(9, 6) CHECK (longitude BETWEEN -180 AND 180),
    created_at timestamptz NOT NULL DEFAULT now (),
    updated_at timestamptz NOT NULL DEFAULT now (),
    UNIQUE (country, city_name)
  );

CREATE TABLE
  venues (
    venue_id BIGSERIAL PRIMARY KEY,
    venue_name text NOT NULL,
    city_id bigint NOT NULL REFERENCES cities (city_id) ON DELETE RESTRICT,
    venue_details jsonb NOT NULL DEFAULT '{}',
    created_at timestamptz NOT NULL DEFAULT now (),
    updated_at timestamptz NOT NULL DEFAULT now (),
    UNIQUE (city_id, venue_name)
  );

CREATE TABLE
  categories (
    category_id BIGSERIAL PRIMARY KEY,
    category_name text NOT NULL UNIQUE,
    created_at timestamptz NOT NULL DEFAULT now (),
    updated_at timestamptz NOT NULL DEFAULT now ()
  );

CREATE TABLE
  subcategories (
    subcategory_id BIGSERIAL PRIMARY KEY,
    category_id bigint NOT NULL REFERENCES categories (category_id) ON DELETE RESTRICT,
    subcategory_name text NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now (),
    updated_at timestamptz NOT NULL DEFAULT now (),
    UNIQUE (category_id, subcategory_name)
  );

CREATE TABLE
  teams (
    team_id BIGSERIAL PRIMARY KEY,
    team_name text NOT NULL,
    subcategory_id bigint NOT NULL REFERENCES subcategories (subcategory_id) ON DELETE CASCADE, -- deleting a sport deletes its teams
    venue_id bigint NOT NULL REFERENCES venues (venue_id) ON DELETE RESTRICT, -- home venue
    created_at timestamptz NOT NULL DEFAULT now (),
    updated_at timestamptz NOT NULL DEFAULT now (),
    UNIQUE (subcategory_id, team_name)
  );

CREATE TABLE
  tags (
    tag_id BIGSERIAL PRIMARY KEY,
    tag_name text NOT NULL UNIQUE,
    created_at timestamptz NOT NULL DEFAULT now (),
    updated_at timestamptz NOT NULL DEFAULT now ()
  );

CREATE TABLE
  artists (
    artist_id BIGSERIAL PRIMARY KEY,
    artist_name text NOT NULL,
    gallery jsonb NOT NULL DEFAULT '[]',
    about text,
    created_at timestamptz NOT NULL DEFAULT now (),
    updated_at timestamptz NOT NULL DEFAULT now ()
  );

CREATE TABLE
  artist_tags (
    artist_id bigint NOT NULL REFERENCES artists (artist_id) ON DELETE CASCADE,
    tag_id bigint NOT NULL REFERENCES tags (tag_id) ON DELETE CASCADE,
    PRIMARY KEY (artist_id, tag_id)
  );

-- =====================================================================
-- SEATING  (venue -> layouts -> sections -> seats)
-- =====================================================================
-- One venue can have several configurations (concert, football, ...).
CREATE TABLE
  layouts (
    layout_id BIGSERIAL PRIMARY KEY,
    venue_id bigint NOT NULL REFERENCES venues (venue_id) ON DELETE CASCADE,
    layout_name text NOT NULL,
    image_path text NOT NULL, -- object-storage key of the seat-map image
    created_at timestamptz NOT NULL DEFAULT now (),
    updated_at timestamptz NOT NULL DEFAULT now (),
    UNIQUE (venue_id, layout_name),
    UNIQUE (layout_id, venue_id) -- lets events check their layout belongs to their venue
  );

CREATE TABLE
  sections (
    section_id BIGSERIAL PRIMARY KEY,
    layout_id bigint NOT NULL REFERENCES layouts (layout_id) ON DELETE CASCADE,
    section_name text NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now (),
    updated_at timestamptz NOT NULL DEFAULT now (),
    UNIQUE (layout_id, section_name)
  );

CREATE TABLE
  seats (
    seat_id BIGSERIAL PRIMARY KEY,
    section_id bigint NOT NULL REFERENCES sections (section_id) ON DELETE CASCADE,
    row_label text NOT NULL,
    seat_number text NOT NULL,
    seat_rating smallint CHECK (seat_rating BETWEEN 1 AND 5), -- seat quality score (for now)
    created_at timestamptz NOT NULL DEFAULT now (),
    updated_at timestamptz NOT NULL DEFAULT now (),
    UNIQUE (section_id, row_label, seat_number)
  );

-- =====================================================================
-- EVENTS
-- =====================================================================
CREATE TABLE
  events (
    event_id BIGSERIAL PRIMARY KEY,
    org_id bigint NOT NULL REFERENCES organizations (org_id) ON DELETE RESTRICT, -- organizer / first-hand seller
    venue_id bigint NOT NULL REFERENCES venues (venue_id) ON DELETE RESTRICT,
    layout_id bigint NOT NULL, -- which seating configuration of the venue this event uses
    subcategory_id bigint NOT NULL REFERENCES subcategories (subcategory_id) ON DELETE RESTRICT,
    event_name text NOT NULL,
    event_status text NOT NULL DEFAULT 'draft' CHECK (
      event_status IN ('draft', 'published', 'postponed', 'cancelled')
    ),
    ticket_limit integer NOT NULL CHECK (ticket_limit > 0), -- max tickets one user can buy
    starts_at timestamptz NOT NULL,
    ends_at timestamptz NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now (),
    updated_at timestamptz NOT NULL DEFAULT now (),
    -- the layout must belong to the SAME venue as the event
    FOREIGN KEY (layout_id, venue_id) REFERENCES layouts (layout_id, venue_id) ON DELETE RESTRICT,
    CHECK (ends_at > starts_at)
  );

CREATE TABLE
  event_artists (
    event_id bigint NOT NULL REFERENCES events (event_id) ON DELETE CASCADE,
    artist_id bigint NOT NULL REFERENCES artists (artist_id) ON DELETE RESTRICT,
    PRIMARY KEY (event_id, artist_id)
  );

CREATE TABLE
  event_matches (
    match_id BIGSERIAL PRIMARY KEY,
    event_id bigint NOT NULL REFERENCES events (event_id) ON DELETE CASCADE,
    team1_id bigint NOT NULL REFERENCES teams (team_id) ON DELETE RESTRICT,
    team2_id bigint NOT NULL REFERENCES teams (team_id) ON DELETE RESTRICT,
    starts_at timestamptz NOT NULL,
    ends_at timestamptz NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now (),
    updated_at timestamptz NOT NULL DEFAULT now (),
    CHECK (team1_id <> team2_id),
    CHECK (ends_at > starts_at)
  );

-- =====================================================================
-- RELEASES  (event -> releases -> release_windows)
-- A release is a price tier of an event ("Early Bird", "General", "VIP").
-- =====================================================================
CREATE TABLE
  releases (
    release_id BIGSERIAL PRIMARY KEY,
    event_id bigint NOT NULL REFERENCES events (event_id) ON DELETE CASCADE,
    release_name text NOT NULL,
    release_type text NOT NULL DEFAULT 'standard' CHECK (release_type IN ('standard', 'vip')),
    price numeric(10, 2) NOT NULL CHECK (price >= 0),
    created_at timestamptz NOT NULL DEFAULT now (),
    updated_at timestamptz NOT NULL DEFAULT now (),
    UNIQUE (event_id, release_name),
    UNIQUE (release_id, event_id)
  );

-- When a release is on sale. A release can have several windows,
CREATE TABLE
  release_windows (
    window_id BIGSERIAL PRIMARY KEY,
    release_id bigint NOT NULL REFERENCES releases (release_id) ON DELETE CASCADE,
    starts_at timestamptz NOT NULL,
    ends_at timestamptz NOT NULL,
    presale_code text, -- NULL = public window, anyone can buy
    created_at timestamptz NOT NULL DEFAULT now (),
    updated_at timestamptz NOT NULL DEFAULT now (),
    CHECK (ends_at > starts_at)
  );

-- =====================================================================
-- CHECKOUT  (hold -> payment -> order)
-- =====================================================================
CREATE TABLE
  holds (
    hold_id BIGSERIAL PRIMARY KEY,
    user_id bigint NOT NULL REFERENCES users (user_id) ON DELETE RESTRICT,
    event_id bigint NOT NULL REFERENCES events (event_id) ON DELETE RESTRICT,
    hold_status text NOT NULL DEFAULT 'active' CHECK (
      hold_status IN ('active', 'converted', 'released', 'expired')
    ), -- ghaleban ha-remove converted
    expires_at timestamptz NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now (),
    updated_at timestamptz NOT NULL DEFAULT now (),
    UNIQUE (hold_id, event_id)
  );

-- maynfa3sh user yebaa 3ando 2 active holds for the same event.
CREATE UNIQUE INDEX holds_one_active_per_user_event_idx ON holds (user_id, event_id)
WHERE
  hold_status = 'active';

-- For the cleanup job: quickly find active holds whose expires_at has passed.
CREATE INDEX holds_active_expires_at_idx ON holds (expires_at)
WHERE
  hold_status = 'active';

CREATE TABLE
  payment_providers (
    provider_id BIGSERIAL PRIMARY KEY,
    provider_name text NOT NULL UNIQUE,
    created_at timestamptz NOT NULL DEFAULT now (),
    updated_at timestamptz NOT NULL DEFAULT now ()
  );

-- One payment attempt for a hold. Created as 'pending' when checkout starts;
CREATE TABLE
  payments (
    payment_id BIGSERIAL PRIMARY KEY,
    user_id bigint NOT NULL REFERENCES users (user_id) ON DELETE RESTRICT,
    hold_id bigint NOT NULL REFERENCES holds (hold_id) ON DELETE RESTRICT,
    provider_id bigint NOT NULL REFERENCES payment_providers (provider_id) ON DELETE RESTRICT,
    provider_payment_id text NOT NULL,
    amount numeric(10, 2) NOT NULL CHECK (amount >= 0),
    currency char(3) NOT NULL,
    payment_status text NOT NULL DEFAULT 'pending' CHECK (
      payment_status IN ('pending', 'succeeded', 'failed', 'refunded')
    ),
    created_at timestamptz NOT NULL DEFAULT now (),
    updated_at timestamptz NOT NULL DEFAULT now (),
    UNIQUE (provider_id, provider_payment_id) -- one provider session can't be recorded as two payments
  );

-- At most one pending or succeeded payment per hold: no double checkout, no double charge.
CREATE UNIQUE INDEX payments_one_live_per_hold_idx ON payments (hold_id)
WHERE
  payment_status IN ('pending', 'succeeded');

CREATE TABLE
  orders (
    order_id BIGSERIAL PRIMARY KEY,
    user_id bigint NOT NULL REFERENCES users (user_id) ON DELETE RESTRICT,
    payment_id bigint NOT NULL UNIQUE REFERENCES payments (payment_id) ON DELETE RESTRICT, -- every order is paid by exactly one payment
    order_status text NOT NULL DEFAULT 'paid' CHECK (order_status IN ('paid', 'cancelled', 'refunded')),
    total_amount numeric(10, 2) NOT NULL CHECK (total_amount >= 0),
    created_at timestamptz NOT NULL DEFAULT now (),
    updated_at timestamptz NOT NULL DEFAULT now ()
  );

CREATE TABLE
  tickets (
    ticket_id BIGSERIAL PRIMARY KEY,
    event_id bigint NOT NULL REFERENCES events (event_id) ON DELETE RESTRICT,
    seat_id bigint NOT NULL REFERENCES seats (seat_id) ON DELETE RESTRICT,
    release_id bigint NOT NULL, -- price tier; the price is read from releases.price
    hold_id bigint, -- set while someone is checking out
    owner_id bigint REFERENCES users (user_id) ON DELETE RESTRICT,
    held_price numeric(10, 2) CHECK (held_price >= 0), -- price locked at hold time, so a release price change mid-checkout doesn't affect the buyer
    ticket_status text NOT NULL DEFAULT 'available' CHECK (ticket_status IN ('available', 'held', 'sold')),
    barcode text UNIQUE,
    created_at timestamptz NOT NULL DEFAULT now (),
    updated_at timestamptz NOT NULL DEFAULT now (),
    UNIQUE (event_id, seat_id),
    -- the release must belong to the SAME event as the ticket
    FOREIGN KEY (release_id, event_id) REFERENCES releases (release_id, event_id) ON DELETE RESTRICT,
    -- the hold must be for the SAME event as the ticket (skipped while hold_id is NULL)
    FOREIGN KEY (hold_id, event_id) REFERENCES holds (hold_id, event_id) ON DELETE RESTRICT,
    CHECK (
      ticket_status <> 'held'
      OR (
        hold_id IS NOT NULL
        AND held_price IS NOT NULL
      )
    ), -- held => has hold + locked price
    CHECK (
      ticket_status <> 'available'
      OR (
        hold_id IS NULL
        AND held_price IS NULL
      )
    ), -- free => clean
    CHECK (
      ticket_status <> 'sold'
      OR (
        owner_id IS NOT NULL
        AND barcode IS NOT NULL
      )
    )
  );

CREATE TABLE
  ticket_orders (
    ticket_id bigint NOT NULL REFERENCES tickets (ticket_id) ON DELETE RESTRICT,
    order_id bigint NOT NULL REFERENCES orders (order_id) ON DELETE RESTRICT,
    from_org_id bigint REFERENCES organizations (org_id) ON DELETE RESTRICT, -- first-hand sale
    from_user_id bigint REFERENCES users (user_id) ON DELETE RESTRICT, -- resale
    sale_price numeric(10, 2) NOT NULL CHECK (sale_price >= 0), -- what was paid THIS time
    created_at timestamptz NOT NULL DEFAULT now (),
    PRIMARY KEY (ticket_id, order_id),
    CHECK (num_nonnulls (from_org_id, from_user_id) = 1) -- exactly one seller
  );

CREATE INDEX teams_venue_id_idx ON teams (venue_id);

CREATE INDEX artist_tags_tag_id_idx ON artist_tags (tag_id);

CREATE INDEX events_org_id_idx ON events (org_id);

CREATE INDEX events_venue_id_idx ON events (venue_id);

CREATE INDEX events_layout_id_idx ON events (layout_id);

CREATE INDEX events_subcategory_id_idx ON events (subcategory_id);

CREATE INDEX event_artists_artist_id_idx ON event_artists (artist_id);

CREATE INDEX event_matches_event_id_idx ON event_matches (event_id);

CREATE INDEX event_matches_team1_id_idx ON event_matches (team1_id);

CREATE INDEX event_matches_team2_id_idx ON event_matches (team2_id);

CREATE INDEX release_windows_release_id_idx ON release_windows (release_id);

CREATE INDEX holds_user_id_idx ON holds (user_id);

CREATE INDEX holds_event_id_idx ON holds (event_id);

CREATE INDEX payments_user_id_idx ON payments (user_id);

CREATE INDEX payments_hold_id_idx ON payments (hold_id);

CREATE INDEX orders_user_id_idx ON orders (user_id);

CREATE INDEX tickets_seat_id_idx ON tickets (seat_id);

CREATE INDEX tickets_release_id_idx ON tickets (release_id);

CREATE INDEX tickets_hold_id_idx ON tickets (hold_id);

CREATE INDEX tickets_owner_id_idx ON tickets (owner_id);

CREATE INDEX ticket_orders_order_id_idx ON ticket_orders (order_id);

CREATE INDEX ticket_orders_from_user_id_idx ON ticket_orders (from_user_id);

CREATE INDEX ticket_orders_from_org_id_idx ON ticket_orders (from_org_id);

-- +goose Down
DROP TABLE IF EXISTS ticket_orders;

DROP TABLE IF EXISTS tickets;

DROP TABLE IF EXISTS orders;

DROP TABLE IF EXISTS payments;

DROP TABLE IF EXISTS payment_providers;

DROP TABLE IF EXISTS holds;

DROP TABLE IF EXISTS release_windows;

DROP TABLE IF EXISTS releases;

DROP TABLE IF EXISTS event_matches;

DROP TABLE IF EXISTS event_artists;

DROP TABLE IF EXISTS events;

DROP TABLE IF EXISTS seats;

DROP TABLE IF EXISTS sections;

DROP TABLE IF EXISTS layouts;

DROP TABLE IF EXISTS artist_tags;

DROP TABLE IF EXISTS artists;

DROP TABLE IF EXISTS tags;

DROP TABLE IF EXISTS teams;

DROP TABLE IF EXISTS subcategories;

DROP TABLE IF EXISTS categories;

DROP TABLE IF EXISTS venues;

DROP TABLE IF EXISTS cities;

DROP TABLE IF EXISTS users;

DROP TABLE IF EXISTS organizations;