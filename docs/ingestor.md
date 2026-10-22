# MeshCore MQTT Ingestor (Go)

Standalone MQTT ingestion service for CoreScope. Connects to MQTT brokers, decodes raw MeshCore packets, and writes to the Postgres database the server (`cmd/server`) reads.

It is the only process that writes the database: run exactly one (in Kubernetes, one replica with the `Recreate` strategy; see [deployment](deployment.md)).

## Architecture

```
MQTT Broker(s)  →  Go Ingestor  →  Postgres  ←  Go server (read-only)
                    (this binary)     (shared)
```

- **Single static binary** — no runtime dependencies, no CGO
- **Postgres** via `github.com/jackc/pgx` (pure Go, no cgo)
- **MQTT** via `github.com/eclipse/paho.mqtt.golang`
- The only writer: the server opens the same database and never writes measurement data
- Does NOT serve HTTP/WebSocket — that is the server's job

## Build

Requires the Go version in `cmd/ingestor/go.mod`. From the repository root:

```bash
make build-ingestor   # writes dist/corescope-ingestor
make crossbuild       # static linux/amd64 and linux/arm64 binaries of every command
```

The container image contains it as `/app/corescope-ingestor`.

## Run

```bash
./corescope-ingestor -config /path/to/config.json
```

`-config` defaults to `config.json` in the working directory. `-init-db` creates the database's tables and exits (e.g. before loading data into an empty database).

The config file is the server's `config.json`. The ingestor reads the `mqttSources` array (or legacy `mqtt` object) and the database from `db.postgres` or `CORESCOPE_POSTGRES_DSN`; it refuses to start with neither. A `dbPath` left in the config is ignored (Postgres only).

### Environment Variables

| Variable | Description | Default |
|----------|-------------|---------|
| `CORESCOPE_POSTGRES_DSN` | Postgres connection string (overrides `db.postgres`) | — |
| `MQTT_BROKER` | Single MQTT broker URL (overrides config) | — |
| `MQTT_TOPIC` | MQTT topic (used with `MQTT_BROKER`) | `meshcore/#` |
| `CHANNEL_KEYS_PATH` | Channel key file (overrides `channelKeysPath`); the image sets it to `/app/channel-rainbow.json` | `channel-rainbow.json` beside the config |

### Stats

Every second the ingestor publishes a JSON snapshot of its counters
(`tx_inserted`, `obs_inserted`, `commits`, `backfillUpdates.*`, etc.) plus
a `procIO` block sampled from `/proc/self/io` (read/write/cancelled bytes per
second + syscall counts) to the `ingestor_stats` table. The server reads it
and surfaces the data on the Perf page so operators can self-diagnose
write-volume anomalies.

### Minimal Config

```json
{
  "db": { "postgres": "postgres://corescope@localhost/corescope" },
  "mqttSources": [
    {
      "name": "local",
      "broker": "mqtt://localhost:1883",
      "topics": ["meshcore/#"]
    }
  ]
}
```

### Full Config

The ingestor reads these fields from the existing `config.json`:

- `mqttSources[]` — array of MQTT broker connections
  - `name` — display name for logging
  - `broker` — MQTT URL (`mqtt://`, `mqtts://`)
  - `username` / `password` — auth credentials
  - `topics` — array of topic patterns to subscribe
  - `iataFilter` — optional regional filter
  - `clientId`: optional MQTT ClientID. Default `corescope-<name>-<random>`, new suffix per ingestor start. Two running ingestors must not share a value on one broker
- `mqtt` — legacy single-broker config (auto-converted to `mqttSources`)
- `db.postgres` — Postgres connection string (or `CORESCOPE_POSTGRES_DSN`)

## Test

```bash
cd cmd/ingestor
go test -v ./...
```

## What It Does

1. Connects to configured MQTT brokers with auto-reconnect
2. Subscribes to mesh packet topics (e.g., `meshcore/+/+/packets`)
3. Receives raw hex packets via JSON messages (`{ "raw": "...", "SNR": ..., "RSSI": ... }`)
4. Decodes MeshCore packet headers, paths, and payloads 
5. Computes content hashes (path-independent, SHA-256-based)
6. Writes to Postgres: `transmissions` + `observations` tables
7. Upserts `nodes` from decoded ADVERT packets (with validation)
8. Upserts `observers` from MQTT topic metadata

## Schema

The ingestor creates any missing table when it opens the database
(`migrate.PostgresSchema`, the v3 schema):

- `transmissions` — deduplicated by content hash
- `observations` — per-observer sightings with `observer_idx` (observer key)
- `nodes` — mesh nodes discovered from adverts
- `observers` — MQTT feed sources

The server only reads it and refuses to start until the schema is there.

## Files

```
cmd/ingestor/
  main.go          — entry point, MQTT connect, message handler
  decoder.go       — MeshCore packet decoder (ported from decoder.js)
  decoder_test.go  — decoder tests (25 tests, golden fixtures)
  db.go            — Postgres writer
  db_test.go       — DB tests (schema validation, insert/upsert, E2E)
  config.go        — config struct + loader
  util.go          — shared utilities
  go.mod / go.sum  — Go module definition
```
