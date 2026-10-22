# Postgres support: design and migration plan

Status (2026-10-22): **13 of ~41 tables** have their writes and Postgres
schema in `internal/store`, each with its SQLite-to-Postgres copy, rehearsed
on a production backup copy: the four core tables (`nodes`,
`inactive_nodes`, `observers`, `transmissions` + `observations`), plus
`observer_metrics`, `dropped_packets`, `tx_rewrite_feed`, the four
`client_*` tables and `node_declared_regions`. The server's reads of the core
tables are next, then the Postgres runtime. This document records the approach, the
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

**Upstream sync** (2026-10-22): manual and as needed, nothing automated or
scheduled. The fork's `main` follows upstream `master`; merge upstream in
when a fix or feature is wanted, then rerun the full suites and the
conformance and rehearsal tests before pushing.

## Data migration

Each storage package exports `CopyToPostgres(sqlite, postgres)`, which copies
its tables unchanged (IDs included), moves identity sequences past the copied
IDs, and has a conformance case that compares every reader across the two
databases after the copy. The migration tool (phase 4) runs them in foreign-key
order: parents (`observers`, `transmissions`) before children
(`observations`, `tx_rewrite_feed`, ...).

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
ingestor must write a commit-ordered outbox. `LISTEN/NOTIFY` can cut poll
latency either way but is not needed for correctness.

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

Slice order: `nodes` + `inactive_nodes` (D13), then
`observers` (D9), then `transmissions` + `observations` together (D10-D12,
D14), then the remaining satellite tables, then the Postgres runtime.
