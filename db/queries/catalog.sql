-- name: GetEvent :one
-- GetEvent returns one event by ID, whatever its status. Columns are listed
-- one by one rather than SELECT *, so adding a column to the table never
-- silently changes what this query returns.
SELECT
  event_id,
  event_name,
  event_status,
  starts_at,
  ends_at
FROM
  events
WHERE
  event_id = $1;
