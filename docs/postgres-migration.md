# Postgres support: design and migration plan

Status (2026-10-22): **Postgres only.** SQLite is gone from the server, the
ingestor and every internal package (M5); both binaries refuse to start
without `db.postgres` or `CORESCOPE_POSTGRES_DSN`, and every binary is pure
Go. All test suites run on Postgres (M4). The one SQLite reader left is
`cmd/topostgres`, which copies a SQLite deployment (analyzer database and
`users.db`) into Postgres once, for the cutover; it uses the pure-Go
`modernc.org/sqlite` driver and is deleted after prod has moved. The dev
deployment runs on CloudNativePG since 2026-10-22. Before SQLite was
removed, two parity tests ran each side against a production copy in both
databases (the server's 76 reads, every deterministic in-memory-store read,
and 20,000 replayed production observations: all identical); they went
with SQLite. Left: M6 (docs and repository cleanup, below), then the prod
cutover.
This document records the approach, the
decisions taken, what each slice found, and the plan for the rest. It is
meant to be read before touching storage code.

## Goal

Run CoreScope on Postgres, so it can run as ordinary stateless deployments
next to a managed Postgres (e.g. CloudNativePG on Kubernetes) and stop
serialising every write through one SQLite writer.

**End state: Postgres only** (decided 2026-10-20; this fork does not aim to
go upstream). SQLite stays supported *during* the migration, because that is
what keeps every slice shippable: the app cannot run on Postgres until nearly
every statement is ported, and the existing test suites (all SQLite-based)
are the regression net for each slice meanwhile. After cutover the SQLite
branches, the pre-v3 schema paths and the SQLite maintenance code are
deleted, and Postgres-native types (`timestamptz`, `jsonb`, partitioned
retention) become available without a parity constraint. `users.db` moves to
Postgres too.

**Existing data must come across** (required, 2026-10-20). Every slice's
Postgres DDL must accept the stored SQLite rows as they are: the same IDs, the
same text formats (D3), and the implicit `observers.rowid` values that
observations reference (D8). Each slice adds a copy step for its tables
(SQLite to Postgres, identity sequences moved past the copied IDs), with a
conformance case, and the whole copy is rehearsed on a backup copy of real
data (`TestRehearsalCopyRealDatabase`, see "Data migration") before it
touches a live database.

## Approach: one storage package per table group, two dialects each

Each group of tables gets a package under `internal/` that owns **every** SQL
statement against those tables, for both databases. Callers pass a `*sql.DB`
and a `Dialect` and never see SQL.

- **Reader / Writer split.** The read side is used by `cmd/server`, which opens
  the analyzer DB read-only; the write side only by `cmd/ingestor`, which owns
  every write (#1283). `TestServerSourceHasNoCachedRWCalls` fails if the
  server ever builds a Writer.
- **Conformance tests.** Every case runs against SQLite and against Postgres
  and must give identical results. SQLite always runs; Postgres runs when
  `CORESCOPE_TEST_PG_DSN` is set. The tests live in a nested module
  (`internal/store/conformance`) so the database drivers stay out of the server and
  ingestor builds until Postgres is actually wired in at runtime.
- **No behaviour change on SQLite.** Each slice is a pure refactor for existing
  installs. The existing suites must pass unchanged (only tests that read the
  moved SQL text directly are repointed).

Packages live in one module, `internal/store`: `store/dialect` renders the
few pieces SQLite and Postgres spell differently, and each table group gets a
subpackage (the first is `store/obsmetrics`). Conformance tests share one
harness in the nested module `store/conformance`.

## Decisions so far

| # | Decision | Why |
|---|---|---|
| D1 | Driver: `github.com/jackc/pgx/v5/stdlib` behind `database/sql` | Keeps every existing `*sql.DB` / `*sql.Rows` call shape; pgx is the maintained default. |
| D2 | One SQL text per statement where possible, `?` placeholders, rewritten to `$n` by `Dialect.Rebind` | Most statements are portable; only genuinely different ones fork per dialect. |
| D3 | Timestamps stay ISO-8601 `TEXT` on Postgres for now | Range filters compare strings and the ingestor writes RFC 3339 UTC, so nothing changes meaning. Moving to `timestamptz` is a later, separate step. |
| D4 | `REAL` maps to `DOUBLE PRECISION` | SQLite `REAL` is an 8-byte float; `real` in Postgres is 4 bytes. |
| D5 | `INSERT OR REPLACE` becomes `ON CONFLICT (...) DO UPDATE SET` every column from `EXCLUDED` | `OR REPLACE` replaces the whole row, NULLs included; a merge would keep stale values. |
| D6 | Postgres DDL lives next to the package's queries for now (`PostgresDDL`) | A real migration runner for Postgres comes with the runtime wiring (phase 3), not before. |
| D15 | The Postgres database uses the `C` collation; the runtime checks `datcollate` at startup and refuses anything else | Text comparison follows the collation. `C` compares bytes, like SQLite, which D3's text timestamps and every `ORDER BY` over keys rely on: under `en-US`, `'ab12' < 'AB12'` flips. CloudNativePG creates databases with `C` by default (checked on the cluster); the conformance database uses it too. |
| D16 | One-time SQLite migrations and backfills (lowercasing keys, recounting adverts, adding columns, ...) get no Postgres version | A Postgres database starts at the final schema and receives already-migrated data (the cutover runs the fork's SQLite migrations first); on a fresh install they would have nothing to do. Only steady-state statements are ported. |
| D17 | Placeholder-only statements stay where they are: on Postgres the connection rewrites `?` to `$n` (a thin wrapper around the pgx driver, aware of quoted strings), and only statements that differ in substance move into `internal/store` | Most of the 636 statements differ only in placeholder style. Moving each into a package would be churn without a test benefit. Substance means: `LIKE`, `ORDER BY` over nullable columns or with ties, `GROUP BY`, date/time functions, `rowid`, upserts, SQLite-only syntax or functions, declared date types (driver conversion). Each slice reviews the statements it leaves behind against that list; the shadow run (phase 4) checks them end to end. |
| D18 | Lists ordered by a column that can tie break the tie on the primary key (e.g. `ORDER BY last_seen DESC, public_key`) | Without it the order of tied rows is whatever each engine produces, so a page could differ between SQLite and Postgres or between two requests. On SQLite this can change the order of rows that tie exactly (and only those): a deliberate, visible-only-in-ties change. Where an existing order must be kept exactly, the tiebreak follows what SQLite did instead (as for `dropped_packets`). |
| D19 | The opt-in hop index (`observation_hops`, `retention.hopIndexDays`, kept current by SQLite triggers) moves in a slice of its own, after the core tables; until then the Postgres runtime refuses `hopIndexDays > 0` | It is off by default and absent from the production database, and its triggers need a PL/pgSQL rewrite with their own tests. Refusing the setting at startup keeps a Postgres instance from silently running without an index it was configured to have. |
| D20 | The server's Postgres sessions are read-only: `OpenPostgres` adds `default_transaction_read_only=on` to the connection string | Enforces #1283 in the database instead of by convention: a server-side write fails at once rather than racing the ingestor. A dedicated read-only role (runtime phase) adds the same guarantee at the privilege level. |
| D21 | Where a SQLite query's row order on ties came from the index its plan happened to read, the order is now written out (`observationTieOrder`: observer key, path, id), on both databases | Found by the parity test: the packet list's representative observation, the observation lists and the store's load order all depended on SQLite reading `idx_observations_dedup`. A different plan (or Postgres) changed which observer a packet row shows. Spelled out, the SQLite result stays what it was on the production copy and Postgres matches it (D18). |
| D22 | Postgres is chosen by configuration: `db.postgres` (a connection string) in either binary's config, overridden by the `CORESCOPE_POSTGRES_DSN` environment variable; unset means the SQLite file at `dbPath` | One setting for both binaries (`internal/dbconfig`), and the environment variable keeps the password out of the config file (in Kubernetes it comes from CloudNativePG's generated Secret). Both binaries check the collation at startup (D15) and refuse a non-byte-wise one. |
| D23 | On Postgres the ingestor runs none of the SQLite upkeep: no schema migrations or one-time backfills (D16), no `VACUUM`, `ANALYZE` or WAL checkpoints, and `retention.hopIndexDays > 0` was refused (D19) until the index was ported (D26). It creates any missing table from `migrate.PostgresSchema` at startup | Postgres runs autovacuum and autoanalyze itself; the migrations and backfills reshape SQLite history that a Postgres database never has. Each skipped method returns early on Postgres, so `main.go` keeps one startup sequence. |
| D24 | On Postgres, user management keeps its accounts in a `users` schema of the analyzer database. The server opens it through its own pool whose `search_path` is that schema alone (the analyzer pool stays read-only, D20); the ingestor reads it in read-only sessions. The schema is created at the current users version (6); a later users migration needs a Postgres version before such a binary opens a Postgres store | One database to run, back up and copy; the `search_path` confinement keeps the users pool from naming analyzer tables, as `users.Open` refusing the analyzer file did. A separate role per pool can tighten it further at deployment. The file snapshots of `users.db` (scheduled backups, the admin download) were refused on Postgres and are now removed (D25): the database's backups cover accounts. |
| D25 | The perf page reports Postgres from Postgres: `/api/perf` carries a `database` block (size, shared-buffer hit rate, connections, commits, rollbacks, deadlocks, temp spill, and the largest tables with live and dead rows and their last vacuum and analyze) instead of the `sqlite` one, and `/api/perf/sqlite` is 404 on Postgres. The analyzer backup download (`/api/backup`), the `users.db` download and the scheduled `users.db` snapshots are removed | The SQLite cards showed permanent zeros on Postgres, which read as healthy. Every figure comes from `pg_stat_database` and `pg_stat_user_tables`, catalogue reads of microseconds. Backups belong to the database (CloudNativePG, `pg_dump`); a download through the server would stage the whole database in the pod. |
| D26 | The hop index (D19) runs on Postgres with the same tables, coverage mark and triggers: one PL/pgSQL function serves the three triggers, and `observation_hops_tokens()` stands in for `json_each` (distinct upper-cased strings of a JSON array). It needs Postgres 16 (`IS JSON`) | The ingestor's backfill and trim and the server's reader stay as they are, so the index invariant and its tests carry over unchanged. `upper()` is ASCII-only like SQLite's because the collation is C (D15). The cast of `path_json` follows the `CASE`: the planner folds a literal into the inlined function, and a cast inside the branch fails on invalid JSON. |
| D27 | What the binaries handed each other through files (geo-prune requests and results, the multi-byte capability snapshot, the ingestor's stats in `/tmp`) and the geo_filter the server wrote back into `config.json` are tables on Postgres (`store/handoff`: `prune_requests`, `mbcap_snapshot`, `ingestor_stats`, `settings`). The server writes them through a writer of its own with exactly three methods; the ingestor and every server re-read the saved geo_filter (60 s, 30 s) | No shared volume is left, so the server can run as several pods and the config can be a read-only mount. The analyzer sessions stay read-only (D20), and `TestHandoffWriterIsNarrow` pins the writer's methods, so measurement data stays out of the server's reach (#1283). A saved geo_filter now reaches ingest without a restart. |
| D28 | New packets reach the live feed on commit: statement-level triggers on `transmissions` and `observations` call `pg_notify('corescope_packets', '')` (in `txstore.PostgresDDL`, so the ingestor adds them to an existing database at startup), and the server keeps one read-only connection listening and wakes the poller on each notification. The poll tick (`-poll-ms`) stays as the fallback; the listener reconnects with backoff (1 s to 30 s) | The tick was the whole delay between commit and broadcast (the ingestor commits each packet at once): on average half a second, up to a full one. The triggers need no ingestor code and fire for every writer; Postgres folds repeat notifications within a transaction into one, and the single writer (D7) means NOTIFY's commit-time lock is never contended. LISTEN is allowed in a read-only session, so the server stays read-only (D20). Correctness still rests on the ID watermark (D7): a lost notification only means the next tick reads the row. |

## What the spike found

Three real incompatibilities in one table's worth of queries, none of which a
search for SQLite-only functions would catch. Each has a conformance test, and
each test was checked by putting the SQLite form back and watching only the
Postgres run fail.

1. **Bare columns in `GROUP BY`.** The fleet summary grouped by `observer_id`
   while selecting `o.name` and the latest values. SQLite allows that; Postgres
   rejects it (`must appear in the GROUP BY clause`). Fixed by listing the
   columns, which are all one-per-observer, so results are unchanged.
2. **NULL ordering.** `ORDER BY max_nf DESC` puts NULLs last in SQLite and
   *first* in Postgres. Observers with no noise floor would have jumped to the
   top of the RF dashboard. Fixed with `NULLS LAST` on Postgres.
3. **Upsert semantics** (D5). An `ON CONFLICT DO UPDATE` that merges would
   silently keep an old battery reading the new sample did not report.

The second slice (`dropped_packets`) found a fourth kind, invisible in the SQL
text altogether:

4. **Driver type conversion.** `dropped_at` is declared `DATETIME` and stored
   as `2026-10-21 03:13:21`, but the SQLite driver (mattn/go-sqlite3) parses
   columns *declared* DATETIME/TIMESTAMP/DATE into `time.Time`, and
   `database/sql` formats that as `2026-10-21T03:13:21Z`. So `/api` has always
   returned RFC 3339 while SQL comparisons see the stored text. Postgres
   returns the stored text as is. The reader normalises, and the conformance
   case checks both the read-back form and the stored form. Every column
   declared with a date type needs the same check.
5. **Implicit row order.** Where an `ORDER BY` leaves ties (several dropped
   packets in one second; two region declarations at the same `observed_at`),
   the row returned is whatever the engine happens to produce, and the two
   engines need not agree. Each such query now breaks the tie on `id`, in the
   direction SQLite already produced in practice (checked by removing the
   tiebreak and watching which row came back), so SQLite behaves as before and
   Postgres matches it.

It also found an existing quirk, kept as is and pinned by a test: the
dropped-packet prune compares an RFC 3339 cutoff with that stored text, so on
the cutoff day `' '` sorts before `'T'` and every row from that day is pruned
whatever its time (up to a day early). Fixing it is a behaviour change for a
separate commit, once Postgres-native timestamps arrive.

The `nodes` slice added:
- SQLite's two-argument `MIN`/`MAX` become `LEAST`/`GREATEST`. They differ on
  NULL (SQLite returns NULL, Postgres skips it); the node upsert's arguments
  can never be NULL, which the conformance case pins.
- Inside `ON CONFLICT ... DO UPDATE`, existing-row columns are qualified
  (`nodes.name`), which both databases accept.
- `pgcopy` checks each copied column's declared kind against the Postgres
  column type before copying. Postgres accepts a text value for an integer
  column as long as it parses, so a wrong kind would otherwise pass every
  test and only fail on an odd value mid-migration.

The `observers` slice added (each checked against a real Postgres 17):
- A placeholder whose only use is `? IS NULL` cannot be typed by Postgres
  ("could not determine data type of parameter"); the observer upsert casts
  it (`CAST(? AS INTEGER) IS NULL`). By contrast `LOWER(?)`, `UPPER(?)`,
  `COALESCE(?, 1)` and `SELECT ? AS x ... UNION ALL ...` type themselves (as
  text, or from the other argument) and need nothing.
- `observers.idx` takes SQLite's rowid in the copy (`pgcopy.TableAs` selects
  `rowid` into `idx`), gaps included, and the identity sequence moves past
  the highest one. The rehearsal checks that every observer keeps its key.

The `transmissions` + `observations` slice (`txstore`) added:
- The new transmission's id comes from `INSERT ... RETURNING id` on both
  databases (SQLite has had `RETURNING` since 3.35), so the ingestor has one
  code path and `LastInsertId` is gone from it (D10).
- The observation upsert's conflict target
  `(transmission_id, observer_idx, COALESCE(path_json, ''))` works on
  Postgres as written: a function call needs no extra parentheses there, as
  in `CREATE INDEX`. (Checked by adding them and taking them away again: the
  Postgres case passes both ways.) In `DO UPDATE` the existing row's columns
  are qualified (`observations.snr`); unqualified, Postgres rejects them as
  ambiguous.
- A conflicting insert consumes a Postgres sequence value and not a SQLite
  one, so observation ids can have gaps on Postgres that SQLite would not
  have. Nothing relies on ids being dense (the poller compares `MAX(id)`,
  D7).
- `created_at` keeps SQLite's `datetime('now')` text form
  (`to_char(now() AT TIME ZONE 'UTC', 'YYYY-MM-DD HH24:MI:SS')`).
- The `packets_v` view is not created on Postgres: no code reads it (D16's
  reasoning: it is legacy schema, not steady-state behaviour). This narrows
  D13, which listed it.
- `observations.score` is declared `INTEGER` but bound from a `*float64`.
  Every stored score is a whole number (checked on the production copy); the
  conformance case binds 3.0 and reads back 3 on both databases.

`advert_route_evidence` and `neighbor_edges` moved as small slices of their
own, needed by the server's startup load:
- The evidence insert (`INSERT ... SELECT ?, ? WHERE NOT EXISTS`, which
  unlike `ON CONFLICT DO NOTHING` consumes no id on a duplicate) runs
  unchanged on both. Its history backfill is a one-time SQLite migration
  (D16); the copy brings its finished progress row along.
- The edge upsert's `count = count + 1` is ambiguous on Postgres (qualified
  now), and two-argument `MAX` on text becomes `GREATEST`. Both checked by
  reverting each and watching only the Postgres case fail.

The server-reads slice added (each checked against a real Postgres 17):
- **Parity test** (`cmd/server/postgres_parity_test.go`, removed with SQLite in M5): copies a production
  copy into a throwaway Postgres schema with `store/migrate`, opens it with
  `OpenPostgres`, and runs 76 `DB` reads (packet lists under each filter,
  grouped packets, nodes under each sort, observers, channels, traces,
  metrics, scope statistics, ...) and 18 reads of the in-memory store loaded
  from each database. Each read also runs on a second SQLite instance: where
  two SQLite instances disagree only on order (Go map iteration, unstable
  sorts in the analytics), the comparison ignores order; where they disagree
  on content (`GetAnalyticsTopology`), it is skipped. Result: everything
  identical. Before the fixes below, 47 of 76 database reads matched and the
  store load differed in most reads.
- A placeholder alone in a `SELECT` list is typed as text by Postgres, and pgx
  then refuses a Go integer for it; it needs a `CAST` (`advert_stats.go`).
  In `INSERT ... SELECT ?, ?` Postgres types it from the target columns, so
  the evidence insert works unchanged (checked by removing the casts again).
- `CROSS JOIN ... ON` (SQLite's way of fixing a join order) is a syntax error
  on Postgres; it gets a plain `JOIN`.
- A read transaction is one snapshot on SQLite (WAL) but not on Postgres at
  `READ COMMITTED`; the scope audit's two-pass read uses
  `dialect.SnapshotTx()` (`REPEATABLE READ, READ ONLY` on Postgres).
- `json_each` becomes `json_array_elements_text`, guarded with `IS JSON
  ARRAY` (Postgres 16+) so one malformed `path_json` cannot fail the query;
  5-minute and 6-hour buckets use `date_bin` (Postgres 14+). The cluster runs
  17.
- The server's column probes (`PRAGMA table_info`) became
  `dialect.ColumnNames()`; `dbschema.AssertReady` (startup only) still uses
  `PRAGMA` and moves with the runtime.
- `cmd/server/hash_migrate.go` writes from the server (a one-time hash
  migration, already broken on the read-only SQLite connection). It has no
  Postgres version (D16).
- An upstream finding, unrelated to Postgres: some analytics endpoints
  (topology, RF, hash sizes, channels) return equal values in a different
  order on every load, and topology's best-path lists can differ in content.

The runtime slice added (each checked against a real Postgres 17):
- **Ingest parity test** (`cmd/ingestor/postgres_ingest_parity_test.go`, removed with SQLite in M5):
  replays the newest observations of a production copy as MQTT packet
  messages, with every observer's status every 1,000 packets, into a fresh
  SQLite store and a fresh Postgres store side by side, then builds the
  neighbour graph on both and compares every table. With 20,000
  observations: 5,799 transmissions, 19,965 observations, nodes, observers,
  metrics, advert evidence, neighbour edges and the scope tally identical.
- Two kinds of column are compared loosely, both by design rather than by
  database: packets are stamped with server time, not the envelope's
  (#1370), so time columns are compared within two seconds; and the
  observer key (`observers.idx`) is compared through the observer's id,
  because the observer upsert consumes an identity value on Postgres even
  when it updates an existing row. Keys stay stable per observer; they are
  not dense, and nothing needs them to be (`BIGINT`).
- The key backfill (#2107) is steady-state, not a migration: its `INSERT OR
  REPLACE` became an upsert setting every column from `excluded` (the
  defaulted `started_at` included), its `INSERT OR IGNORE` an `ON CONFLICT DO
  NOTHING`, both one statement on the two databases.
- The neighbour builder pages by `ORDER BY o.timestamp LIMIT ?`; it now
  breaks ties on `o.id`, the order SQLite's timestamp index gave.
- Server endpoints that only make sense for a SQLite file degrade cleanly:
  the backup download returns 501 (back up with `pg_dump` or the cluster's
  backups), and `/api/perf`'s database size comes from
  `pg_database_size()` with no WAL or freelist figures.
- **End to end** (2026-10-22): the real server binary started through its
  `main()` on the production copy, once on the SQLite file and once on a
  Postgres copy made by `topostgres`, answered 48 API endpoints: 34
  identical, 8 identical but for the order of equal entries (the
  analytics' map order, as between two SQLite instances), and 6 different
  for reasons that are not the database: memory and event-loop figures,
  time-decayed scores computed a moment apart, the nondeterministic
  topology analytics, and the neighbour graph. The last was an upstream
  startup race (#2221's background rebuild can run before the startup load
  finishes; Postgres's faster first chunk exposed it, a second SQLite
  instance can hit it too); the recomputer now rebuilds once more when the
  load is done. The server parity test also compares the whole loaded
  store, every transmission and observation field: identical.
- The Dockerfile copies each internal module by name; `internal/pgconn` was
  missing, which broke the image build after the server read slice.
  `scripts/check-docker-stages.sh` rebuilds each Docker stage from the
  Dockerfile's own `COPY` lines without Docker, so this is checked before
  pushing.

The users slice added:
- The whole `internal/users` test suite (110 tests) runs on Postgres with
  `CORESCOPE_USERS_BACKEND=postgres`; three tests of the SQLite file snapshot
  skip there, replaced by one that checks the refusal. The concurrent
  registration test has a Postgres variant: a second connection holds the row
  lock, and the `UPDATE ... WHERE status = 'pending'` re-checks the committed
  row after the lock is released, as SQLite's writer lock made it.
- Differences found by that suite: `LastInsertId` (four inserts now use
  `RETURNING id`), `INSERT OR IGNORE` (now `ON CONFLICT DO NOTHING`),
  `LIMIT -1` for "no limit" (Postgres refuses a negative limit; it gets
  NULL), Go `bool` bound to an INTEGER column (the SQLite driver converts it,
  pgx does not), `SUM(comparison)` (Postgres has no sum of booleans; now
  `COUNT(*) FILTER (WHERE ...)`, which SQLite has too), two-argument `MAX`, a
  `HAVING` on an output alias and a column outside the `GROUP BY`, the unique
  violation's error text, and `mail_events` ordering ties by `rowid` (an
  `idx` column on Postgres, D9's pattern).
- The ingestor's readers of approved channels and linked companions read the
  `users` schema with raw SQL (no `internal/users` import, as before) and
  treat Postgres's missing-table code like SQLite's message.
- The file handoffs between server and ingestor (`prunequeue`,
  `mbcapqueue`) still live beside the configured `dbPath`, which both
  binaries keep as their data directory on Postgres. Running more than one
  server pod needs them moved into the database.

Smaller notes:
- SQLite planner hints: a unary `+` (`GROUP BY +scope_name`,
  `WHERE +t.payload_type = ?`) stops SQLite using an index. Postgres accepts
  unary `+` on numbers (a no-op) but not on text, so the scope-statistics
  queries need a Postgres form without them.
- `timestamp` is a type keyword in Postgres. It works as a bare column name in
  comparisons but is quoted where a cast follows it.
- Time bucketing (`strftime`) becomes `to_char(ts::timestamptz AT TIME ZONE 'UTC', ...)`.
- A test-only `pgx` import in a package's own `go.mod` would raise the `go`
  directive and several `golang.org/x/*` versions in the server and ingestor
  builds. Hence the nested conformance module.

## SQL inventory

636 SQL statements in non-test Go code, graded by an automated scan
(statement-level; queries assembled from fragments are counted by their first
fragment, so feature counts are lower bounds):

| Grade | Count | Meaning |
|---|---|---|
| portable | 305 | runs on Postgres as written, apart from placeholders |
| mechanical | 220 | syntax-only rewrite (placeholders, upsert form, functions) |
| needs a decision | 82 | time functions, `rowid`, 0/1 booleans, `LIKE` case rules, JSON, type affinity |
| drop | 29 | SQLite maintenance (`PRAGMA`, `VACUUM`, `ANALYZE`) with no Postgres equivalent |

The spike shows the scan misses whole classes (GROUP BY strictness, NULL
ordering), so every slice needs conformance tests, not just a rewrite.

Where the statements are:

| Area | Statements | Notes |
|---|---|---|
| `cmd/ingestor/db.go` | 144 | hot insert path, migrations, maintenance |
| `cmd/server/db.go` | 96 | read queries, caches |
| `internal/dbschema` | 79 | shared schema + backfills |
| `internal/users` | ~120 | separate `users.db`, its own driver (modernc) |
| `cmd/server/store.go` | 22 | startup load + polling |
| everything else | ~175 | spread over ~40 files |

## Plan

1. **Storage slices (SQLite only, behaviour unchanged).** Move each table group
   behind a package like `obsmetrics`, with conformance tests. Rough order:
   small leaf tables first, then `nodes` / `observers`, then
   `transmissions` / `observations` (the hot path) last.
2. **Hard design items**, each with its own decision record:
   - New-packet polling: see "Polling" below. Settled for a single ingestor.
   - `rowid` used as a foreign key: see "rowid" below. Must be solved before
     `observers` / `observations` can move.
   - Startup load (`chunked_load.go`) against a network database.
   - Schema migrations: a versioned runner for Postgres instead of the
     `_migrations` name checks.
   - `users.db`: moves to Postgres (its own schema), per the end state above.
3. **Postgres runtime.** Config to choose the backend, connection setup,
   migration runner, the server's read-only role.
4. **Data migration tool** (SQLite file to Postgres) and a **shadow run**: the
   same feed into both backends, API responses compared automatically.
5. **Cutover**, per deployment, when the shadow run is clean.
6. **Remove SQLite**: delete the SQLite dialect branches, pre-v3 paths and
   maintenance code, and move the remaining tests onto Postgres.

Test-first throughout: each slice lands with its conformance cases, and the
full existing suites must stay green.

**Postgres only (approved 2026-10-22).** Before the prod cutover the fork
drops SQLite entirely, so what is tested on dev is what prod will run:

- M1 Postgres-native housekeeping: the perf page reports Postgres and the
  backup downloads go (D25); `corescope-decrypt` reads Postgres. *Done.*
- M2 the hop index on Postgres (D26). *Done.*
- M3 the file handoffs become tables (D27). *Done.*
- M4 every test suite runs on Postgres (a per-test schema built from the
  real DDL; `CORESCOPE_TEST_PG_DSN` becomes required). *Done.*
- M5 SQLite is deleted: dialect branches, SQLite DDL, `PRAGMA`/WAL/`VACUUM`
  upkeep, `cmd/migrate`, the file handoffs and `dbPath`; no cgo. Only
  `cmd/topostgres` keeps a SQLite reader (pure Go), for the prod cutover.
  *Done.* The `dialect` package and its parameters were then removed (M6):
  the SQL is written for Postgres, and `?` placeholders are rewritten by the
  `pgconn` driver.
- M6 docs, and the repository cleaned of the upstream project's Docker,
  compose, GitHub and planning files; the image becomes a lean Kubernetes
  image and dev runs the server and the ingestor as separate Deployments.

PostGIS was considered and left out: the only table geographic queries
touch is client RX coverage, empty on dev, and the rest of the geography is
computed in memory. A generated location column with a spatial index can be
added there if that table ever grows large.

**Upstream sync** (2026-10-22): manual and as needed, nothing automated or
scheduled. The fork's `dev` follows upstream `master`; merge upstream in
when a fix or feature is wanted, then rerun the full suites and the
conformance and rehearsal tests before pushing.

Every sync also rewrites `UPSTREAM_VERSION` at the repository root to the
merged upstream commit, as `git describe --tags --match 'v*'` names it with
the count joined by a plus sign (`v3.19.0-44-g144937cd` becomes `v3.19.0+44`:
upstream release v3.19.0 plus 44 commits). The build stamps the server with
that and the fork's own commit, so the site reports
`v3.19.0+44-fork.<fork commit>`.

*First sync (2026-10-22, 8 upstream commits, 4 conflicts):* every upstream
change that brings SQL needs the same review a slice gets. This one brought
a table (`client_node_names`, #2238) and its queries:
- `o.direction IS NOT 'tx'` (SQLite's null-safe comparison) became the
  portable `IS DISTINCT FROM`.
- "The newest name per target" relied on SQLite's bare-column rule (a bare
  `name` beside `MAX(observed_at)`), which Postgres does not have:
  `store/clientnames` gives it an `array_agg(... ORDER BY ...)[1]` form, and
  a `GROUP BY` before `LIMIT` gets an explicit order on Postgres.
- On equal newest times the two SQLite queries upstream wrote pick different
  rows (the grouped one the lowest id, the single-target one the highest,
  from the way each plan reads the index). Postgres mirrors each, checked by
  a conformance case with ties; making upstream consistent is a separate
  change.
- Prefix lookups use `LIKE` on keys (case-insensitive on SQLite, so `ILIKE`
  on Postgres) and `sqlite_master` probes (now `dialect.TableExists`).
- A parity test adds client-reported names to a copy of the production data
  and compares prefix lookups and the reported-nodes list across the two
  databases.

*v3.16.0 (2026-10-30, 48 upstream commits, 47 conflicts):* most conflicts were
files the fork deleted (upstream docs, compose files, `manage.sh`), which stay
deleted. What needed porting:
- Three analyzer tables, now in `observerstore.PostgresDDL`:
  `observer_radios` and `observation_radios` (the radio setting each packet
  was heard on, #1869) and `observer_neighbor_reports` (each observer's
  latest `/neighbors` report, #2270). Upstream's queries are portable apart
  from `INSERT OR REPLACE` (an `ON CONFLICT ... DO UPDATE`) and its
  `sqlite_master` probes (`dbschema.TableExistsSQL`). The one-time seed of
  `observer_radios` from `observers.radio` runs in the ingestor's `OpenStore`,
  recorded in `_migrations` as upstream does.
- `txstore.InsertObservation` returns the observation's id (`RETURNING id`,
  for a new and a repeated observation alike), which `observation_radios` is
  keyed on.
- Two account tables for personal observer MQTT logins (`mqtt_logins`,
  `observer_bindings`). The account schema now has upgrade steps: version
  numbers follow upstream's `users.db` migrations, a new database is created
  at 6 and upgraded like an existing one, and the server takes v6 to v8 in one
  transaction. The feature is off (`userManagement.observerLogins`); it needs
  a broker that calls CoreScope's auth hooks, which ours does not.
- `cmd/topostgres` copies all five tables (optional on the analyzer side, a
  `users.db` at version 6 or 8).
- Upstream's startup reorder (#2328, packet retention after the ingest gate)
  applies here too: the gate waits on the startup backfills instead of
  SQLite's async migrations.
- The RF noise layer's companion filters (#2326) use `clientrx.Filter`, now
  shared with the coverage layer.
- Not taken: the `users.db` backup block (removed in M1), `/api/perf/sqlite`,
  and the tests of SQLite-only paths (optional scope columns, a database
  without `observations.raw_hex`, `manage.sh`).

*v3.16.0+5 (2026-11-02, upstream `d1bf4ca0`, 5 commits):* neighbour-report
visibility filtering (#2357), `/api/healthz` in the OpenAPI spec (#2358) and
the Dockerfile's `BUILDPLATFORM` without a default (#2359) merge as is. The two
new tests are ported: the readiness one publishes its stats through
`useTestIngestorStats` (a table here, not a file), and the visibility one
inserts into `inactive_nodes` instead of creating it (it is in the schema).
Not taken: the SQLite backup and restore docs (#2353) and `DEPLOY.md`.

*v3.18.0+15 (2026-11-18, upstream `b2c8693c`, 47 commits, 32 conflicts):* the
planner, line-of-sight, terrain, CORS and static-frontend work brings no SQL
and merges as is. What needed porting:
- Two account tables for repeater claims and community details
  (`repeater_claims`, `repeater_info`, #2415): schema version 9, one more
  upgrade step in `internal/users/postgres.go`. Upstream's queries are portable
  apart from one `INSERT OR IGNORE` (an `ON CONFLICT DO NOTHING`).
- The content-hash migration moved from the server to the ingestor (#2409).
  It is a data correction, not a schema change, so it runs here too: the
  ingestor schedules it at startup over the rows present at boot and records
  it in `_async_migrations`, through a small Postgres version of upstream's
  `RunAsyncMigration` (`cmd/ingestor/async_migration.go`). It is the only
  async migration on Postgres; the SQLite ones upstream schedules beside it
  stay out (D16). The server reads the row for `/api/stats`
  `hashMigrationComplete`.
- The poller keeps the fork's shape (one `poll` method, run on the ticker and
  on a `LISTEN/NOTIFY` wakeup, D28) and takes upstream's fixes inside it
  (#2408): it starts from the high-water marks taken before the startup load,
  and a failed read keeps its cursor.
- The eviction rewrite (#2327) removes `resolvedPubkeysForEvictionBatch` and
  its test, here as upstream.
- `RepeaterKnown` reads `inactive_nodes` without probing for it (it is in the
  schema).
- New tests are ported to the Postgres helpers: the startup-gap tests seed
  through `openTestDBWithWriter` (observers by `idx`, not `rowid`), the
  hash-migration tests through `newTestStore` and `RETURNING id`.
- The frontend now builds every API URL through `CSApi` (#2383), so
  `short-link.js` does too.
- Not taken: the cgo and musl build changes (#2410; the binaries are pure Go),
  `docker-compose.split.yml` and `make dev-split` (they run the SQLite
  `migrate` binary), and `cmd/topostgres` still reads a `users.db` at version
  6 or 8 only.

*v3.19.0+44 (2026-12-01, upstream `144937cd`, 62 commits, 68 conflicts):* the
map tile providers, ducting overlay, neighbour ranking, SMTP mail and the
frontend fixes bring no SQL and merge as is. What needed porting:
- Upstream gave `observers` an explicit `idx` key through a SQLite table
  rebuild (#2407, #2445). The Postgres schema has had that column since D9, so
  the rebuild (`internal/dbschema/observers_idx*.go`) and its tests stay out;
  `AssertReady` requires `observers.idx` as a plain column. Most of the 68
  conflicts were this change touching test fixtures the fork had already
  rewritten.
- Three account schema versions (10 to 12) in `internal/users/postgres.go`:
  the `repeater_info` revision, the push relay tables and the Pushover tables.
  Upstream's five triggers are row-level plpgsql triggers here. Queries that
  needed a change: `instr` is `strpos`, a `DO UPDATE ... WHERE` names its
  table, the `VALUES` list of `queuePushEvents` casts its parameters, and
  `SetPushoverEnabled` passes 0 or 1.
- The catalogue key tier (#2366): `catalog_keys` is created with the
  ingestor's other bookkeeping tables (`internal/store/ingeststate`).
- "Received, not sent" (#2452, #2486, #2491, #2497): SQLite's
  `direction IS NOT 'tx'` is `IS DISTINCT FROM 'tx'`, in the reach scans, the
  observer comparison and the node list's region filter
  (`internal/store/nodestore`).
- Archived foreign-advert flags (#2498): the node upsert and `MoveStale` in
  `internal/store/nodestore` carry upstream's two statements.
- The poller keeps the fork's `poll` method and passes the hub's client count
  down, so nothing is formatted for an empty hub (#2511).
- The push relay keeps its credential and lifecycle files next to `users.db`
  upstream. There is no such file here: `CORESCOPE_PUSH_RELAY_STATE` names the
  path prefix, and without it they go to the temp directory, where an
  enrollment does not survive a new container. Set it to a mounted path before
  using the relay.
- New tests are ported to the Postgres helpers. The observer-comparison cache
  test is not: it counts scans through a function registered on the SQLite
  driver.
- Not taken: the users.db backup route and snapshots (#2463's
  `/api/admin/users-backup`; the accounts are in Postgres and backed up with
  it), and the UPDATE-before-INSERT observer upsert, which exists to spare
  SQLite's `sqlite_sequence` page.

*v3.19.0+50 (2026-12-02, upstream `2df9ac7a`, 6 commits, 4 conflicts):* the
four conflicts were files the fork has deleted (`CHANGELOG.md`, upstream's
deploy workflow, `cmd/server/backup.go` and the release-routing test) and
stay deleted. The code merged without changes; its SQL (the start id and
cap edge of the memory-capped startup load) is portable as written. Three
new tests were moved to the Postgres test helpers
(`chunked_load_newest_2501_test.go`, `trace_revisit_test.go`,
`internal_error_test.go`, which now looks for Postgres's "does not exist").

*v3.20.1+21 (2026-12-11, upstream `d131e72e`, 45 commits, 50 conflicts):* the
certain-hop rule (a path hop names a node only when it can be no other,
#2585 to #2601), the Live page and map fixes and the Pushover title bring no
schema change and merge as is. What needed porting:
- TX and RX reports of one observer are separate observations (#2551):
  `idx_observations_dedup` gains a fourth term. Upstream writes it as SQLite's
  `(direction IS 'tx')`; here it is `(COALESCE(direction, '') = 'tx')`
  (`txstore.ObservationDedupKey`, shared by the index, the upsert's conflict
  target and the content-hash merge). A database with the three-part index is
  upgraded by the ingestor at startup, before it prepares the upsert
  (`txstore.UpgradeDedupIndex`: drop and create in one transaction; the old
  key is the stricter one, so every row fits). The server only reads, so the
  two can be rolled out in either order.
- Two account schema versions (13 and 14) in `internal/users/postgres.go`:
  claim requests for a claimed repeater (#2537) and the claim-request mail
  (#2570). `instr` is `strpos`, `INSERT OR IGNORE` is `ON CONFLICT DO
  NOTHING`, and the first-claim insert casts its parameters. Upstream relies
  on SQLite's single writer for "of two first claims exactly one wins";
  here the claims of one repeater take a transaction-scoped advisory lock.
- The grouped packet page ranks the qualifying transmissions first and joins
  the details of that page only (#2563): `groupedPacketSelectSQL` is the same
  shape with `string_agg` and the fork's tie order.
- The loaders no longer read `observations.resolved_path` (#2588): the
  column leaves the three load queries, as upstream.
- Coverage counts a reception for a node only when its key is certain
  (#2599): `clientrx.Reader.Stats` takes the window's start, and
  `queryCoverageRows` passes the certain keys and the start through
  `clientrx.Filter`.
- New tests are ported to the Postgres helpers (`createTestDBWithRelays`,
  `topologyStoreWith`, the fan-out fixture of #2547, the grouped page, the
  stored directions); SQLite date functions in fixtures are `to_char` and
  `extract(epoch ...)`.
- Not taken: the SQLite index rebuild and its tests
  (`internal/dbschema/dedup_index.go`), the legacy advert-evidence
  preservation (`cmd/ingestor/advert_route_evidence.go`; the fork has no
  uncheckpointed rows), the v2-schema halves of the new tests, the benchmarks
  that build a SQLite file (`BenchmarkMemoryCapWindow_2547`,
  `BenchmarkComputeAnalyticsTopology`, `BenchmarkGroupedPacketHistory`) and
  the grouped-page test that counts calls through a function registered on the
  SQLite driver, the split web image (`Dockerfile.web`, its Caddyfile and
  test), and the musl thread-stack test. The cold-start memory table in
  `docs/deployment.md` is upstream's measurement on SQLite.

*v3.21.0 (2026-12-21, upstream tag `v3.21.0`, commit `1559e050`, 51 commits,
41 conflicts):* the packet detail and list fixes, the scope audit evidence,
the planner's registered-repeater changes and the honest perf labels bring no
schema change and merge as is. What needed porting:
- A returned node gets its archived history back (#2655): the upsert reads
  `first_seen`, `foreign_advert` and `advert_count` from `inactive_nodes`
  (`nodestore`; SQLite's scalar `MIN` is `LEAST`, the numbered placeholders
  are repeated arguments). The one-time repair of nodes that returned before
  this is `restoreArchivedNodeHistory` (`cmd/ingestor`, an
  `UPDATE ... FROM inactive_nodes`, recorded in `_migrations`).
- An observer's status message no longer counts as a packet: the count is an
  argument of `observerstore.Writer.Upsert`.
- A naive observer clock is counted once per UTC day (`RecordNaiveSkew`).
- SNR and RSSI go through `lora.NormalizeSignal` before the observation is
  written (new module `internal/lora`, added to the ingestor's `go.mod` and
  Docker stage); the server's readers use upstream's `measuredSNR` helpers
  with the fork's `direction IS DISTINCT FROM 'tx'`.
- A noise floor of 0 reads as no value: `NULLIF(noise_floor, 0)` in every
  `obsmetrics.Reader` query. Hour and day buckets of observer metrics are now
  built in Go (`aggregateMetrics`), so `Reader.Series` returns raw samples
  only and its `to_char` bucketing is gone.
- Channel lists count messages, not receptions (`COUNT(DISTINCT t.id)` in the
  region queries); the channel message page also reads `rssi` and the
  observer's region.
- Exact node name search: `nodestore.SearchExactName`
  (`LOWER(name) = LOWER(?)` for `COLLATE NOCASE`).
- `/api/perf`: `slowQueriesTotal` is taken; the database block stays the
  fork's Postgres one.
- Not taken: the SQLite WAL cards and their tests (the fork never had them),
  the v2-schema halves of the new channel tests, and
  `BenchmarkHashSizesFiltered`, which opens a SQLite file.

## Data migration

Each storage package exports `CopyToPostgres(sqlite, postgres)`, which copies
its tables unchanged (IDs included), moves identity sequences past the copied
IDs, and has a conformance case that compares every reader across the two
databases after the copy. `internal/store/migrate` lists them once, with the
combined schema, in foreign-key order (parents such as `transmissions` before
children such as `observations`, `tx_rewrite_feed`, `advert_route_evidence`);
the rehearsal, the server's parity test and the migration tool (phase 4) all
use that list.

Measured on a production database (v3.14.0 release schema, nightly backup
copy, opened read-only, 2026-10-21):

- 18 tables, about 260,000 rows: 128k observations, 70k observer_metrics
  rows, 50k transmissions, 10k advert_route_evidence rows, the rest small.
  Even a row-at-a-time copy takes well under a minute.
- `PRAGMA foreign_key_check`: **0 violations**. Foreign keys were not always
  enforced (the earlier modernc driver ignored `_foreign_keys=on` in that DSN
  form), so this needed checking; Postgres would refuse orphaned rows. The
  tool still runs the check first and stops with a report if it finds any.

The production schema lags the fork's: it runs a release, the fork follows
upstream `master`, which adds tables (e.g. `tx_rewrite_feed`). Cutover order
is therefore: back up the SQLite file, let the fork's ingestor migrate that
copy to the fork's SQLite schema, then copy it into Postgres.

**The tool** is `cmd/topostgres` (`/app/corescope-topostgres` in the image):

    corescope-topostgres -sqlite /data/meshcore.db -postgres "$CORESCOPE_POSTGRES_DSN"

With `-users` (by default the `users.db` beside the analyzer file, if there
is one) it first copies the accounts into the `users` schema. It opens the
SQLite files read-only and refuses to start unless the analyzer file is
at this build's schema (`dbschema.AssertReady`), has no foreign-key
violations and no unfinished async migration, and the Postgres database is
byte-ordered (D15) and empty. It then creates the schema, runs every
`migrate.Steps` copy, compares each table's row count on both sides and runs
`ANALYZE`. On the production copy: 260,000 rows in 40 seconds, the
observations taking 29 of them. The copy inserts row by row inside one
transaction per step; a database with millions of observations would want
pgx's `COPY` protocol instead, measured first.

**Cutover, per deployment:**
1. Run this build on SQLite until its migrations finish (the ingestor log
   shows the async migrations done), then stop both binaries.
2. Back up the SQLite file.
3. Create the Postgres database (CloudNativePG: a `Cluster` with
   `bootstrap.initdb`, which uses the C collation).
4. Run `corescope-topostgres` against the stopped file.
5. Set `CORESCOPE_POSTGRES_DSN` for both binaries and start them. The SQLite
   file stays as the way back until the Postgres run has been watched for a
   while.

## Polling (D7)

The server's `Poller` (`websocket.go`) remembers the highest transmission and
observation IDs it has seen and asks for `id > last` every tick. On Postgres a
sequence hands out IDs when a row is inserted, not when its transaction
commits, so with concurrent writers a lower ID can commit after a higher one
and a reader that has already moved past it skips that row forever.

That needs concurrent writers. The ingestor writes through one connection
(`max_open_conns=1`), one transaction at a time, so IDs commit in order.
**Decision: on Postgres, keep exactly one ingestor writing** (failover by
restart, not by replicas) and keep the ID watermark unchanged.

If several ingestors ever write at once, the watermark query must only accept
rows whose inserting transaction is older than every transaction still in
flight (the `xmin` / `pg_snapshot_xmin(pg_current_snapshot())` guard), or the
ingestor must write a commit-ordered outbox. `LISTEN/NOTIFY` cuts the poll
latency (D28) but is not needed for correctness: the watermark still decides
what is new, and the tick still runs.

## rowid (D8)

In the v3 schema `observations.observer_idx` holds `observers.rowid`, and the
read paths join `obs.rowid = o.observer_idx`. Postgres has no `rowid`.
`observers` needs an explicit integer key (an identity column) that takes over
that role, and the SQLite-to-Postgres copy must carry the existing `rowid`
values across unchanged, or every observation points at the wrong observer.
(SQLite's documentation reserves the right for `VACUUM` to renumber such
implicit rowids. Checked on 3.45: both `VACUUM` and `VACUUM INTO`, which
`/api/backup` uses, keep them. An explicit key removes the question for good.)
Observation timestamps in v3 are Unix epoch integers (read back with
`strftime(..., 'unixepoch')`), unlike the RFC 3339 text elsewhere; both forms
stay as they are (D3), each with its own bucketing expression.

Postgres only needs the v3 schema: a new Postgres database starts at v3, and
the pre-v3 code paths (`isV3 == false`) stay SQLite-only.

## Core tables: decisions D9-D14 (approved 2026-10-22)

`observers`, `nodes`, `transmissions` and `observations` are the critical
path: nothing runs on Postgres until they move, and they carry the hot ingest
path, the startup load and most of the read queries. These were proposed with
recommendations and approved as recommended on 2026-10-22.

**D9. The observer key.** In Postgres, `observers` gets an explicit column
`idx BIGINT GENERATED BY DEFAULT AS IDENTITY UNIQUE NOT NULL`. The copy writes
each observer's SQLite `rowid` into `idx` (then moves the sequence on), so
every `observations.observer_idx` keeps pointing at the same observer. A
dialect helper renders the join column: `obs.rowid` on SQLite, `obs.idx` on
Postgres (about 35 `rowid` uses over 7 files). No foreign key from
`observations.observer_idx` for now: SQLite has none, and parity first.
*Approved.* (Alternative considered: re-key observations on the observer's text id;
cleaner, but a larger change to the hottest table and its indexes.)

**D10. Generated ids.** `pgx` does not implement `LastInsertId`. The five
callers that need a new row's id (the transmission insert in the ingestor's
hot path, four in `internal/users`) use `INSERT ... RETURNING id` with
`QueryRow` on Postgres. *Approved; there is no real alternative.*

**D11. The ingest hot path.** Keep its shape: look the transmission up by
hash, insert if new, then upsert the observation, all from the single
writer (D7). Postgres does each step at least as well as SQLite; the gain is
that readers no longer block the writer. Batching several packets per
transaction is a later optimisation, measured before and after.
*Approved.*

**D12. Observation timestamps** stay Unix seconds (`BIGINT`), as stored.
Bucketing uses `to_timestamp(ts) AT TIME ZONE 'UTC'` where SQLite uses
`strftime(..., ts, 'unixepoch')`, as a second `dialect` helper next to
`TimeBucket`. *Approved (D3 again).*

**D13. Schema objects with SQLite habits.** The `packets_v` view, the partial
index `WHERE last_seen = 0` and the expression unique index on
`COALESCE(path_json, '')` all exist in Postgres as written. `INSERT OR
REPLACE INTO inactive_nodes SELECT * FROM nodes` copies by column position,
so on Postgres both tables are created from one column list (and the upsert
becomes `ON CONFLICT ... DO UPDATE`). *Approved.*

**D14. Startup load.** `chunked_load.go` reads transmissions and observations
in id-ordered pages of 10,000. That is keyset pagination and works on
Postgres unchanged. It is measured on the rehearsal data (50k transmissions,
128k observations) before and after, as the project's performance rule
requires. *Approved.*

*Measured (2026-10-22, dev box: 8 cores, local disk, Postgres 17 on the same
host; `postgres_timing_test.go` in cmd/server and cmd/ingestor):*

| | SQLite | Postgres |
|---|---|---|
| Server startup load (graph + `LoadChunked`), 3 runs | 4.2-4.5 s | 3.5-3.7 s |
| Same, Postgres tables without planner statistics | | 7.4-7.8 s |
| Ingest, 4,990 production packets through `handleMessage` | 11.7 ms each (86/s) | 9.1 ms each (110/s) |

The query behind each 10,000-transmission page takes 146 ms on Postgres
(merge join on the observation index); the rest is client work shared by
both. Without statistics the planner picks worse joins, hence `ANALYZE` at
the end of `topostgres`. SQLite's ingest cost is mostly its `fsync` per
commit (`synchronous=FULL`); on the cluster, Postgres's commit goes to a
replicated Longhorn volume, so the ingest figure is to be measured again
there. Either rate is far above the real feed (about 100 packets an hour).

Slice order: `nodes` + `inactive_nodes` (D13), then
`observers` (D9), then `transmissions` + `observations` together (D10-D12,
D14), then the remaining satellite tables, then the Postgres runtime.
