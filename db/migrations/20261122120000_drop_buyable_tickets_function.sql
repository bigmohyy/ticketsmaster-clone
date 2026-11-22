-- +goose Up
-- Undo 20261120230000_buyable_tickets_function (decided 2026-11-21): the
-- "buyable now" rule is back to being written in both queries,
-- ListSectionAvailability and ListBuyableTickets, with a database test
-- checking they agree. The shared function needed an empty placeholder view
-- for sqlc 1.29 to read its columns. That migration was already committed and
-- pushed, so it stays as it is (committed migrations are frozen) and this one
-- removes what it created. The function is dropped first: it depends on the
-- view as its return type.
DROP FUNCTION buyable_tickets (bigint, bigint, timestamptz, bigint, bigint, text, int);

DROP VIEW buyable_ticket;

-- +goose Down
-- Recreates exactly what 20261120230000 created.
-- buyable_tickets is the one place the "buyable now" rule lives in SQL
-- (decision 13). The sections summary and the ticket list both read from it,
-- so they can't drift apart. The same rule exists in Go for section detail
-- (seatStatus in internal/catalog/service.go); a database test checks the
-- two agree, including at the exact moment a window opens or closes.
--
-- A ticket is buyable at p_now when:
--   - it is 'available', and its event is not cancelled;
--   - its seat is in the event's layout (p_layout_id);
--   - its release has a sale window open at p_now: starts_at <= now < ends_at.
-- It is a presale ticket when only presale windows are open; a public
-- window open at the same time wins.
--
-- The filters are optional (NULL = no filter): price range in cents and
-- release type. p_quantity keeps only sections with at least that many
-- matching tickets (1 = no filter), counted after the other filters.
--
-- LANGUAGE sql + STABLE + a single SELECT lets Postgres inline the function
-- into the query that calls it, so it is planned as if the SQL were written
-- there: no extra cost for the reuse.
-- buyable_ticket only declares the shape of the rows buyable_tickets
-- returns; it holds no data (WHERE false). It is a view rather than
-- RETURNS TABLE (...) because sqlc 1.29 can only read the columns of a
-- function that returns the rows of a table or view. seat_rating is the
-- only column that can be NULL (a seat with no rating).
CREATE VIEW
  buyable_ticket AS
SELECT
  0::bigint AS ticket_id,
  0::bigint AS section_id,
  ''::text AS section_name,
  ''::text AS row_label,
  ''::text AS seat_number,
  NULL::smallint AS seat_rating,
  0::int AS rating_key,
  0::bigint AS price_cents,
  false AS presale,
  0::bigint AS release_id,
  ''::text AS release_name,
  ''::text AS release_type
WHERE
  false;

-- +goose StatementBegin
CREATE FUNCTION
  buyable_tickets (
    p_event_id bigint,
    p_layout_id bigint,
    p_now timestamptz,
    p_min_price bigint,
    p_max_price bigint,
    p_release_type text,
    p_quantity int
  ) RETURNS SETOF buyable_ticket LANGUAGE sql STABLE AS $$
  WITH
    open_releases AS (
      SELECT
        w.release_id,
        bool_or(w.presale_code IS NULL) AS public_open
      FROM
        release_windows w
        JOIN releases r ON r.release_id = w.release_id
      WHERE
        r.event_id = p_event_id
        AND w.starts_at <= p_now
        AND w.ends_at > p_now
      GROUP BY
        w.release_id
    ),
    buyable AS (
      SELECT
        t.ticket_id,
        st.section_id,
        sec.section_name,
        st.row_label,
        st.seat_number,
        st.seat_rating,
        coalesce(st.seat_rating, 0)::int AS rating_key,
        (r.price * 100)::bigint AS price_cents,
        NOT o.public_open AS presale,
        r.release_id,
        r.release_name,
        r.release_type
      FROM
        tickets t
        JOIN events e ON e.event_id = t.event_id
        JOIN releases r ON r.release_id = t.release_id
        JOIN open_releases o ON o.release_id = t.release_id
        JOIN seats st ON st.seat_id = t.seat_id
        JOIN sections sec ON sec.section_id = st.section_id
      WHERE
        t.event_id = p_event_id
        AND sec.layout_id = p_layout_id
        AND t.ticket_status = 'available'
        AND e.event_status <> 'cancelled'
        AND (p_min_price IS NULL OR (r.price * 100)::bigint >= p_min_price)
        AND (p_max_price IS NULL OR (r.price * 100)::bigint <= p_max_price)
        AND (p_release_type IS NULL OR r.release_type = p_release_type)
    ),
    big_enough AS (
      SELECT
        b.section_id
      FROM
        buyable b
      GROUP BY
        b.section_id
      HAVING
        count(*) >= p_quantity
    )
  SELECT
    b.ticket_id,
    b.section_id,
    b.section_name,
    b.row_label,
    b.seat_number,
    b.seat_rating,
    b.rating_key,
    b.price_cents,
    b.presale,
    b.release_id,
    b.release_name,
    b.release_type
  FROM
    buyable b
    JOIN big_enough g ON g.section_id = b.section_id
$$;
-- +goose StatementEnd
