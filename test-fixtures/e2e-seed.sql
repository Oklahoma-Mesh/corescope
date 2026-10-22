-- Rows the E2E suites need beyond the captured fixture (Postgres; applied
-- by scripts/e2e-db.sh after e2e-freshen.sql).
BEGIN;

-- #1486/#2104: one transmission heard by three observers, so the packets page
-- has a grouped row. The hash is ComputeContentHash of the raw_hex (the
-- server's hash migration would relabel any other). Old timestamps keep it
-- last in both packet views; the tests reach it by hash with ?timeWindow=0.
-- raw_hex 15... = route type 1, payload type 5. Each observation's raw_hex
-- encodes its own one-hop path (#2104).
INSERT INTO transmissions (id, raw_hex, hash, first_seen, route_type, payload_type, payload_version, decoded_json, channel_hash, from_pubkey)
VALUES (0, '15000102030405060708090a0b0c0d0e0f', 'fae0c9e6d357a814', '2026-05-15T00:00:00Z', 1, 5, 0,
	'{"type":"CHAN","channel":"#test","text":"#1486 fixture"}', NULL, NULL);
INSERT INTO observations (transmission_id, observer_idx, direction, snr, rssi, score, path_json, timestamp, resolved_path, raw_hex) VALUES
	(0, 1, 'rx', 5.0, -95, 0, '["AA"]', extract(epoch FROM timestamptz '2026-05-15T00:00:00Z')::bigint,
		'["aa00000000000000000000000000000000000000000000000000000000000000"]', '1501aa0102030405060708090a0b0c0d0e0f'),
	(0, 2, 'rx', 5.5, -92, 0, '["BB"]', extract(epoch FROM timestamptz '2026-05-15T00:00:00Z')::bigint,
		'["bb00000000000000000000000000000000000000000000000000000000000000"]', '1501bb0102030405060708090a0b0c0d0e0f'),
	(0, 3, 'rx', 6.0, -90, 0, '["CC"]', extract(epoch FROM timestamptz '2026-05-15T00:00:00Z')::bigint,
		'["cc00000000000000000000000000000000000000000000000000000000000000"]', '1501cc0102030405060708090a0b0c0d0e0f');

-- #1791: one GRP_DATA packet (header 0x19: payload type 6, flood; zero-hop
-- path byte, so path_json stays empty) inside the default UI window. The
-- negative id cannot collide with ingested rows.
INSERT INTO transmissions (id, raw_hex, hash, first_seen, route_type, payload_type, payload_version, decoded_json, channel_hash, from_pubkey)
VALUES (-1000000, '19000102030405060708090a0b0c0d0e0f', '17910000deadbeef', to_char(now() AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS"Z"'), 1, 6, 0,
	'{"type":"GRP_DATA","channel":"#test","raw":"deadbeef"}', NULL, NULL);
INSERT INTO observations (transmission_id, observer_idx, direction, snr, rssi, score, path_json, timestamp, resolved_path)
VALUES (-1000000, 1, 'rx', 7.0, -88, 0, '[]', extract(epoch FROM now())::bigint, '[]');

-- #2060: a synthetic Path Inspector topology. Three-byte prefixes meet path
-- trust without changing production thresholds; the shared middle prefix
-- offers two GPS routes, Start-North-End and Start-South-End. The server
-- loads the persisted graph at startup; saturated counts keep both routes
-- above the speculative score cutoff.
INSERT INTO nodes (public_key, name, role, lat, lon, first_seen, last_seen, advert_count)
SELECT pk, name, 'repeater', lat, lon,
	to_char((now() - interval '1 day') AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS"Z"'),
	to_char((now() - interval '1 hour') AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS"Z"'), 1
FROM (VALUES
	('f206010000000000000000000000000000000000000000000000000000000000', 'Fixture Path Start', 1.00, 1.00),
	('f206021111111111111111111111111111111111111111111111111111111111', 'Fixture Path North', 1.01, 1.01),
	('f206022222222222222222222222222222222222222222222222222222222222', 'Fixture Path South', 0.99, 1.01),
	('f206030000000000000000000000000000000000000000000000000000000000', 'Fixture Path End', 1.00, 1.02)
) AS v (pk, name, lat, lon)
ON CONFLICT (public_key) DO UPDATE SET name = excluded.name, role = excluded.role, lat = excluded.lat, lon = excluded.lon,
	first_seen = excluded.first_seen, last_seen = excluded.last_seen, advert_count = excluded.advert_count;
INSERT INTO neighbor_edges (node_a, node_b, count, last_seen)
SELECT a, b, 100, to_char(now() AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS"Z"') FROM (VALUES
	('f206010000000000000000000000000000000000000000000000000000000000', 'f206021111111111111111111111111111111111111111111111111111111111'),
	('f206010000000000000000000000000000000000000000000000000000000000', 'f206022222222222222222222222222222222222222222222222222222222222'),
	('f206021111111111111111111111111111111111111111111111111111111111', 'f206030000000000000000000000000000000000000000000000000000000000'),
	('f206022222222222222222222222222222222222222222222222222222222222', 'f206030000000000000000000000000000000000000000000000000000000000')
) AS v (a, b)
ON CONFLICT (node_a, node_b) DO UPDATE SET count = excluded.count, last_seen = excluded.last_seen;

COMMIT;
