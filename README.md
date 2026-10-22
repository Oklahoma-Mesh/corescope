# CoreScope (Postgres fork)

Self-hosted MeshCore packet analyzer. Collects MeshCore packets via MQTT,
decodes them in real time, and presents a web UI with a live packet feed,
interactive maps, channel chat, packet tracing and per-node analytics.

This repository is a fork of [CoreScope](https://github.com/Kpa-clawbot/CoreScope)
that stores everything in **PostgreSQL** instead of SQLite and is built to run
on **Kubernetes**: the server is stateless and can run as several replicas,
the ingestor is the single writer, and the image is a small distroless one
with no built-in web proxy or MQTT broker. The UI and API are upstream's. The
storage work and its decisions are recorded in
[docs/postgres-migration.md](docs/postgres-migration.md).

## Features

### Live Trace Map
Real-time animated map with packet route visualization, VCR-style playback controls, and a retro LCD clock. Replay the last 24 hours of mesh activity, scrub through the timeline, or watch packets flow live at up to 8x speed.

![Live VCR playback: packets flowing across a mesh](docs/screenshots/MeshVCR.gif)

### Packet Feed
Filterable real-time packet stream with byte-level breakdown, resizable columns, and a detail pane. Toggle "My Nodes" to focus on your mesh.

![Packets view](docs/screenshots/packets1.png)

### Network Overview
At-a-glance mesh stats: node counts, packet volume, observer coverage.

![Network overview](docs/screenshots/mesh-overview.png)

### Node Analytics
Per-node deep dive with interactive charts: activity timeline, packet type breakdown, SNR distribution, hop count analysis, peer network graph, and hourly heatmap.

![Node analytics](docs/screenshots/node-analytics.png)

### Channel Chat
Decoded group messages with sender names, @mentions and timestamps.

![Channels](docs/screenshots/channels1.png)

### Mobile Ready
Touch controls, iOS safe area support, and a compact VCR bar.

<img src="docs/screenshots/Live-view-iOS.png" alt="Live view on iOS" width="300">

### And More

- **Analytics tabs**: RF, topology, channels, hash stats, distance, route patterns, scopes, and more
- **Node directory**: searchable list with role tabs, detail panel, QR codes, advert timeline
- **Packet tracing**: follow individual packets across observers with an SNR/RSSI timeline
- **Observer status**: health monitoring, packet counts, uptime, per-observer analytics
- **Hash collision matrix**: detect address collisions across the mesh
- **Scope audit**: per repeater, which declared regions show no forwarding and which scopes it forwards without declaring them
- **Channel key auto-derivation**: hashtag channel (`#channel`) keys derived via SHA256
- **Multi-broker MQTT**: connect to several brokers with per-source IATA filtering
- **Dark / light mode**: follows the system preference, map tiles swap too
- **Theme customizer**: design your theme in the browser, export it as `theme.json`
- **Global search**: packets, nodes and channels (Ctrl+K)
- **Shareable URLs**: deep links to packets, channels and observer detail pages
- **OpenAPI spec**: generated at `/api/spec`, browsable at `/api/docs`
- **Accessible**: ARIA patterns, keyboard navigation, screen reader support

### Optional Features

Off by default, enabled in `config.json`:

- **User accounts**: registration with email activation, settings sync, an admin area, hashtag channel proposals, mail notifications for watched nodes, and a personal data export. The dashboard stays public. See [docs/user-guide/accounts.md](docs/user-guide/accounts.md)
- **Mobile RX coverage**: crowdsourced coverage from phones connected to a companion radio, drawn as hex bins on the RX Coverage page and on each node's Reach page. See [docs/client-rx-coverage.md](docs/client-rx-coverage.md)

## Architecture

```
observers --MQTT--> broker --> corescope-ingestor --writes--> PostgreSQL
                               (one replica)                      |
                                                    read-only sessions, polling
                                                                  |
                     browser <--HTTP + WebSocket-- corescope-server (1..n replicas)
```

- **`corescope-ingestor`** subscribes to the MQTT brokers, decodes packets and
  writes them to Postgres. It owns the schema (creates and migrates the tables
  at startup) and runs retention. It is the only writer of measurement data,
  so run exactly one.
- **`corescope-server`** loads the packets into an in-memory store with indexes
  (hash, observer, node, path hop, payload type, ...), serves the REST API, the
  WebSocket broadcast and the static frontend on port 3000, and polls the
  database for new rows. Its analyzer sessions are read-only and it keeps no
  local state, so it scales out.
- They share nothing but the database. Their handoffs (geo-prune requests, the
  multi-byte capability snapshot, the ingestor's counters, the saved
  geo_filter) are tables too.
- Also in the image: `corescope-decrypt` (decrypt a hashtag channel's history,
  [docs/decrypt.md](docs/decrypt.md)) and `corescope-topostgres` (copy an
  upstream SQLite deployment into Postgres once,
  [docs/deployment.md](docs/deployment.md#moving-an-upstream-sqlite-deployment-to-postgres)).

Requirements: PostgreSQL **16 or newer**, database collation **`C`** (both
binaries check it at startup).

## Quick Start (local development)

You need Go (the version in `cmd/server/go.mod`), a Postgres 16+ database and
an MQTT feed.

1. Create a database with the `C` collation:

   ```bash
   createdb -T template0 --locale=C -E UTF8 corescope
   export CORESCOPE_POSTGRES_DSN='postgres://corescope:secret@localhost:5432/corescope?sslmode=disable'
   ```

2. Build:

   ```bash
   make build        # dist/corescope-{server,ingestor,decrypt,topostgres}
   ```

3. Configure: copy `config.example.json` to `config.json` and set at least an
   MQTT source:

   ```json
   {
     "mqttSources": [
       {
         "name": "local",
         "broker": "mqtt://localhost:1883",
         "topics": ["meshcore/+/+/packets"]
       }
     ],
     "channelKeys": {
       "public": "8b3387e9c5cdea6ac9e5edbaa115cd72"
     }
   }
   ```

   The connection string comes from `CORESCOPE_POSTGRES_DSN` (or `db.postgres`
   in the config). See [docs/user-guide/configuration.md](docs/user-guide/configuration.md)
   for every option.

4. Run (the ingestor creates the tables on first start; start it first):

   ```bash
   ./dist/corescope-ingestor -config config.json &
   ./dist/corescope-server -config-dir . -public public -port 3000
   ```

   Open `http://localhost:3000`.

To decode a single raw hex packet without storing it, use `POST /api/decode`.

## Deployment

The image (`Dockerfile`, `make docker-build`) contains all four binaries and
the frontend and runs the server by default. The Kubernetes setup
(CloudNativePG, Deployments for server and ingestor, probes, Ingress),
backups, and moving an upstream SQLite deployment over are in
[docs/deployment.md](docs/deployment.md).

## MQTT Setup

1. **Flash an observer node** with the `MESH_PACKET_LOGGING=1` build flag
2. **Connect it via USB** to a host running [meshcoretomqtt](https://github.com/Cisien/meshcoretomqtt)
3. **Configure meshcoretomqtt** with your IATA region code and MQTT broker address
4. **Packets appear** on topic `meshcore/{IATA}/{PUBKEY}/packets`

## Project Structure

```
cmd/
  server/        HTTP API, WebSocket, in-memory packet store
  ingestor/      MQTT ingestor, the database's only writer
  decrypt/       channel history decryption CLI
  topostgres/    one-off SQLite-to-Postgres copy
internal/
  store/         storage packages, one per table group (+ handoff, migrate)
  pgconn/        Postgres driver setup, DSN handling, collation check
  dbconfig/      the shared db.postgres / CORESCOPE_POSTGRES_DSN setting
  dbschema/      schema readiness checks
  users/         accounts (user management)
  ...            channel, geofilter, lora, mailer, packetpath, perfio, sigvalidate
public/          vanilla JS frontend (no build step)
tests/           Node unit tests (tests/unit, run by test-all.sh) and Playwright E2E (tests/e2e)
test-fixtures/   E2E fixture data (loaded by scripts/e2e-db.sh)
scripts/         tooling (E2E database, coverage, lint helpers)
docs/            user guide, API reference, deployment, design records
```

## For Developers

### Building

```bash
make build         # all four binaries for your machine, into dist/
make build-server  # just one
make crossbuild    # static linux/amd64 + linux/arm64 binaries
make docker-build  # multi-arch image via buildx
```

Every binary is pure Go (`CGO_ENABLED=0`), so cross-compiling needs nothing but
the Go toolchain. The repository is several Go modules wired with `replace`
directives; the Makefile changes into each one.

### Tests

```bash
# Go: every module; the tests need a Postgres database they may create schemas in
export CORESCOPE_TEST_PG_DSN='postgres://user:pass@localhost/corescope_test?sslmode=disable'
make test

# Frontend unit tests (Node, no server)
sh test-all.sh     # or: npm test (with coverage)

# Playwright E2E: build the fixture database, start a server on it, run the suite
make build
DSN=$(INGESTOR=./dist/corescope-ingestor scripts/e2e-db.sh "$ADMIN_DSN" e2e)
CORESCOPE_POSTGRES_DSN="$DSN" ./dist/corescope-server -port 13581 -public public &
BASE_URL=http://localhost:13581 node tests/e2e/test-e2e-playwright.js
```

`scripts/e2e-db.sh` needs `psql` and drops and rebuilds the given schema;
`CHROMIUM_PATH` picks the browser for Playwright. Never point E2E tests at a
production instance. See [docs/frontend-testing.md](docs/frontend-testing.md).

## Contributing

Read [AGENTS.md](AGENTS.md) for the architecture, coding conventions, testing
requirements and engineering principles before submitting a change.

## License

GPL-3.0-or-later
