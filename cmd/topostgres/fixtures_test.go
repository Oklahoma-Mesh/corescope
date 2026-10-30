package main

// The SQLite schemas the copy reads, as the last SQLite build left them (read
// from a migrated production database and the users.db migrations), and rows
// that cover each column kind, NULLs, id gaps and the stored text forms.

// analyzerSQLiteDDL is every table the copy requires.
const analyzerSQLiteDDL = `
CREATE TABLE nodes (
	public_key TEXT PRIMARY KEY, name TEXT, role TEXT, lat REAL, lon REAL, last_seen TEXT, first_seen TEXT,
	advert_count INTEGER DEFAULT 0, battery_mv INTEGER, temperature_c REAL, foreign_advert INTEGER DEFAULT 0,
	default_scope TEXT DEFAULT NULL, multibyte_sup INTEGER NOT NULL DEFAULT 0, multibyte_evidence TEXT,
	configured_scope TEXT DEFAULT NULL, configured_scope_at TEXT DEFAULT NULL);
CREATE TABLE inactive_nodes (
	public_key TEXT PRIMARY KEY, name TEXT, role TEXT, lat REAL, lon REAL, last_seen TEXT, first_seen TEXT,
	advert_count INTEGER DEFAULT 0, battery_mv INTEGER, temperature_c REAL, foreign_advert INTEGER DEFAULT 0,
	default_scope TEXT DEFAULT NULL, multibyte_sup INTEGER NOT NULL DEFAULT 0, multibyte_evidence TEXT,
	configured_scope TEXT DEFAULT NULL, configured_scope_at TEXT DEFAULT NULL);
CREATE TABLE observers (
	id TEXT PRIMARY KEY, name TEXT, iata TEXT, last_seen TEXT, first_seen TEXT, packet_count INTEGER DEFAULT 0,
	model TEXT, firmware TEXT, client_version TEXT, radio TEXT, battery_mv INTEGER, uptime_secs INTEGER,
	noise_floor REAL, inactive INTEGER DEFAULT 0, last_packet_at TEXT DEFAULT NULL,
	clock_skew_seconds INTEGER DEFAULT NULL, clock_skew_count_24h INTEGER DEFAULT 0, clock_last_naive_at TEXT DEFAULT NULL,
	can_relay INTEGER DEFAULT 1, can_relay_seen INTEGER DEFAULT 0);
CREATE TABLE transmissions (
	id INTEGER PRIMARY KEY AUTOINCREMENT, raw_hex TEXT NOT NULL, hash TEXT NOT NULL UNIQUE, first_seen TEXT NOT NULL,
	route_type INTEGER, payload_type INTEGER, payload_version INTEGER, decoded_json TEXT, from_pubkey TEXT,
	last_seen INTEGER NOT NULL DEFAULT 0, created_at TEXT DEFAULT (datetime('now')),
	channel_hash TEXT DEFAULT NULL, scope_name TEXT DEFAULT NULL, code1 TEXT DEFAULT NULL, code2 TEXT DEFAULT NULL);
CREATE TABLE observations (
	id INTEGER PRIMARY KEY AUTOINCREMENT, transmission_id INTEGER NOT NULL REFERENCES transmissions(id),
	observer_idx INTEGER, direction TEXT, snr REAL, rssi REAL, score INTEGER, path_json TEXT,
	timestamp INTEGER NOT NULL, resolved_path TEXT, raw_hex TEXT);
CREATE UNIQUE INDEX idx_observations_dedup ON observations(transmission_id, observer_idx, COALESCE(path_json, ''));
CREATE TABLE observer_metrics (
	observer_id TEXT NOT NULL, timestamp TEXT NOT NULL, noise_floor REAL, tx_air_secs INTEGER, rx_air_secs INTEGER,
	recv_errors INTEGER, battery_mv INTEGER, packets_sent INTEGER, packets_recv INTEGER,
	PRIMARY KEY (observer_id, timestamp));
CREATE TABLE dropped_packets (
	id INTEGER PRIMARY KEY AUTOINCREMENT, hash TEXT, raw_hex TEXT, reason TEXT NOT NULL, observer_id TEXT,
	observer_name TEXT, node_pubkey TEXT, node_name TEXT, dropped_at DATETIME DEFAULT CURRENT_TIMESTAMP);
CREATE TABLE neighbor_edges (
	node_a TEXT NOT NULL, node_b TEXT NOT NULL, count INTEGER DEFAULT 1, last_seen TEXT, PRIMARY KEY (node_a, node_b));
CREATE TABLE client_receptions (
	id INTEGER PRIMARY KEY AUTOINCREMENT, rx_pubkey TEXT NOT NULL, heard_key TEXT NOT NULL, heard_keylen INTEGER NOT NULL,
	rssi INTEGER, snr REAL, lat REAL NOT NULL, lon REAL NOT NULL, pos_acc_m REAL, rx_at TEXT NOT NULL,
	ingested_at TEXT NOT NULL, src TEXT NOT NULL, UNIQUE(rx_pubkey, heard_key, rx_at));
CREATE TABLE client_observers (pubkey TEXT PRIMARY KEY, name TEXT, last_seen TEXT);
CREATE TABLE client_rx_observations (
	id INTEGER PRIMARY KEY AUTOINCREMENT, rx_pubkey TEXT NOT NULL, rx_at TEXT NOT NULL, ingested_at TEXT NOT NULL,
	pkt_hash TEXT NOT NULL, route_type INTEGER NOT NULL, payload_type INTEGER NOT NULL, code1 TEXT, code2 TEXT,
	scope_name TEXT, hash_size INTEGER NOT NULL, hop_count INTEGER NOT NULL, path_json TEXT, forwarder TEXT,
	snr REAL, rssi INTEGER, lat REAL NOT NULL, lon REAL NOT NULL, pos_acc_m REAL, UNIQUE(rx_pubkey, pkt_hash, rx_at));
CREATE TABLE client_rf_samples (
	id INTEGER PRIMARY KEY AUTOINCREMENT, rx_pubkey TEXT NOT NULL, sampled_at TEXT NOT NULL, ingested_at TEXT NOT NULL,
	lat REAL NOT NULL, lon REAL NOT NULL, pos_acc_m REAL, stationary INTEGER NOT NULL DEFAULT 0,
	uptime_secs INTEGER NOT NULL, battery_mv INTEGER, queue_len INTEGER, errors INTEGER, noise_floor INTEGER,
	last_rssi INTEGER, last_snr REAL, tx_air_secs INTEGER, rx_air_secs INTEGER, recv INTEGER, sent INTEGER,
	flood_rx INTEGER, direct_rx INTEGER, flood_tx INTEGER, direct_tx INTEGER, recv_errors INTEGER,
	UNIQUE(rx_pubkey, sampled_at));
CREATE TABLE node_declared_regions (
	id INTEGER PRIMARY KEY AUTOINCREMENT, target TEXT NOT NULL, rx_pubkey TEXT NOT NULL, observed_at TEXT NOT NULL,
	ingested_at TEXT NOT NULL, regions_csv TEXT NOT NULL, truncated INTEGER NOT NULL DEFAULT 0,
	lat REAL, lon REAL, pos_acc_m REAL, repeater_clock INTEGER, UNIQUE(target, rx_pubkey, observed_at));
CREATE TABLE advert_route_evidence (
	id INTEGER PRIMARY KEY AUTOINCREMENT, tx_id INTEGER NOT NULL REFERENCES transmissions(id) ON DELETE CASCADE,
	bit INTEGER NOT NULL CHECK(bit IN (1,2)), UNIQUE(tx_id,bit));
CREATE TABLE advert_evidence_backfill (
	id INTEGER PRIMARY KEY CHECK(id=1), tx_cursor INTEGER NOT NULL DEFAULT 0, obs_cursor INTEGER NOT NULL DEFAULT 0);
CREATE TABLE tx_rewrite_feed (
	id INTEGER PRIMARY KEY AUTOINCREMENT, tx_id INTEGER NOT NULL REFERENCES transmissions(id) ON DELETE CASCADE,
	created_at INTEGER NOT NULL DEFAULT (CAST(strftime('%s','now') AS INTEGER)));
`

// optionalSQLiteDDL is the tables an older database may lack.
const optionalSQLiteDDL = `
CREATE TABLE client_node_names (
	id INTEGER PRIMARY KEY AUTOINCREMENT, target TEXT NOT NULL, rx_pubkey TEXT NOT NULL,
	observed_at TEXT NOT NULL, ingested_at TEXT NOT NULL, name TEXT NOT NULL,
	lat REAL, lon REAL, pos_acc_m REAL, repeater_clock INTEGER, UNIQUE(target, rx_pubkey, observed_at));
CREATE TABLE scope_match_totals (id INTEGER PRIMARY KEY CHECK (id = 1), since_unix INTEGER NOT NULL,
	unique_matches INTEGER NOT NULL, explicit_over_derived INTEGER NOT NULL, ambiguous INTEGER NOT NULL,
	none_matches INTEGER NOT NULL, updated_unix INTEGER NOT NULL);
CREATE TABLE key_backfill_state (kind TEXT PRIMARY KEY CHECK(kind IN ('channel','region')), run_fp TEXT NOT NULL,
	cursor INTEGER NOT NULL DEFAULT 0, upper INTEGER NOT NULL DEFAULT 0, rewritten INTEGER NOT NULL DEFAULT 0,
	started_at INTEGER NOT NULL DEFAULT (CAST(strftime('%s','now') AS INTEGER)));
CREATE TABLE key_backfill_done (kind TEXT NOT NULL, key_fp TEXT NOT NULL,
	done_at INTEGER NOT NULL DEFAULT (CAST(strftime('%s','now') AS INTEGER)), PRIMARY KEY(kind, key_fp)) WITHOUT ROWID;
CREATE TABLE _migrations (name TEXT PRIMARY KEY);
CREATE TABLE observer_radios (
	id INTEGER PRIMARY KEY AUTOINCREMENT, observer_id TEXT NOT NULL, radio_id TEXT NOT NULL DEFAULT '',
	radio TEXT NOT NULL, first_seen TEXT NOT NULL, last_seen TEXT NOT NULL);
CREATE INDEX idx_observer_radios_obs ON observer_radios(observer_id, radio_id, first_seen);
CREATE TABLE observation_radios (observation_id INTEGER PRIMARY KEY, radio_id TEXT NOT NULL);
CREATE TABLE observer_neighbor_reports (
	observer_id TEXT PRIMARY KEY, received_at TEXT NOT NULL, reported_at TEXT, neighbor_count INTEGER NOT NULL,
	queried_neighbors INTEGER, self_scopes TEXT, self_default_scope TEXT, neighbors_json TEXT NOT NULL);
CREATE TABLE _async_migrations (name TEXT PRIMARY KEY, status TEXT NOT NULL,
	started_at TEXT NOT NULL DEFAULT (datetime('now')), ended_at TEXT, error TEXT);
`

// analyzerRows fills analyzerSQLiteDDL. Ids have gaps the copy must keep, and
// observer B is deleted so the rowids (the observers' keys) have one too.
const analyzerRows = `
INSERT INTO transmissions (id, raw_hex, hash, first_seen, route_type, payload_type, payload_version, decoded_json,
	from_pubkey, last_seen, channel_hash, scope_name, code1, code2) VALUES
	(1, '0aa', 'aa', '2026-10-22T05:00:00Z', 0, 4, 1, '{"n":1}', 'abcd', 100, '7f', '#tulsa', 'c1', 'c2'),
	(3, '0cc', 'cc', '2026-10-22T05:00:01.5Z', 2, 5, NULL, NULL, NULL, 0, NULL, NULL, NULL, NULL),
	(4, '0dd', 'dd', '2026-10-22T05:00:02Z', 1, 4, 1, '{"n":2}', NULL, 103, '7f', NULL, NULL, NULL);
INSERT INTO observations (id, transmission_id, observer_idx, direction, snr, rssi, score, path_json, timestamp, resolved_path, raw_hex) VALUES
	(1, 1, 1, 'rx', 7.25, -80, 3, '["a1"]', 1000, '["k1"]', 'ff'),
	(2, 1, 3, NULL, -1.5, -101.5, NULL, '[]', 1001, NULL, NULL),
	(5, 4, NULL, NULL, NULL, NULL, NULL, NULL, 1003, NULL, 'ee');
INSERT INTO nodes (public_key, name, role, lat, lon, last_seen, first_seen, advert_count, battery_mv, temperature_c,
	foreign_advert, default_scope, multibyte_sup, multibyte_evidence, configured_scope, configured_scope_at) VALUES
	('aa', 'Alpha', 'repeater', 36.125, -95.75, '2026-10-22T10:00:00Z', '2026-10-01T00:00:00Z', 7, 4100, 20.25,
		0, '#tulsa', 1, 'advert', '#a', '2026-10-22T10:00:00Z'),
	('cc', NULL, NULL, NULL, NULL, NULL, NULL, NULL, NULL, NULL, NULL, NULL, 0, NULL, NULL, NULL);
INSERT INTO inactive_nodes (public_key, role, last_seen, first_seen) VALUES ('bb', 'companion', '2026-09-01T00:00:00Z', '2026-09-01T00:00:00Z');
INSERT INTO observers (id, name, iata, last_seen, first_seen, packet_count, model, noise_floor, can_relay, can_relay_seen) VALUES
	('A', 'A-name', 'TUL', '2026-10-22T10:00:00Z', '2026-10-22T10:00:00Z', 3, 'm', -101.25, 0, 1),
	('B', 'B-name', 'TUL', '2026-10-22T10:00:00Z', '2026-10-22T10:00:00Z', 1, NULL, NULL, 1, 0),
	('C', NULL, NULL, NULL, NULL, 0, NULL, NULL, 1, 0),
	('D', 'D-name', 'OKC', '2026-10-22T11:00:00Z', '2026-10-22T09:00:00Z', 9, NULL, -99, 1, 0);
UPDATE observers SET clock_skew_seconds = -42, clock_skew_count_24h = 2, clock_last_naive_at = '2026-10-22T10:00:00Z',
	inactive = 1, last_packet_at = '2026-10-22T10:00:01Z', battery_mv = 3900, uptime_secs = 86400 WHERE id = 'D';
DELETE FROM observers WHERE id = 'B';
INSERT INTO observer_metrics VALUES
	('AA', '2026-10-20T10:00:00Z', -110.25, 3, NULL, NULL, 4100, NULL, NULL),
	('AA', '2026-10-20T10:05:00Z', -100, 9, NULL, NULL, 4000, NULL, NULL),
	('abcd', '2026-10-20T10:00:00Z', NULL, NULL, NULL, NULL, 3700, 1, 2),
	('BB', '2026-10-20T11:00:00Z', NULL, NULL, NULL, NULL, NULL, NULL, NULL);
INSERT INTO dropped_packets (hash, raw_hex, reason, observer_id, observer_name, node_pubkey, node_name) VALUES
	('h1', 'beef', 'bad signature', 'OBS', 'Obs', 'abcd', 'Node');
INSERT INTO dropped_packets (reason, observer_id, node_pubkey, dropped_at) VALUES ('older', 'O2', 'n2', '2026-10-01 08:00:00');
INSERT INTO dropped_packets (id, reason, dropped_at) VALUES (40, 'gap', '2026-10-02 09:00:00');
INSERT INTO neighbor_edges VALUES ('aa', 'bb', 7, '2026-10-22T03:00:00Z'), ('aa', 'cc', NULL, NULL), ('bb', 'cc', 1, '2026-10-01T00:00:00Z');
INSERT INTO client_receptions (rx_pubkey, heard_key, heard_keylen, rssi, snr, lat, lon, pos_acc_m, rx_at, ingested_at, src) VALUES
	('aa', 'abcd', 2, -101, -3.25, 36.1, -95.9, 12.5, '2026-10-20T10:00:00Z', '2026-10-20T10:00:00Z', 'test'),
	('bb', 'ef01', 2, NULL, NULL, 36.2, -95.8, NULL, '2026-10-20T11:00:00Z', '2026-10-20T11:00:00Z', 'test');
INSERT INTO client_observers VALUES ('aa', 'Alpha', '2026-10-20T10:00:00Z'), ('bb', NULL, NULL);
INSERT INTO client_rx_observations (rx_pubkey, rx_at, ingested_at, pkt_hash, route_type, payload_type, code1, code2, scope_name,
	hash_size, hop_count, path_json, forwarder, snr, rssi, lat, lon, pos_acc_m) VALUES
	('aa', '2026-10-20T10:00:00.123Z', '2026-10-20T10:00:01.000Z', 'abc', 1, 5, 'c1', NULL, '#tulsa', 2, 3, '["aa","bb"]', 'bb', -4.5, -99, 36.1, -95.9, 3);
INSERT INTO client_rf_samples (rx_pubkey, sampled_at, ingested_at, lat, lon, pos_acc_m, stationary, uptime_secs, battery_mv,
	queue_len, errors, noise_floor, last_rssi, last_snr, tx_air_secs, rx_air_secs, recv, sent, flood_rx, direct_rx, flood_tx,
	direct_tx, recv_errors) VALUES
	('aa', '2026-10-20T10:00:00.000Z', '2026-10-20T10:00:01.000Z', 36.125, -95.75, 4.5, 1, 86400, 4100, 0, 2, -112, -80, 6.25,
		11, 22, 33, 44, 5, 6, 7, 8, 9);
INSERT INTO client_rf_samples (rx_pubkey, sampled_at, ingested_at, lat, lon, uptime_secs) VALUES
	('bb', '2026-10-20T11:00:00.000Z', '2026-10-20T11:00:00.000Z', 1, 1, 5);
INSERT INTO node_declared_regions (target, rx_pubkey, observed_at, ingested_at, regions_csv, truncated, lat, lon, pos_acc_m, repeater_clock) VALUES
	('t1', 'rx', '2026-10-21T10:00:00.000Z', '2026-10-21T10:00:00.000Z', 'a,b', 1, 36.5, -95.25, 8, 99),
	('t2', 'rx', '2026-10-21T11:00:00.000Z', '2026-10-21T11:00:00.000Z', '', 0, NULL, NULL, NULL, NULL);
INSERT INTO advert_route_evidence (id, tx_id, bit) VALUES (3, 1, 1), (8, 1, 2), (9, 3, 1);
INSERT INTO advert_evidence_backfill (id, tx_cursor, obs_cursor) VALUES (1, 48276, 121779);
INSERT INTO tx_rewrite_feed (tx_id) VALUES (1), (3);
INSERT INTO tx_rewrite_feed (id, tx_id, created_at) VALUES (90, 1, 1234);
`

// optionalRows fills optionalSQLiteDDL.
const optionalRows = `
INSERT INTO client_node_names (target, rx_pubkey, observed_at, ingested_at, name, lat) VALUES
	('aa01', 'r1', '2026-10-22T01:00:00Z', '2026-10-22T01:00:05Z', 'old', 36.1),
	('aa01', 'r2', '2026-10-22T02:00:00Z', '2026-10-22T02:00:09Z', 'newer', NULL);
INSERT INTO scope_match_totals VALUES (1, 1790000000, 10, 2, 3, 4, 1792000000);
INSERT INTO key_backfill_state VALUES ('channel', 'fp', 10, 20, 5, 1791000000);
INSERT INTO key_backfill_done VALUES ('channel', 'k1', 1791000001), ('region', 'k2', 1791000002);
INSERT INTO _migrations VALUES ('a_v1'), ('b_v1'), ('observer_radios_seed_v1');
INSERT INTO observer_radios (id, observer_id, radio_id, radio, first_seen, last_seen) VALUES
	(1, 'A', '', '910.525,62.5,7,5', '2026-10-01T00:00:00Z', '2026-10-20T00:00:00Z'),
	(4, 'A', '', '910.525,250,11,5', '2026-10-20T00:05:00Z', '2026-10-22T10:00:00Z'),
	(5, 'D', 'r2', '869.618,62.5,8,8', '2026-10-22T09:00:00Z', '2026-10-22T11:00:00Z');
INSERT INTO observation_radios VALUES (1, 'r2'), (5, 'r1');
INSERT INTO observer_neighbor_reports VALUES
	('A', '2026-10-22T10:00:00Z', '2026-10-22T09:59:58.5+00:00', 2, 3, '#a,#b', '#a', '[{"pubkey":"aa","snr":6.25}]'),
	('D', '2026-10-22T11:00:00Z', NULL, 0, NULL, NULL, NULL, '[]');
INSERT INTO _async_migrations VALUES ('x_v1', 'done', '2026-10-01 00:00:00', '2026-10-01 00:05:00', NULL);
`

// usersSQLiteDDL is a users.db at schema version 6.
const usersSQLiteDDL = `
CREATE TABLE schema_version (version INTEGER NOT NULL);
INSERT INTO schema_version VALUES (6);
CREATE TABLE users (
	id INTEGER PRIMARY KEY, email TEXT NOT NULL UNIQUE, display_name TEXT NOT NULL, password_hash TEXT NOT NULL,
	role TEXT NOT NULL DEFAULT 'user' CHECK (role IN ('user','admin')),
	status TEXT NOT NULL DEFAULT 'pending' CHECK (status IN ('pending','active','disabled')),
	created_at INTEGER NOT NULL, activated_at INTEGER, activated_by INTEGER, last_login_at INTEGER,
	email_bouncing INTEGER NOT NULL DEFAULT 0);
CREATE TABLE sessions (
	id INTEGER PRIMARY KEY, token_hash TEXT NOT NULL UNIQUE, user_id INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
	csrf_token TEXT NOT NULL, created_at INTEGER NOT NULL, expires_at INTEGER NOT NULL, last_seen_at INTEGER NOT NULL,
	user_agent TEXT NOT NULL DEFAULT '', kind TEXT NOT NULL DEFAULT 'web' CHECK (kind IN ('web','device')),
	label TEXT NOT NULL DEFAULT '', scopes TEXT NOT NULL DEFAULT '');
CREATE TABLE tokens (
	token_hash TEXT PRIMARY KEY, user_id INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
	purpose TEXT NOT NULL CHECK (purpose IN ('activate','reset','email_change')), new_email TEXT,
	expires_at INTEGER NOT NULL, used_at INTEGER);
CREATE TABLE audit_log (
	id INTEGER PRIMARY KEY, at INTEGER NOT NULL, actor_user_id INTEGER, action TEXT NOT NULL,
	target_user_id INTEGER, detail TEXT NOT NULL DEFAULT '{}');
CREATE TABLE mail_log (
	id INTEGER PRIMARY KEY, user_id INTEGER REFERENCES users(id) ON DELETE SET NULL, to_email TEXT NOT NULL,
	purpose TEXT NOT NULL, provider_message_id TEXT, sent_at INTEGER NOT NULL, last_event TEXT NOT NULL DEFAULT 'sent',
	last_event_at INTEGER NOT NULL, last_reason TEXT NOT NULL DEFAULT '');
CREATE TABLE mail_events (
	mail_id INTEGER NOT NULL REFERENCES mail_log(id) ON DELETE CASCADE, event TEXT NOT NULL, at INTEGER NOT NULL,
	reason TEXT NOT NULL DEFAULT '', UNIQUE (mail_id, event, at));
CREATE TABLE user_settings (
	user_id INTEGER PRIMARY KEY REFERENCES users(id) ON DELETE CASCADE, doc TEXT NOT NULL, revision INTEGER NOT NULL,
	generation TEXT NOT NULL, updated_at INTEGER NOT NULL);
CREATE TABLE proposals (
	id INTEGER PRIMARY KEY, kind TEXT NOT NULL, subject TEXT NOT NULL,
	status TEXT NOT NULL CHECK (status IN ('pending','approved','rejected','revoked')),
	proposer_id INTEGER REFERENCES users(id) ON DELETE SET NULL, reviewer_id INTEGER REFERENCES users(id) ON DELETE SET NULL,
	note TEXT NOT NULL DEFAULT '', created_at INTEGER NOT NULL, decided_at INTEGER);
CREATE TABLE notification_prefs (
	user_id INTEGER PRIMARY KEY REFERENCES users(id) ON DELETE CASCADE, enabled INTEGER NOT NULL DEFAULT 1,
	events TEXT NOT NULL DEFAULT '', unsub_token TEXT NOT NULL UNIQUE, updated_at INTEGER NOT NULL);
CREATE TABLE notification_watches (
	user_id INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE, pubkey TEXT NOT NULL, created_at INTEGER NOT NULL,
	PRIMARY KEY (user_id, pubkey));
CREATE TABLE notification_state (
	user_id INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE, event TEXT NOT NULL, subject TEXT NOT NULL,
	state TEXT NOT NULL, changed_at INTEGER NOT NULL, PRIMARY KEY (user_id, event, subject));
CREATE TABLE companion_links (
	pubkey TEXT PRIMARY KEY, user_id INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
	name TEXT NOT NULL DEFAULT '', linked_at INTEGER NOT NULL);
CREATE TABLE link_challenges (
	challenge_hash TEXT PRIMARY KEY, user_id INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
	pubkey TEXT NOT NULL, expires_at INTEGER NOT NULL);
`

// usersRows fills usersSQLiteDDL: 18 rows over every table.
const usersRows = `
INSERT INTO users VALUES (1, 'a@example.org', 'Ann', 'h1', 'admin', 'active', 1790000000, 1790000100, NULL, 1790000200, 0),
	(3, 'c@example.org', 'Cy', 'h3', 'user', 'pending', 1790000300, NULL, NULL, NULL, 1);
INSERT INTO sessions VALUES (5, 'th', 1, 'csrf', 1790000000, 1790090000, 1790000500, 'ua', 'device', 'phone', 'read,write');
INSERT INTO tokens VALUES ('tk', 3, 'activate', NULL, 1790090000, NULL), ('tk2', 1, 'email_change', 'n@example.org', 1790090000, 1790000001);
INSERT INTO audit_log VALUES (7, 1790000000, 1, 'user.login', 1, '{}'), (9, 1790000001, NULL, 'user.register', 3, '{"x":1}');
INSERT INTO mail_log VALUES (2, 3, 'c@example.org', 'activate', '<m@x>', 1790000000, 'delivered', 1790000060, ''),
	(4, NULL, 'sha256:abc', 'reset', NULL, 1790000000, 'sent', 1790000000, 'r');
INSERT INTO mail_events (mail_id, event, at, reason) VALUES (2, 'opened', 1790000060, ''), (2, 'delivered', 1790000060, '');
INSERT INTO user_settings VALUES (1, '{"a":1}', 4, 'g1', 1790000000);
INSERT INTO proposals VALUES (6, 'hashtag_channel', '#tulsa', 'approved', 3, 1, 'ok', 1790000000, 1790000100);
INSERT INTO notification_prefs VALUES (1, 1, 'offline', 'unsub', 1790000000);
INSERT INTO notification_watches VALUES (1, 'abcd', 1790000000);
INSERT INTO notification_state VALUES (1, 'offline', 'abcd', 'down', 1790000000);
INSERT INTO companion_links VALUES ('ffee', 1, 'pocket', 1790000000);
INSERT INTO link_challenges VALUES ('ch', 1, 'ffee', 1790090000);
`

// usersLoginSQLiteDDL takes usersSQLiteDDL to schema version 8: upstream's v7
// and v8 migrations (observer MQTT logins).
const usersLoginSQLiteDDL = `
UPDATE schema_version SET version = 8;
CREATE TABLE mqtt_logins (
	user_id INTEGER PRIMARY KEY REFERENCES users(id) ON DELETE CASCADE, username TEXT NOT NULL UNIQUE,
	password_hash TEXT NOT NULL, password_enc TEXT NOT NULL, created_at INTEGER NOT NULL,
	revoked_at INTEGER, last_auth_at INTEGER);
CREATE TABLE observer_bindings (
	pubkey TEXT PRIMARY KEY, user_id INTEGER REFERENCES users(id) ON DELETE SET NULL,
	bound_at INTEGER NOT NULL, bound_by TEXT NOT NULL CHECK (bound_by IN ('auto','admin')));
CREATE INDEX observer_bindings_user ON observer_bindings(user_id);
ALTER TABLE observer_bindings ADD COLUMN confirmed_at INTEGER;
`

// usersLoginRows fills usersLoginSQLiteDDL's tables, over usersRows' accounts.
const usersLoginRows = `
INSERT INTO mqtt_logins VALUES (1, 'obs_one', 'hash1', 'enc1', 1790000000, NULL, 1791000000),
	(3, 'obs_two', 'hash2', 'enc2', 1790000001, 1790500000, NULL);
INSERT INTO observer_bindings VALUES ('AA01', 1, 1790000000, 'auto', 1790000000),
	('BB02', NULL, 1790000005, 'admin', NULL);
`
