-- Shift the E2E fixture's timestamps so the newest is now, keeping their
-- relative order (Postgres; scripts/e2e-db.sh runs it after loading the
-- fixture). Text times are RFC 3339 like the ingestor writes them.
BEGIN;
CREATE FUNCTION pg_temp.shifted(t TEXT, by INTERVAL) RETURNS TEXT LANGUAGE sql AS $$
	SELECT to_char((t::timestamptz + by) AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS"Z"')
$$;
UPDATE nodes SET last_seen = pg_temp.shifted(last_seen, now() - (SELECT max(last_seen::timestamptz) FROM nodes))
WHERE last_seen IS NOT NULL;
UPDATE transmissions SET first_seen = pg_temp.shifted(first_seen, now() - (SELECT max(first_seen::timestamptz) FROM transmissions))
WHERE first_seen IS NOT NULL;
-- Per-node reach filters on observations.timestamp, so those move too.
UPDATE observations SET timestamp = timestamp +
	(SELECT extract(epoch FROM now())::bigint - max(timestamp) FROM observations WHERE timestamp > 0)
WHERE timestamp > 0;
-- A zero timestamp breaks the since-filter: take the transmission's.
UPDATE observations o SET timestamp = extract(epoch FROM t.first_seen::timestamptz)::bigint
FROM transmissions t WHERE t.id = o.transmission_id AND (o.timestamp = 0 OR o.timestamp IS NULL);
-- Fresh observers, so startup does not mark them stale and the map shows them.
UPDATE observers SET last_seen = pg_temp.shifted(last_seen, now() - (SELECT max(last_seen::timestamptz) FROM observers))
WHERE last_seen IS NOT NULL;
UPDATE observers SET inactive = 0 WHERE inactive = 1;
UPDATE neighbor_edges SET last_seen = pg_temp.shifted(last_seen, now() - (SELECT max(last_seen::timestamptz) FROM neighbor_edges))
WHERE last_seen IS NOT NULL;
COMMIT;
