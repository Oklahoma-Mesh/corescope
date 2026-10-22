# Database

CoreScope stores everything in one PostgreSQL database. The ingestor is the
only process that writes measurement data; the server opens read-only
sessions (it writes only a few hand-off tables, and the accounts of the
optional [user management](accounts.md)). See
[deployment](../deployment.md) for running the database in Kubernetes.

## Requirements

- **PostgreSQL 16 or newer.** The hop index uses `IS JSON`, added in 16.
- **Byte-wise collation (`C`).** CoreScope compares text keys and timestamps
  with `<` and `ORDER BY` and needs byte order. Both binaries check at
  startup and refuse a linguistic collation such as `en_US.UTF-8`. Create the
  database with it, for example:

  ```sql
  CREATE DATABASE corescope OWNER corescope
    TEMPLATE template0 LC_COLLATE 'C' LC_CTYPE 'C' ENCODING 'UTF8';
  ```

  With CloudNativePG, set `localeCollate: C` and `localeCType: C` under
  `bootstrap.initdb`.

## Connection

Both binaries read the connection string from the `CORESCOPE_POSTGRES_DSN`
environment variable, or else from `db.postgres` in `config.json`:

```json
"db": {
  "postgres": "postgres://corescope:secret@db:5432/corescope?sslmode=require"
}
```

Prefer the environment variable: it keeps the password out of the config
file (in Kubernetes it comes from a Secret). Without either, both binaries
refuse to start. A `dbPath` left over from an older config is ignored and
logged.

| Field | Default | Description |
|-------|---------|-------------|
| `db.postgres` | — | Connection string (overridden by `CORESCOPE_POSTGRES_DSN`) |
| `db.load.chunkSize` | `10000` | Transmissions the server reads per chunk while loading its in-memory store at startup |

## Schema

The ingestor creates and updates the tables at startup, in the schema the
connection's `search_path` selects (normally `public`). To create them
without starting ingestion, for example before loading data:

```bash
corescope-ingestor -config config.json -init-db
```

User management keeps its accounts in a separate `users` schema of the same
database, which the server creates when the feature is enabled.

Besides the measurement tables (`transmissions`, `observations`, `nodes`,
`observers`, `observer_metrics`, ...), a few small tables carry what the
server and the ingestor hand each other: `prune_requests` (geo-prune
requests and their results), `mbcap_snapshot` (the multi-byte capability
snapshot), `ingestor_stats` (the ingestor's write statistics for the Perf
page) and `settings` (the geo filter saved from the Customizer).

## Retention and disk space

The ingestor applies the `retention.*` settings (see
[Configuration](configuration.md#retention)) at startup and then on its own
timers (packets, metrics and observers daily, stale nodes hourly). Deleted
rows leave dead tuples that Postgres's autovacuum reclaims for reuse; as with
any Postgres table, the files do not shrink on their own. To return the
space to the filesystem after lowering retention a lot, run `VACUUM FULL` on
the large tables (it locks each table while it runs) or use `pg_repack`.

The **Perf** page (`/api/perf`) shows the database size, cache hit rate,
connections, and the largest tables with their dead rows and last
(auto)vacuum.

## Backups

CoreScope has no backup endpoint: back up the database like any other
Postgres database, with `pg_dump` or your operator's backups (for example
CloudNativePG's scheduled backups to object storage). A dump of the whole
database includes the `users` schema, so accounts are covered too.

```bash
pg_dump --format=custom --file=corescope.dump "$CORESCOPE_POSTGRES_DSN"
```

## Moving from a SQLite deployment

An upstream CoreScope deployment (`meshcore.db`, and `users.db` with user
management) is copied into Postgres once with `corescope-topostgres`; see
[deployment](../deployment.md).
