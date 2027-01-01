# CoreScope Deployment Guide

How to run CoreScope (this Postgres fork) in production: on Kubernetes, with
a Postgres database managed by CloudNativePG. The pieces are generic; any
Postgres 16+ with the `C` collation and any way of running two containers
works the same way.

## Table of Contents

- [What runs](#what-runs)
- [Requirements](#requirements)
- [The image](#the-image)
- [Database](#database)
- [Configuration](#configuration)
- [Short links](#short-links)
- [Kubernetes example](#kubernetes-example)
- [MQTT](#mqtt)
- [TLS / HTTPS](#tls--https)
- [Moving an upstream SQLite deployment to Postgres](#moving-an-upstream-sqlite-deployment-to-postgres)
- [API Documentation](#api-documentation)
- [Behind a CDN (Cloudflare, Fastly)](#behind-a-cdn-cloudflare-fastly)
- [Monitoring & Health Checks](#monitoring--health-checks)
- [Backup & Restore](#backup--restore)
- [Troubleshooting](#troubleshooting)

---

## What runs

| Process | Role | Replicas |
|---------|------|----------|
| `corescope-ingestor` | Subscribes to MQTT, decodes packets, writes them to Postgres. Creates and migrates the tables at startup and runs retention. The **only** writer of measurement data. | exactly 1 |
| `corescope-server` | HTTP API, WebSocket broadcast and the static frontend on port 3000. Reads the analyzer tables in read-only sessions into an in-memory packet store. Stateless. | 1 or more |

The two share nothing but the database. What they hand each other (a
confirmed geo-prune, the multi-byte capability snapshot, the ingestor's
counters, the geo_filter an admin saved in the UI) lives in small tables
(`prune_requests`, `mbcap_snapshot`, `ingestor_stats`, `settings`), so no
shared volume is needed and the config can be a read-only mount. See
[postgres-migration.md](postgres-migration.md) (D27) for the design.

Run a single ingestor: two would both consume MQTT and both write. Servers
scale out freely; each one loads its own packet store, so plan memory per
replica.

### Cold-start memory

These figures are upstream's, measured on its SQLite build; they have not been repeated on Postgres.

With a 512 MiB packet-store budget, the target for peak resident memory (RSS) was 665.6 MiB, or 1.3 times the budget. All three starts at 1.5 million observations stayed below it. At 7.3 million observations all three exceeded it, even though both databases held the same 500,000 transmissions. More receivers recorded each transmission in the larger fixture. [Cold-load target (#836)](https://github.com/Kpa-clawbot/CoreScope/issues/836)

| Observations in SQLite | Eligible transmissions | Transmissions in memory | Observations in memory | Peak server RSS (MiB) | Peak cgroup memory (MiB) |
|---:|---:|---:|---:|---:|---:|
| 150,000 | 50,000 | 50,000 | 150,000 | 334.5–400.7 | 348.3–498.4 |
| 1,500,000 | 500,000 | 86,480 | 259,440 | 556.5–593.3 | 619.2–1,024.0 |
| 7,300,000 | 500,000 | 86,480 | 1,097,200 | **981.5–1,009.1** | 971.0–997.9 |

Each range covers three fresh server processes on Linux/amd64 with Go 1.27.2. All nine completed without a cgroup out-of-memory event. The cgroup v2 limit was 1 GiB with swap disabled. Only the server ran in it, with `GOMAXPROCS=2` and `GOMEMLIMIT=850MiB`. For an all-in-one deployment, measure the server, ingestor and any broker or proxy together with the site's receiver mix.

Two of the 1.5-million-observation runs reached the cgroup limit. Its `memory.peak` includes file cache charged to that group. A cached page can count toward process RSS while another cgroup owns the charge. The OS file cache was uncontrolled across starts. [Linux cgroup memory accounting](https://docs.kernel.org/admin-guide/cgroup-v2.html#memory-ownership)

#### Reproducing the measurement

1. For each of the first two rows, run the benchmark ingestor's `TestCoreScopeBenchmark` with `mode=prepare` in the JSON file named by `CORESCOPE_BENCH_CONFIG`. Set corpus `S`, seed `20261008`, 2,000 nodes, 32 observers, four days, the table's SQLite row counts and an epoch set to generation time. Five of the 32 configured observers recorded these observations. [Fixture generator from #2152 at `86c58385`](https://github.com/Kpa-clawbot/CoreScope/blob/86c58385f6f007b510e4db179769e105c07eddc0/scripts/sqlite-benchmark/overlays/sqlite_adapter_test.go#L229), [build and invocation](https://github.com/Kpa-clawbot/CoreScope/blob/86c58385f6f007b510e4db179769e105c07eddc0/scripts/sqlite-benchmark/run.py#L833-L862)
2. For the largest fixture, start with a copy of the 1.5-million-observation database. Copy the original observation rows three times, adding 5, 10 and 15 respectively to `observer_idx`. Copy the first 1,300,000 original rows by ID once more with an offset of 20. Give each copy a new ID and direction `rx`, preserving its transmission, timestamp and path. Refresh the per-observer packet counts. This yields 25 active observers.
3. In `packetStore`, set `maxMemoryMB=512`, `retentionHours=168` and `hotStartupHours=0`. All transmissions in these fixtures qualified by `last_seen`. Start the server in a fresh cgroup for each run. From launch, sample `VmHWM` in `/proc/<pid>/status` and keep the highest reading until `/api/perf` reports `packetStore.backgroundLoadComplete=true` and `packetStore.backgroundLoadFailed=false`. HTTP can be ready earlier. At completion record the store's `inMemory` and `totalObservations` and the cgroup's `memory.peak` and `memory.events`. [Server loader at `2df9ac7a`](https://github.com/Kpa-clawbot/CoreScope/blob/2df9ac7a70bcc6757c5caaf5e5ddafcad7374e2d/cmd/server/chunked_load.go#L286)

---

## Requirements

| Resource | Notes |
|----------|-------|
| Postgres | **16 or newer** (the hop index uses `IS JSON`), database collation **`C`** |
| Server memory | Grows with retained packets: about 300 MB for 56K packets. Bound it with `packetStore.maxMemoryMB` / `packetStore.retentionHours`. |
| Ingestor memory | Small; its queue is bounded by `ingestBufferSize` |
| Architecture | `linux/amd64`, `linux/arm64` |
| MQTT broker | Your own (Mosquitto, EMQX, ...) or a shared feed; none ships in the image |

`GOMEMLIMIT` (or `runtime.maxMemoryMB` in config.json; the environment
variable wins) sets Go's soft memory limit for either binary. Set it to at
least 1.5x the working set and below the container's memory limit: lower
values make the garbage collector spin.

`make web` leaves precompression off by default. For a host that serves
precompressed assets, set `PRECOMPRESS=true` and install Node.js in the
packaging environment. The packager keeps the originals and writes Brotli
(`.br`) and gzip (`.gz`) copies of text assets when smaller.
`Dockerfile.web` enables this automatically for Caddy.

---

## The image

Built from the repository's `Dockerfile` (`make docker-build`, or the
GitHub workflow `.github/workflows/build.yml`, which builds on every pull
request and pushes on `dev` and `main`). It is `distroless/static`: no shell, no
package manager, runs as the non-root user 65532, and nothing in it is
written at runtime, so `readOnlyRootFilesystem: true` works.

| Path | What |
|------|------|
| `/app/corescope-server` | Entrypoint. Default arguments: `-config-dir /app/config -public /app/public -port 3000` |
| `/app/corescope-ingestor` | Run with `-config /app/config/config.json` |
| `/app/corescope-decrypt` | CLI: decrypt a hashtag channel's history from the database ([decrypt.md](decrypt.md)) |
| `/app/corescope-topostgres` | One-off: copy an upstream SQLite deployment into Postgres ([below](#moving-an-upstream-sqlite-deployment-to-postgres)) |
| `/app/public/` | Frontend |
| `/app/channel-rainbow.json` | Known channel keys; `CHANNEL_KEYS_PATH` points at it |
| `/app/config/config.json` | Mount your config here |

There is no Caddy, Mosquitto, supervisord or entrypoint script in the image:
TLS termination and the MQTT broker are the deployment's job.

Server flags: `-config-dir` (directory holding config.json), `-port`
(overrides `port` in the config), `-public` (static files), `-poll-ms`
(fallback poll interval for the WebSocket broadcast, default 1000: new
packets are normally read as soon as they are committed, through a Postgres
`LISTEN` on `corescope_packets`).
Ingestor flags: `-config` (default `config.json`), `-init-db` (create the
tables and exit).

---

## Database

Both binaries take the connection string from the `CORESCOPE_POSTGRES_DSN`
environment variable or, if that is unset, from `db.postgres` in
config.json. Prefer the environment variable: it keeps the password out of
the config. Without either, both refuse to start. Both also refuse a
database whose collation is not `C` (text comparison must be byte order).

```
postgres://corescope:<password>@db:5432/corescope?sslmode=require
```

The ingestor creates the tables at startup and migrates them on upgrade
(`corescope-ingestor -init-db` does only that and exits). The server checks
that the schema is ready and exits if it is not, so on a fresh database it
restarts until the ingestor has run once. `dbPath` / `DB_PATH` from an
upstream config are ignored (with a log line).

User management (optional, `userManagement.enabled`) keeps its accounts in
a `users` schema of the same database, written by the server through a
connection confined to that schema.

Creating a suitable database by hand:

```sql
CREATE DATABASE corescope OWNER corescope
  TEMPLATE template0 ENCODING 'UTF8' LC_COLLATE 'C' LC_CTYPE 'C';
```

---

## Configuration

Copy [`config.example.json`](../config.example.json) and keep what you
need; every key is optional and has a default. The main groups:

- `mqttSources`: brokers, topics, credentials, per-source IATA filter
- `channelKeys`, `hashChannels`: channel decryption
- `branding`, `theme`, `nodeColors`, `home`: look and onboarding text
- `healthThresholds`, `retention`, `packetStore`: aging, data lifetime, memory
- `geo_filter`, `regions`, `areas`: geography (a geo_filter saved in the UI
  is stored in the database and overrides the config one; see
  [user-guide/geofilter.md](user-guide/geofilter.md))
- `map.tiles`: tile providers
- `userManagement`, `clientRxCoverage`, `shortLinks`: optional features (for
  `shortLinks` see [Short links](#short-links))
- `apiKey`: protects the admin endpoints

The full reference is [user-guide/configuration.md](user-guide/configuration.md).

### Environment variables

| Variable | Binary | Description |
|----------|--------|-------------|
| `CORESCOPE_POSTGRES_DSN` | all | Postgres connection string (wins over `db.postgres`; default of `-postgres` in decrypt and topostgres) |
| `GOMEMLIMIT` | server, ingestor | Go soft memory limit (wins over `runtime.maxMemoryMB`) |
| `MQTT_BROKER`, `MQTT_TOPIC` | ingestor | One broker instead of `mqttSources` (topic default `meshcore/#`) |
| `CHANNEL_KEYS_PATH` | ingestor | Channel key file; set to `/app/channel-rainbow.json` in the image |
| `CORESCOPE_DB_SLOW_WRITER_MS` | ingestor | Log database writes slower than this |
| `CORS_ALLOWED_ORIGINS` | server | Allowed cross-origin callers |
| `CORESCOPE_VERSION` | server | Version string reported by the server (overrides the build's) |
| `CORESCOPE_BREVO_API_KEY`, `CORESCOPE_POSTAL_API_KEY`, `CORESCOPE_BREVO_WEBHOOK_SECRET`, `CORESCOPE_POSTAL_WEBHOOK_SECRET` | server | Mail provider secrets for user management |
| `CORESCOPE_PUSH_RELAY_STATE` | server | Path prefix for the push relay's credential and lifecycle files (`<prefix>.push-relay.json` and others). Set it to a mounted path before enrolling with a relay; without it they go to the temp directory and are lost with the container |
| `CORESCOPE_SHORTLINKS_API_KEY`, `CORESCOPE_SHORTLINKS_BASE_URL` | server | Kutt API key and this site's public address for [short links](#short-links) (win over `shortLinks.apiKey` and `shortLinks.baseUrl`) |
| `ENABLE_PPROF`, `PPROF_PORT` | server, ingestor | Go profiler endpoint |

### Map tile providers

Map tiles are configured under `map.tiles` in `config.json`. Several providers are built in; you switch whole provider groups on or off, set the key for Carto, and can add your own tile servers. Everything under `map.tiles` is sent to every visitor (see [Public config and privacy](#public-config-and-privacy)).

#### How the picker works for visitors

The Map, Live and Repeater Planner pages show the layer picker. Every other map (node detail, node reach, RX coverage, the Analytics route map and the home mini-map) has no picker but follows the same choice; because those maps never load MapLibre, a vector choice shows the theme's default raster map there. **Auto** is the default: it picks the light or dark map to match the current theme, using `lightDefault` / `darkDefault`. A visitor can instead pin a specific map. Pinned maps are listed in **Street**, **Topographic** and **Satellite** groups (gray styles follow the plain ones inside each group), and a separate **Overlays** group has checkboxes for layers drawn on top of the map (place labels, hillshade). A pin is saved per browser in `localStorage` (`mc-tile-pinned`) and survives a reload: every picker opens on it until the visitor picks **Auto** again, and the maps without a picker show it whenever it suits the current theme (satellite always does), otherwise the theme's map. A pin made in another tab reaches the open maps without a picker at once; an open picker keeps its own selection until the page is reloaded. Ticked overlays are saved the same way. Nothing is stored on the server.

#### Built-in providers

The group is the key under `map.tiles.providers`. "Default" is the state when the group is absent from your config.

| Group | Maps (ids) | Category | Theme | Key | Default | Terms |
|---|---|---|---|---|---|---|
| `carto` | `carto-light`, `carto-dark`, `carto-voyager`, `carto-voyager-dark`, `positron-dark` | street | light / dark | Yes, free (see [below](#carto-now-requires-an-api-key)) | On | Free key, 5M tiles/month |
| `osm` | `osm-standard`, `osm-dark` | street | light / dark | Optional (`provider` + `token`: `thunderforest`, `maptiler` or `mapbox`) | Off | Without a token this is the OSM community server: fair use only |
| `opentopomap` | `opentopomap` | topographic | light | No | Off | Fair use, zoom up to 17 |
| `stamen` | `stamen-toner-lite`, `stamen-toner-dark` | street | light / dark | Yes (`token`, Stadia Maps); not offered without one | Off | Stadia Maps terms |
| `usgs` | `usgs-topo`, `usgs-imagery` | topographic, satellite | light | No | Off | US coverage, zoom up to 16 |
| `esri` | `esri-darkgray-labels` | street | dark | No | Always on | Esri terms |
| `eox` | `eox-s2-2025`, `eox-s2-2016` (Sentinel-2 satellite), `eox-terrain-light`; overlays `eox-labels`, `eox-labels-dark` | satellite, topographic | any (satellite), light (terrain) | No | Off | 2016 imagery CC BY 4.0; 2025 imagery CC BY-NC-SA 4.0 (non-commercial) |
| `osmfr` | `osmfr-hot` (Humanitarian), `osmfr-cyclosm` (CyclOSM), `osmfr-gray` (OSM Gray), `osmfr-gray-dark` (OSM Gray Dark) | street, topographic | light / dark | No | Off | OSM France community servers, donation-funded fair use |
| `openfreemap` | `openfreemap-liberty`, `-bright`, `-positron` (light); `openfreemap-dark`, `-fiord` (dark) | street (vector) | light / dark | No | Off | Free, no limits |
| `versatiles` | `versatiles-colorful`, `-muted`, `-gray` (light); `versatiles-colorful-dark`, `-gray-dark` (dark) | street (vector) | light / dark | No | Off | Free |
| `hillshade` | overlay `hillshade` | overlay | any | No | Off | Elevation tiles from AWS Open Data by default |

**EOX licensing.** The 2016 Sentinel-2 imagery is CC BY 4.0. The later years (including 2025) are CC BY-NC-SA 4.0, which excludes commercial use. The group is off by default; a commercial deployment should leave it off or license the imagery from EOX. The EOX group also carries Terrain Light and the place-label overlays, so leaving it off leaves those out too.

**Be a good neighbour.** OSM France, OpenTopoMap and the OSM community server are volunteer-run. Keep your instance's traffic modest, or self-host (see [Self-hosting](#self-hosting-tiles)).

#### Turning groups on and off

Set `enabled` on a group:

```json
"map": {
  "tiles": {
    "providers": {
      "osm":         { "enabled": true },
      "openfreemap": { "enabled": true },
      "hillshade":   { "enabled": true }
    }
  }
}
```

- `eox`, `osmfr`, `openfreemap`, `versatiles`, `hillshade`, `osm`, `opentopomap`, `stamen` and `usgs` are off until you set `"enabled": true` (the boolean; a string does not count). `stamen` additionally needs a `token`. Upgrading therefore changes nothing in the picker until you turn a group on: check the group's terms in the table above first.
- `carto` is on unless `"enabled": false`; `esri` is always available.
- Disabling a group removes its maps from the picker. If a visitor had saved one, or `darkDefault` / `lightDefault` names one, it falls back to the default.

`darkDefault` and `lightDefault` pick which map **Auto** uses in the dark and light theme. They take any registered map id from the table above or a custom entry as `custom-<id>`. Defaults are `carto-dark` and `carto-light`; an unknown or disabled id is ignored.

#### Your own tile servers: `map.tiles.custom`

`map.tiles.custom` is a list of up to 20 entries. Each appears in the picker as `custom-<id>`. Custom entries are always enabled when valid.

| Field | Required | Values | Default |
|---|---|---|---|
| `id` | Yes | 1-32 characters of `a-z`, `0-9`, `-`, starting with a letter or digit. Unique across all custom entries | |
| `url` | Yes | See URL rules below. Raster: an XYZ template containing `{z}`, `{x}` and `{y}` (or `{-y}`). Vector: a MapLibre style JSON URL | |
| `label` | No | Text, at most 64 characters | the `id` |
| `type` | No | `light`, `dark` or `any`. `any` is listed under both themes and is never color-inverted (use for satellite) | `light` |
| `category` | No | `street`, `topo` or `satellite` | `street` |
| `format` | No | `raster` or `vector` | `raster` |
| `attribution` | No | Plain text, at most 200 characters (HTML is escaped, not rendered) | empty |
| `maxZoom` | No | Number, clamped to 0-24 | 19 |
| `maxNativeZoom` | No | Number, clamped to 0-24. Highest zoom the server really has; the browser stretches tiles above it up to `maxZoom` | unset |
| `subdomains` | No | 1-8 characters of `a-z`, `0-9`, used for `{s}` | `abc` |
| `overlay` | No | `true` adds a raster layer drawn over the base map (checkbox under **Overlays**) instead of a base map. Must be `format: "raster"` | `false` |

**URL rules.** `url` is at most 2048 characters and must be one of:

- `https://host/...` or `http://host/...` (an `http://` tile URL is blocked by browsers on an `https` page, and vector maps refuse it outright);
- a same-site path starting with a single `/`, for example `/tiles/{z}/{x}/{y}.png`.

Rejected: any other scheme (`javascript:`, `data:`, `file:`, `ftp:`), protocol-relative `//host/...`, `/\host`, credentials in the URL (`user:pass@host`), backslashes, whitespace or control characters, and any `{...}` other than `{z}` `{x}` `{y}` `{s}` `{r}` `{-y}`.

**What happens to a bad entry.** An invalid entry is skipped; the rest still load. For each skipped entry the browser console shows one warning such as `[tiles] custom tile "ours" skipped: url must be an https://, http:// or '/' URL ...` that names the entry's `id` and the reason (it never prints the URL, which may carry a key). If the `id` itself is invalid the warning names the list position instead, for example `map.tiles.custom[2] skipped: id must be ...`. Entries beyond the 20th are ignored with a warning, a duplicate `id` is skipped, and a vector entry with `overlay: true` is skipped. Open the browser console on the map page to check your config.

**Example 1: self-hosted raster XYZ server**

```json
"custom": [
  {
    "id": "ours",
    "label": "Our tile server",
    "type": "light",
    "category": "street",
    "format": "raster",
    "url": "https://tiles.example.org/{z}/{x}/{y}.png",
    "attribution": "(c) OpenStreetMap contributors",
    "maxZoom": 19
  }
]
```

**Example 2: self-hosted vector style**

The `url` is a MapLibre style JSON. It can come from a self-hosted OpenFreeMap, or from tileserver-gl, Martin or Protomaps serving a `style.json`. The tile and glyph URLs inside the style must also be `https://` (or `http://` only if the page itself is `http://`).

```json
"custom": [
  {
    "id": "ours-vector",
    "label": "Our vector map",
    "type": "light",
    "category": "street",
    "format": "vector",
    "url": "https://maps.example.org/styles/liberty",
    "attribution": "OpenMapTiles, OpenStreetMap contributors"
  },
  {
    "id": "ours-vector-dark",
    "label": "Our vector map (dark)",
    "type": "dark",
    "format": "vector",
    "url": "https://maps.example.org/styles/dark",
    "attribution": "OpenMapTiles, OpenStreetMap contributors"
  }
]
```

**Example 3: a raster overlay (contour lines)**

Use transparent PNG tiles. The overlay is off until a visitor ticks it under **Overlays**.

```json
"custom": [
  {
    "id": "contours",
    "label": "Contour lines",
    "overlay": true,
    "format": "raster",
    "url": "https://tiles.example.org/contours/{z}/{x}/{y}.png",
    "attribution": "Contours (c) Example Org",
    "maxZoom": 19,
    "maxNativeZoom": 16
  }
]
```

To make a custom map the default, name it in `darkDefault` / `lightDefault`, for example `"lightDefault": "custom-ours"`.

#### Vector maps

OpenFreeMap, VersaTiles and custom `vector` entries are drawn with MapLibre GL, which is vendored in `public/vendor/` (no third-party script host). It is about 380 KB gzipped and is downloaded only the first time a vector map is shown; visitors who stay on raster maps never fetch it. The scripts are loaded with Subresource Integrity, so a proxy or CDN that rewrites JavaScript (minifying, injecting) makes them fail the check: vector maps then fall back to the raster map with only a console warning. Serve `public/vendor/` unmodified. If WebGL is unavailable, the library fails to load within 15 seconds, or the GL context is lost, the map falls back to the shipped default raster map for the current theme (Carto Positron or Carto Dark).

#### Hillshade overlay

The `hillshade` overlay shades terrain in the visitor's browser from Terrarium-encoded elevation tiles (`elevation m = R*256 + G + B/256 - 32768`, 256x256 or 512x512 PNG). By default it reads AWS Open Data, the same bucket the repeater planner uses for `terrain.tileUrl`. To read from your own mirror, set a template URL (same URL rules as `custom`, and it must contain `{z}`, `{x}`, `{y}`; otherwise the default is used and a console warning is logged):

```json
"hillshade": { "enabled": true, "url": "https://tiles.example.org/terrarium/{z}/{x}/{y}.png" }
```

The tile host must allow cross-origin image reads (`Access-Control-Allow-Origin`); without it the browser cannot read pixels and the overlay stays blank. It is off for visitors until they tick it.

#### Tropospheric ducting overlay

Under some weather conditions a layer of the lower atmosphere traps radio waves and carries them far beyond the horizon. The ducting overlay forecasts where that can happen and whether the duct is able to carry LoRa. It shows up as an **Overlays** entry named "Tropospheric ducting" on the Map, Live and Repeater Planner pages, but only when you enable it. It is off by default.

The LoRa verdict (the dashed outline and the popup's LoRa lines) is judged against `los.frequencyMhz`, the frequency the line-of-sight tools use, when line of sight is enabled and you have set it to your mesh's frequency (for example 869.525 in Europe). With line of sight off, or with `los.frequencyMhz` left at its default of 910.525 MHz, the overlay judges 868 and 915 MHz separately: the default alone does not tell it which band your mesh uses. On a 910.525 MHz mesh the dashed outline is the same either way (the figure it is compared with is rounded to two significant figures, so nothing falls between 910.525 and 915); the popup shows the 868 and 915 MHz lines instead of one line for 910.525.

**It makes outbound requests.** The server downloads a pressure-level weather forecast from [Open-Meteo](https://open-meteo.com) (`api.open-meteo.com`). Visitors' browsers never contact Open-Meteo; they only read the result from `GET /api/ducting` on your server. Nothing is written to the database. The forecast is held in memory and rebuilt after a restart.

**Running your own Open-Meteo is recommended, not required.** The public API works out of the box for a non-commercial site: the call budget below keeps one instance inside the free limits, by making the grid coarser or the refreshes less frequent when it has to. A self-hosted Open-Meteo has no call limits at all. CoreScope switches the budget off for it, so the grid, the refresh interval and the number of replicas are no longer limited by API calls. What it costs is running that instance: it downloads and stores the forecast model's data itself (see *Self-hosting Open-Meteo* below). Self-hosting is required only where Open-Meteo's terms require it: the free public API is for non-commercial use.

Open-Meteo's free API is for **non-commercial use only** (data licence CC BY 4.0), and has limits of 600 calls per minute, 5,000 per hour and 10,000 per day. The limits count per IP address: several CoreScope instances on one host or behind one NAT address (for example a live and a staging instance) share them, and each instance's own call budget (below) does not know about the others. Give only one of them the ducting overlay, or point the others at a self-hosted Open-Meteo. The same applies to several server replicas of one installation behind a load balancer: each replica fetches the forecast on its own, so N replicas use N times the calls, and until every replica has refreshed they can answer with different forecasts. With more than one replica, point `baseUrl` at a self-hosted Open-Meteo. For a commercial deployment, self-host Open-Meteo (open source, AGPL) and point `baseUrl` at it, see below; that is the only case where self-hosting is required. There is no API-key setting.

Enable it in `config.json`:

```json
"ducting": { "enabled": true }
```

The map colours the mean refractivity gradient over the lowest 1.5 km above ground (N/km), the ITU-R P.453 style gradient, which tracks where radio signals bend most. On high terrain the models' top level (700 hPa, usually about 2,900 to 3,200 m above sea level) can be less than 1.5 km above the ground; there the mean is taken over the depth that is available, as long as it is at least 1 km. In practice a cell whose model ground is up to roughly 1,500 m gets the full 1.5 km mean, one up to roughly 2,000 m (Denver, about 1,600 m, for example) the shallower mean, and one higher than that gets no colour: Mexico City (about 2,240 m, 700 hPa only about 860 m above the ground), Bogotá or the high Andes and Tibet have no field value. Their duct class is still computed from the levels there are. `GET /api/ducting` carries the mean per cell and hour as `n` (N/km, rounded) next to the duct class and the other fields. `n` = 0 means no data (no forecast, or less than 1 km of profile above the ground), not a zero gradient.

The defaults suit most sites. All keys are optional:

| Key | Default | Allowed | Meaning |
|-----|---------|---------|---------|
| `enabled` | `false` | `true` / `false` | Turns the feature on. When off, `GET /api/ducting` returns 404 and the overlay is not offered. |
| `model` | `"gfs"` | `gfs`, `icon`, `rrfs-conus` | Weather model, see the table below. |
| `area` | none | `[south, west, north, east]` in degrees | Forecast this box instead of the bounding box of your nodes. `-90 <= south < north <= 90`, `-180 <= west < east <= 180`. An invalid value is ignored with a warning. |
| `marginDeg` | `5` | `0` to `10` | Degrees added on every side of the bounding box of your nodes, so the overlay reaches past the outermost nodes. `0` forecasts just the bounding box itself. Ignored when `area` is set. |
| `gridStepDeg` | `0.5` | `0.25` to `2` | Grid cell size in degrees. |
| `maxPoints` | `450` | `1` to `1000` | Most grid cells (forecast points) to fetch. With the other defaults the grid keeps 0.5 degree cells only while the nodes' box plus the 5 degree margin fits in 450 cells, which means nodes spread over at most about half a degree each way (21 x 21 = 441 cells); a wider mesh gets 1 degree cells (nodes spread up to about 11 degrees each way), see *Call budget*. The server may lower this further to stay inside the daily call budget. |
| `refreshMinutes` | `360` | `60` to `1440` | How often to fetch a new forecast. GFS itself only runs every 6 hours. |
| `forecastHours` | `48` | `1` to `120` | How many hours ahead the time slider can go. At least the refresh interval in hours (rounded up) plus 2, so a forecast never runs out before the next one lands; a smaller value is raised with a warning. |
| `baseUrl` | `"https://api.open-meteo.com"` | absolute `http(s)` URL, no credentials | Open-Meteo server to use. |

A value outside its allowed range is replaced by the default and a warning naming the key is logged at startup (`[ducting] ...`). Warnings never print `baseUrl`.

By default the forecast covers the bounding box of your nodes plus `marginDeg` (5 degrees) on every side, filled edge to edge, so the map's normal view is covered with a continuous field with no gaps between nodes. The box takes the shortest way round the globe: nodes at 179 and -179 degrees longitude give a narrow box across the antimeridian, not one 358 degrees wide. Cell centres are always longitudes from -180 up to (not including) 180. Set `area` to forecast a fixed region instead (the box and `marginDeg` are then ignored).

Which nodes place the box:

- Only nodes with a position whose `last_seen` is within the last 14 days. A node not heard for longer, or with no readable `last_seen`, is left out.
- Nodes that are hidden or blacklisted are left out, so they cannot stretch the box.
- With 5 or more such nodes, nodes far from the rest are left out: the server takes the median latitude and the median longitude of the nodes (longitude measured along the shortest way round, so a mesh across the antimeridian is handled correctly), and drops every node farther from that point than 500 km or 4 times the median distance of all nodes from it, whichever is larger. A few nodes far away (in a mesh of 20 or more, even several advertising the same wrong position) then cannot stretch the grid across an ocean, while a mesh genuinely spread over a region (say from Texas to Florida) is kept whole. At most 10% of the nodes (or one node, in a mesh of fewer than 20) are left out this way: if more are that far away, only the farthest ones are left out, up to that limit, and the rest stay in the box, since the mesh may genuinely span several areas (set `area` if you want a tighter grid). With fewer than 5 nodes nothing is left out. The regions-around-nodes fallback (see *Call budget*) still covers every node.

Each refresh logs the grid it used, without naming any node: `[ducting] grid: box S..N, W..E (k nodes, t trimmed), step X deg, C cells` (`k` nodes inside the box, `t` left out as outliers; W is greater than E when the box crosses the antimeridian). With `area` set the line reads `[ducting] grid: area S..N, W..E, step X deg, C cells`.

**On a public instance, set `area`.** Without it the grid follows whatever positions nodes advertise, so anyone who can get a node onto your map can move part of the forecast, within the limits above. With `area` set the grid stays where you put it, whatever the nodes advertise.

**Models**

| `model` | Coverage | Pressure levels (1000 hPa up to) | Notes |
|---------|----------|-----------------------------------|-------|
| `gfs` (default) | Worldwide, NOAA GFS | 700 hPa, every 25 hPa (13 levels) | Best vertical detail of the global models. |
| `icon` | Worldwide, DWD ICON | 700 hPa, 8 levels (1000, 975, 950, 925, 900, 850, 800, 700) | Fewer low levels, so thin ducts are more likely to be missed. Cheaper per point. |
| `rrfs-conus` | Contiguous United States only | 700 hPa, every 25 hPa (13 levels) | Explicit opt-in, never the default. If `area` is unset, or reaches outside the contiguous US, a warning is logged and cells outside have no data. |

**Call budget**

This section applies to the public Open-Meteo API only; see *Self-hosting Open-Meteo* below.

Open-Meteo counts a request with more than 10 variables as several calls. CoreScope asks for temperature, humidity and height at every level plus three surface values. For GFS that is 42 variables per point, so **4.2 calls per point per refresh** (ICON: 27 variables, 2.7 calls).

The server limits the number of points so a day stays under 8,000 calls, leaving headroom below the 10,000 free limit: points <= 8,000 / (calls per point x refreshes per day). The effective limit is `min(maxPoints, that value)`, and is logged at startup. With the defaults, 450 points every 6 hours (4 refreshes a day) is 450 x 4.2 x 4 = about 7,600 calls a day (the GFS cap at that refresh is 476 points). A worked example: nodes spread over a region 20 x 15 degrees, with `gridStepDeg` 1, is 300 points, and 300 x 4.2 x 4 = about 5,000 calls a day. Refreshing hourly with GFS would cap you at about 79 points.

If the box has more cells than allowed, the step is doubled (0.5, 1, 2, 4, up to 8 degrees) until it fits, so the map gets coarser rather than the budget being exceeded. If the box needs more than `maxPoints` cells even at 8 degrees (nodes spread over most of the world), the server falls back to the regions around the nodes: the cells that contain a node plus `marginDeg` around each, doubling the step as needed and, at 8 degrees, keeping the cells with the most nodes first, then those closest to a node. It then logs `[ducting] node area too large for maxPoints even at 8 deg; covering the regions around nodes instead` once per refresh.

**How refreshing behaves**

- Against the public API the first fetch starts a random 1 to 5 minutes after the server starts, so a run of restarts, or several instances started together, do not all fetch at once. The call budget is kept in memory only, so every restart begins with a fresh one; the delay spreads those fetches out but does not make them free. With a self-hosted `baseUrl` the first fetch starts at once. After that a fetch runs every `refreshMinutes` (sooner after a failed or incomplete fetch), in the background. Until the first one finishes the overlay says the forecast is being prepared. The browser asks again every minute while it has no forecast, then every 30 minutes; those requests read the server's copy and never reach Open-Meteo.
- Points are requested in batches of 50; against the public API they are paced to at most 400 calls per minute. Every batch of a fetch asks for the same hours (`start_hour` to `end_hour`, from the hour the fetch started), so a fetch that runs past the top of an hour still lines up.
- If one batch fails (an HTTP error, a timeout, a bad answer), the others are kept. Its cells keep the previous forecast's values for the hours both forecasts cover (blank beyond that, or when there is no previous forecast), the server logs `[ducting] batch i of n failed, its k cells have no data: ...`, and the refresh line says how many cells were carried over. Carried cells are from the previous model run, not the one `generatedAt` names; `carried` in the `GET /api/ducting` answer counts them (left out when there are none). The server then fetches again after 5 minutes, doubling on repeated incomplete fetches up to `refreshMinutes`, instead of waiting a whole interval. Every retry asks for the whole grid and counts against the call budget. Against the public API the early retry is only made when the hourly and daily call caps have room for it and for every regular refresh in the 24 hours after it; with the defaults that is about one early retry a day. Otherwise the server logs `[ducting] no early retry: the call budget is kept for the regular refreshes; next refresh in ...` and fetches again after `refreshMinutes`. With a self-hosted `baseUrl` the early retry is always made. If more than half of the batches fail, the server stops asking and the whole refresh counts as failed.
- If a refresh fails, the last good forecast stays on the map. The server retries with a growing delay, and waits at least an hour after Open-Meteo answers that a rate limit was hit. A rate-limit answer (HTTP 429) ends the fetch at once, whatever batch it comes in.
- If there is nothing to forecast yet (no `area` and no node position from the last 14 days, or none inside a regional model's coverage), `GET /api/ducting` says `pending`, Open-Meteo is not contacted, and the server looks again every 5 minutes. It logs `[ducting] no grid cells yet ...` once, not on every retry. A forecast already on the map stays there.
- A forecast counts as expired an hour after its last forecast hour; the API then answers `error` with `forecast expired`.
- `GET /api/ducting` answers with `Cache-Control: public, max-age=300` when it has a forecast (`ok`), so a CDN or browser may keep it for 5 minutes, and with `no-store` while `pending` or on `error`. An `ok` answer also carries a weak `ETag: W/"<generatedAt>-<model>"` (weak because the gzip and the uncompressed body share it); a request whose `If-None-Match` names it, with or without the `W/` prefix, gets `304 Not Modified` with no body, so a client that already has this forecast does not download it again.

**Self-hosting Open-Meteo**

Follow the upstream documentation at <https://github.com/open-meteo/open-meteo> to run your own instance with the model you chose, then point CoreScope at it. When `baseUrl` is anything other than the public `api.open-meteo.com`, the free-tier call budget does not apply: the 8,000 calls a day limit is not used to lower `maxPoints`, the hourly and daily hard caps are not enforced, and the startup log says `(self-hosted: no call budget)` instead of `(budget cap N)`. Requests are not paced either (the 400 calls per minute pace is for the public API's per-minute limit); a 429 answer is still backed off from.

The check is on the host name in `baseUrl` only. If you put a proxy or cache in front of the **public** API, its `baseUrl` must keep the host name `api.open-meteo.com` (for example by resolving that name to the proxy); under any other name it counts as self-hosted, the call budget is switched off, and the instance can run past Open-Meteo's free limits.

```json
"ducting": { "enabled": true, "baseUrl": "https://weather.example.org" }
```

**What is public.** `/api/config/client` tells browsers only the model, its label, the grid step and the attribution text. `baseUrl` is never sent. The forecast cells themselves are public through `GET /api/ducting`.

**How it is calculated.** For each cell and hour, humidity is turned into water-vapour pressure, then into radio refractivity `N = 77.6 / T x (P + 4810 e / T)` (ITU-R P.453) and modified refractivity `M = N + 0.157 h` (h in metres above ground). Where M decreases with height in the lowest 3 km, the layer traps radio waves. Its thickness `d` (metres) and strength `ΔM` (M units) give the lowest frequency it can trap, `fmin ≈ 120000 / (d x √ΔM)` MHz. The same constant is used for surface-based and elevated ducts: ITU-R P.834 shows that an elevated duct's cutoff depends on the profile below it and can be higher or lower than a surface duct's, so there is no single correction factor, and the model's coarse levels would not support one. A 868 MHz LoRa signal needs `d x √ΔM` of at least about 138, for example a 44 m thick duct with ΔM of 10. Each profile starts at the model's 2 m values. A pressure level less than 30 m above that point is ignored: the two are different model products, and their small difference over a few metres would read as a steep gradient. A cell with no 2 m values for an hour has no data for that hour. The map's colour is the mean gradient of N from the 2 m surface point to 1.5 km above ground; where the profile stops lower (high terrain), from 2 m to its top, if that is at least 1 km up. Each cell is classed as normal, super-refraction (the refractivity gradient reaches -79 N/km or steeper, which stretches range without trapping), elevated duct (the layer starts above the ground) or surface-based duct.

**Limitations.** Say these to your users:

- The model levels are roughly 200 to 250 m apart near the ground, so thinner ducts are invisible. That includes most evaporation ducts over the sea.
- The grid is tens of kilometres across; a cell says nothing about local terrain or a single link.
- It is a forecast indicator, not a guarantee that a path will open or stay closed.
- An elevated duct mostly matters for nodes that sit inside it, such as high sites. A node on the ground below it usually does not benefit.

**Attribution.** Open-Meteo data is CC BY 4.0. The legend shows the required text ("Weather data by Open-Meteo.com (CC BY 4.0)" plus the model name); do not hide it. Weather models: NOAA (GFS, RRFS) and DWD (ICON).

#### Self-hosting tiles

Self-hosting removes the third-party dependency and keeps visitors' requests on your infrastructure. Follow the upstream documentation rather than any steps here:

- **OpenFreeMap**: run your own copy of the planet tiles and styles; see <https://github.com/hyperknot/openfreemap> (self-hosting guide). Point a `vector` custom entry at your `styles/<name>` URL.
- **Protomaps (PMTiles)**: a single-file tile archive served from static storage or a small server; see <https://docs.protomaps.com>. Use its style JSON as a `vector` custom entry.
- **Any XYZ raster server** (tileserver-gl, Martin, a static tile tree on object storage): use a `raster` custom entry.
- **Elevation for hillshade**: mirror the Terrarium tiles (`s3://elevation-tiles-prod/terrarium`, public, no credentials needed) and set `hillshade.url`. The bucket is large; mirror only your region's zoom levels (hillshade uses up to zoom 15).
- **Elevation for the planner**: mirror the SRTM `skadi` tree (`s3://elevation-tiles-prod/skadi`) and set `terrain.tileUrl` to its `https` base URL (no query string). That setting is server-side and separate from `map.tiles`; see [docs/api-spec.md](api-spec.md).

#### Public config and privacy

- **Everything under `map.tiles` is public.** The server sends it to every visitor, including anonymous ones. Never put credentials in a URL, and restrict any provider key by domain in that provider's dashboard. This applies to the Carto key, the `osm` and `stamen` tokens, and custom URLs alike.
- **Visitors' browsers fetch tiles directly** from the chosen host, not through CoreScope. That host sees the visitor's IP address and the map area being viewed. Browsers send only your site's origin as the Referer, not the full page path. If this matters for your users, pick a provider you trust or self-host.
- **A `/path` URL resolves against the page's origin.** On a static/CDN UI deployment (see [Static host or CDN](#static-host-or-cdn)) that is the UI host, not the API server.

#### CARTO now requires an API key

CARTO's raster basemaps (`carto-dark`, `carto-light`, `carto-voyager`,
`carto-voyager-dark`, `positron-dark`) require an API key. Without one, tiles
are still returned with a **200 status** but every one of them is stamped
`API KEY REQUIRED`, so nothing errors, no health check fires, and the map just
quietly looks broken.

Get a free key at <https://carto.com/basemaps/apikey>: no CARTO account, no
credit card, emailed back immediately, 5 million tile requests per calendar
month across raster and vector. Then set it as `key`:

```json
"map": {
  "tiles": {
    "providers": {
      "carto": { "enabled": true, "key": "YOUR_CARTO_KEY" }
    }
  }
}
```

Notes:

- The query parameter is `key`. **`api_key` is silently ignored** and still
  serves the watermarked tile.
- The key is sent to the browser, so treat it as public. CARTO asks for a domain
  when the key is issued, but whether that restriction is enforced on every
  request has not been verified here. Assume anyone can read the key from
  devtools and spend your quota. The 5M/month fair-use ceiling makes that
  low-impact for most deployments, but it is worth knowing.
- A wrong or expired key fails the same silent way as no key at all. Verify by
  **looking at a tile**, not by checking for a 200.
- CARTO has said it is considering freezing data updates to the raster
  basemaps. If you would rather not depend on them, set
  `"carto": { "enabled": false }` and use another provider: `esri` needs no
  key at all, and `osm`/`stamen` accept their own tokens.

---

## Short links

Optional and off by default. With `shortLinks.enabled`, CoreScope hands out
short URLs to its own views through a self-hosted
[Kutt](https://github.com/thedevs-network/kutt) instance, so a link such as
`https://corescope.example.org/#/nodes/<64 hex characters>` can be passed on
as `https://short.example/AbC123`.

```json
"shortLinks": {
  "enabled": true,
  "apiUrl": "http://kutt.kutt:3000",
  "apiKey": "",
  "baseUrl": "https://corescope.example.org",
  "expireIn": "30 days"
}
```

| Key | Default | Description |
|-----|---------|-------------|
| `enabled` | `false` | Turns the feature on |
| `apiUrl` | (required) | Where the server reaches Kutt, `http` or `https`. An in-cluster address is fine: only the server calls it (`POST <apiUrl>/api/v2/links`) |
| `apiKey` | (required) | A Kutt API key (Kutt, Settings, API). `CORESCOPE_SHORTLINKS_API_KEY` wins over the config value; keep the key there rather than in the file |
| `baseUrl` | `userManagement.publicBaseUrl` | The public address of this CoreScope, the start of every link's target. `CORESCOPE_SHORTLINKS_BASE_URL` wins over the config value, for deployments that share one config file but not one hostname |
| `expireIn` | `"30 days"` | Lifetime of a link, in Kutt's duration syntax (`"8h"`, `"2 weeks"`) |

The server refuses to start when the block is enabled without `apiUrl`, an
API key or a base URL, or with a value that is not valid.

What users get:

- a **Share** control in the top bar that copies a short link to the current
  view, including its filters, tab or map position (everything in the URL
  after `#`)
- **Copy short URL** on the node detail page copies a short link to the node
  (without the feature it copies the 8-character prefix URL)
- **Copy short link** next to **Copy Link** in the packet detail pane

What to know:

- **Only this site's own views can be shortened.** The browser sends the hash
  route (`#/nodes/...`), never a URL; the server prepends `baseUrl`. The
  route must belong to one of the public pages (home, packets, map, live,
  channels, nodes, tools and traces, observers, analytics, compare, scope
  audit, coverage, perf, audio lab). Account, login and admin pages are
  refused, and so is anything with whitespace or over 1024 characters.
- **Links expire** `expireIn` after they were created. Asking again for the
  same view returns the existing link with its original expiry, not a fresh
  one. An expired link stops working; nothing in CoreScope depends on it.
- **Limits:** 10 links per minute per client address and 300 per hour in
  total, counted per server process (per pod). The per-client limit needs the
  real client address, so list your ingress in `webSocket.trustedProxies` or
  `userManagement.trustedProxies`; without that only the hourly limit applies
  and the server logs it once.
- The domain of the short links is whatever the Kutt instance is set up to
  serve; CoreScope returns the link Kutt answers with.
- When Kutt is down or refuses the request the user sees "the link shortener
  is unavailable" and the server log has a `[shortlinks]` line with the
  status and the start of Kutt's answer. The API key is never logged.

`GET /api/config/client` carries `"shortLinks": {"enabled": true}` only when
the feature is on, and `POST /api/shortlinks` exists only then
([api-spec.md](api-spec.md#short-links-optional)).

## Kubernetes example

A complete, generic setup in one namespace: a CloudNativePG cluster, the
config as a Secret, a Deployment each for the ingestor and the server, a
Service and an Ingress. Replace the image, host name and sizes.

### Postgres (CloudNativePG)

```yaml
apiVersion: postgresql.cnpg.io/v1
kind: Cluster
metadata:
  name: corescope-db
  namespace: corescope
spec:
  instances: 2
  imageName: ghcr.io/cloudnative-pg/postgresql:16   # 16 or newer
  storage:
    size: 10Gi
  bootstrap:
    initdb:
      database: corescope
      owner: corescope
      localeCollate: C
      localeCType: C
```

CloudNativePG generates the Secret `corescope-db-app` with the owner's
credentials; its key `uri` is a ready connection string to the read-write
service, which is what `CORESCOPE_POSTGRES_DSN` takes. (CloudNativePG's
`initdb` default is already `C`; setting it keeps the requirement visible.)

### Config

```yaml
apiVersion: v1
kind: Secret
metadata:
  name: corescope-config
  namespace: corescope
stringData:
  config.json: |
    {
      "mqttSources": [
        {
          "name": "local",
          "broker": "mqtt://mqtt.example.org:1883",
          "topics": ["meshcore/+/+/packets"],
          "username": "corescope",
          "password": "change-me"
        }
      ],
      "apiKey": "change-me-too",
      "webSocket": { "trustedProxies": ["10.0.0.0/8"] }
    }
```

A Secret rather than a ConfigMap because the config usually holds MQTT
credentials and `apiKey`. Set `webSocket.trustedProxies` (and
`userManagement.trustedProxies` when accounts are on) to the addresses your
ingress controller connects from, so per-client limits see the real client
address.

### Ingestor

```yaml
apiVersion: apps/v1
kind: Deployment
metadata:
  name: corescope-ingestor
  namespace: corescope
spec:
  replicas: 1                # the only writer: never more than one
  strategy:
    type: Recreate           # no overlap during upgrades
  selector:
    matchLabels: { app: corescope-ingestor }
  template:
    metadata:
      labels: { app: corescope-ingestor }
    spec:
      securityContext:
        runAsNonRoot: true
        seccompProfile: { type: RuntimeDefault }
      containers:
        - name: ingestor
          image: registry.example.org/corescope:<tag>
          command: ["/app/corescope-ingestor"]
          args: ["-config", "/app/config/config.json"]
          env:
            - name: CORESCOPE_POSTGRES_DSN
              valueFrom:
                secretKeyRef: { name: corescope-db-app, key: uri }
            - name: GOMEMLIMIT
              value: "200MiB"
          resources:
            requests: { cpu: 50m, memory: 128Mi }
            limits: { memory: 256Mi }
          securityContext:
            readOnlyRootFilesystem: true
            allowPrivilegeEscalation: false
            capabilities: { drop: ["ALL"] }
          volumeMounts:
            - { name: config, mountPath: /app/config, readOnly: true }
      volumes:
        - name: config
          secret: { secretName: corescope-config }
```

`command` replaces the image's entrypoint (the server). The ingestor has no
HTTP port and needs no probes: it exits on a fatal error and Kubernetes
restarts it.

### Server

```yaml
apiVersion: apps/v1
kind: Deployment
metadata:
  name: corescope-server
  namespace: corescope
spec:
  replicas: 2
  selector:
    matchLabels: { app: corescope-server }
  template:
    metadata:
      labels: { app: corescope-server }
    spec:
      securityContext:
        runAsNonRoot: true
        seccompProfile: { type: RuntimeDefault }
      containers:
        - name: server
          image: registry.example.org/corescope:<tag>
          # default: /app/corescope-server -config-dir /app/config -public /app/public -port 3000
          env:
            - name: CORESCOPE_POSTGRES_DSN
              valueFrom:
                secretKeyRef: { name: corescope-db-app, key: uri }
            - name: GOMEMLIMIT
              value: "768MiB"
          ports:
            - { name: http, containerPort: 3000 }
          startupProbe:          # the listener binds once the first chunk of the store has loaded
            httpGet: { path: /api/config/theme, port: http }
            periodSeconds: 5
            failureThreshold: 60
          readinessProbe:        # 503 until the store has loaded
            httpGet: { path: /api/healthz, port: http }
            periodSeconds: 10
          livenessProbe:
            httpGet: { path: /api/config/theme, port: http }
            periodSeconds: 30
            failureThreshold: 3
          resources:
            requests: { cpu: 100m, memory: 512Mi }
            limits: { memory: 1Gi }
          securityContext:
            readOnlyRootFilesystem: true
            allowPrivilegeEscalation: false
            capabilities: { drop: ["ALL"] }
          volumeMounts:
            - { name: config, mountPath: /app/config, readOnly: true }
      volumes:
        - name: config
          secret: { secretName: corescope-config }
---
apiVersion: v1
kind: Service
metadata:
  name: corescope-server
  namespace: corescope
spec:
  selector: { app: corescope-server }
  ports:
    - { name: http, port: 80, targetPort: http }
---
apiVersion: networking.k8s.io/v1
kind: Ingress
metadata:
  name: corescope
  namespace: corescope
spec:
  tls:
    - hosts: [corescope.example.org]
      secretName: corescope-tls
  rules:
    - host: corescope.example.org
      http:
        paths:
          - path: /
            pathType: Prefix
            backend:
              service:
                name: corescope-server
                port: { name: http }
```

Size the server's memory limit for its packet store (see
[High memory usage](#high-memory-usage)) and keep `GOMEMLIMIT` below it.
The WebSocket endpoint is `/ws`; most ingress controllers pass the upgrade
through as is, but raise the proxy read timeout if connections drop after a
minute (ingress-nginx: `nginx.ingress.kubernetes.io/proxy-read-timeout:
"3600"`).

A custom `theme.json` is read from the server's working directory (`/app`
in the image); mount it there with `subPath` if you use one (see
[CUSTOMIZATION.md](CUSTOMIZATION.md)).

### Upgrades

Roll the ingestor first: it migrates the schema at startup. A server that
starts against a schema that is not ready exits and is restarted until the
migration is done.

---

## MQTT

CoreScope receives MeshCore packets over MQTT, published by observers
running [meshcoretomqtt](https://github.com/Cisien/meshcoretomqtt) or
similar. Bring your own broker; the ingestor connects to every entry in
`mqttSources`:

```json
{
  "mqttSources": [
    {
      "name": "local",
      "broker": "mqtt://mqtt.example.org:1883",
      "topics": ["meshcore/#"]
    },
    {
      "name": "remote",
      "broker": "mqtts://remote-broker.example.org:8883",
      "username": "reader",
      "password": "secret",
      "topics": ["meshcore/+/+/packets"],
      "iataFilter": ["SJC", "SFO"]
    }
  ]
}
```

`MQTT_BROKER` (and `MQTT_TOPIC`, default `meshcore/#`) replace the list
with a single broker. With no source configured at all the ingestor tries
`mqtt://localhost:1883`, which inside a pod is almost never what you want.

Observers publish to `meshcore/<IATA>/<observer public key>/packets`; the
IATA code is the observer's region.

---

## TLS / HTTPS

The server speaks plain HTTP on port 3000. Terminate TLS in front of it: a
Kubernetes Ingress (for example with cert-manager), or any reverse proxy.
Outside Kubernetes, an nginx example:

```nginx
server {
    listen 443 ssl;
    server_name corescope.example.org;

    ssl_certificate /etc/ssl/certs/corescope.pem;
    ssl_certificate_key /etc/ssl/private/corescope.key;

    location / {
        proxy_pass http://127.0.0.1:3000;
        proxy_http_version 1.1;
        proxy_set_header Upgrade $http_upgrade;
        proxy_set_header Connection "upgrade";
        proxy_set_header Host $host;
        proxy_set_header X-Real-IP $remote_addr;
        proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;
        proxy_read_timeout 3600s;
    }
}
```

The `Upgrade` and `Connection` headers are required for the WebSocket.

The `X-Forwarded-For` line matters for the per-client limits on
`/api/elevation/profile`, `/api/clutter/profile` and `/api/planner/*`. Without it stock nginx passes
the visitor's own header through untouched, and the entry CoreScope trusts is
chosen by the visitor. `$proxy_add_x_forwarded_for` appends the real peer
address.

Those limits apply only when CoreScope can tell clients apart. A reverse proxy
on a loopback or private address that is not listed in
`webSocket.trustedProxies` (the shipped default) makes every visitor look like
one client, so the per-client limits are skipped and one warning is logged;
the server-wide terrain download and planner job budgets still apply. List the
proxy's address to turn them on.

A proxy listed in `webSocket.trustedProxies` MUST append to `X-Forwarded-For`
(never replace it with a client-supplied value). If you list a CDN's ranges,
anyone who can send requests from inside those ranges (for example CDN
workers) can choose the hop CoreScope uses. Traefik appends to
`X-Forwarded-For` by default for trusted entrypoints; check yours.

---

## Moving an upstream SQLite deployment to Postgres

Upstream CoreScope stores everything in SQLite files (`meshcore.db`, and
`users.db` when accounts are on). `corescope-topostgres`, in the image,
copies both into an empty Postgres database once:

```
corescope-topostgres -sqlite /data/meshcore.db [-postgres <dsn>] [-users /data/users.db|none]
```

- `-postgres` defaults to `$CORESCOPE_POSTGRES_DSN`.
- `-users` defaults to the `users.db` beside the `-sqlite` file, if there is
  one; `none` skips the accounts. They go into the `users` schema.
- The SQLite files are opened read-only.

It refuses to start, naming the reason, if the SQLite file is not at the
schema it expects (a missing table or column), has foreign-key violations
or unfinished background migrations, or if the Postgres database is not
`C`-collated or already holds rows. It then creates the schema, copies
every table (IDs included), compares each table's row count on both sides
and runs `ANALYZE`. The hop index (`observation_hops`) is not copied: with
`retention.hopIndexDays` set, the ingestor rebuilds it. A database of about
260,000 rows copies in under a minute. If a copy fails part-way, drop and
recreate the target database before running it again.

Steps:

1. Run a recent upstream build (the upstream version this fork follows, or
   newer) on the SQLite file until its ingestor has finished its background
   migrations, then stop the server and the ingestor.
2. Back up the SQLite files.
3. Create the Postgres database ([above](#database); CloudNativePG: a
   `Cluster` with `bootstrap.initdb`).
4. Run `corescope-topostgres` against the stopped files. In Kubernetes, a
   one-off pod that mounts the old data volume read-only:

   ```yaml
   apiVersion: v1
   kind: Pod
   metadata:
     name: corescope-topostgres
     namespace: corescope
   spec:
     restartPolicy: Never
     securityContext:
       runAsNonRoot: true
     containers:
       - name: topostgres
         image: registry.example.org/corescope:<tag>
         command: ["/app/corescope-topostgres", "-sqlite", "/data/meshcore.db"]
         env:
           - name: CORESCOPE_POSTGRES_DSN
             valueFrom:
               secretKeyRef: { name: corescope-db-app, key: uri }
         volumeMounts:
           - { name: data, mountPath: /data, readOnly: true }
     volumes:
       - name: data
         persistentVolumeClaim: { claimName: corescope-data, readOnly: true }
   ```

   The files must be readable by user 65532. `kubectl logs
   corescope-topostgres` shows each step's row count; the last line is
   `done: /data/meshcore.db copied`.
5. Start the ingestor and the server on Postgres. Keep the SQLite files as
   the way back until the new deployment has run for a while.

An upstream config.json works as is: keys that only applied to SQLite
(`dbPath`, the vacuum settings, `userManagement.dbPath`) are ignored. Add
the connection string (`CORESCOPE_POSTGRES_DSN`) and drop them at leisure.

---

## API Documentation

CoreScope generates an OpenAPI 3.0 specification from its route definitions.

| URL | Description |
|-----|-------------|
| `/api/spec` | OpenAPI 3.0 JSON |
| `/api/docs` | Swagger UI for browsing and trying the endpoints |

```bash
curl https://corescope.example.org/api/spec | jq .
```

The spec includes request parameters, response schemas and example values;
import it into Postman, Insomnia or any OpenAPI tool. The hand-written
reference is [api-spec.md](api-spec.md).

---

## Behind a CDN (Cloudflare, Fastly)

If you front CoreScope with a CDN (Cloudflare, Fastly, Akamai or
similar), you **must** configure the CDN to bypass cache for `/api/*`.
The server emits `Cache-Control: no-store` on every API response
(see #1551), but Cloudflare's zone-level Cache Rules and legacy Page
Rules can override origin headers. When that happens, observers, packets,
stats and other API responses get cached at the edge for minutes to hours,
producing observer-flap, stale dashboards and inconsistent state across
viewers.

### 1. Verify whether your CDN is caching `/api/*`

From **outside** the CDN (a different network than your origin), run:

```sh
curl -sI 'https://<your-domain>/api/observers' | grep -iE 'cf-cache|age|cache-control'
```

Healthy output (cache is bypassed):

```
cache-control: no-store
cf-cache-status: BYPASS
age: 0
```

Unhealthy output (CDN is caching despite `no-store`):

```
cache-control: no-store
cf-cache-status: HIT
age: 4732
```

`HIT` or `age > 0` means an intermediary is serving cached JSON. Fix it
before relying on the dashboard.

You can also run the bundled helper, which exits non-zero with a precise
diagnostic when caching is detected:

```sh
scripts/check-cdn-bypass.sh https://<your-domain>
```

### 2. Cloudflare: add a Cache Rule (recommended)

Cloudflare Dashboard → your zone → **Caching → Cache Rules → Create rule**:

- **When incoming requests match:** Field = `URI Path`, Operator = `starts with`, Value = `/api/`
- **Then:** Cache eligibility → **Bypass cache**

Save and deploy. Re-run the curl above; you should now see
`cf-cache-status: BYPASS`.

Legacy Page Rules equivalent (if your zone has no Cache Rules):

- URL pattern: `*your-domain*/api/*`
- Setting: **Cache Level → Bypass**

### 3. Fastly / other CDNs

Apply the equivalent bypass-cache rule for the `/api/` path prefix.
The key invariant is: any response from `/api/*` must reach the
browser uncached (no shared-cache HIT, no positive `Age` header).

### 4. Re-verify

After applying the rule, run step 1's curl from outside the CDN again
and confirm `cf-cache-status: BYPASS` (or absence of HIT) and `age: 0`.

### 5. Watch the server log

The server logs a one-shot warning at the first request bearing a
CDN-specific header (`CF-Connecting-IP`, `CF-Ray`, `Fastly-Client-IP`,
or `True-Client-IP`):

```
[security] WARNING: detected request via CDN (CF-Ray header present).
Ensure /api/* is bypassed in your CDN config — see docs/deployment-behind-cdn.md.
Cached API responses cause observer-flap and incorrect dashboards.
```

(The file the message names is this section.) Generic reverse-proxy headers
(`X-Forwarded-For`, `X-Real-IP`) are deliberately not used as the signal:
every reverse proxy and ingress sets them, so they would produce false
positives on every proxied install.

This is informational: the request is not blocked. Treat it as a
prompt to run the verification curl above. The warning logs at most
once per process start, regardless of how many CDN-fronted requests
arrive.

### Why this can't be fixed server-side

CDN cache policy is operator-controlled. The application emits the
most conservative cache header it can (`Cache-Control: no-store`),
but Cloudflare Cache Rules / Page Rules have higher precedence than
origin headers in many zone configurations. The only durable fix is
the operator-side bypass rule.

---

## Monitoring & Health Checks

| Endpoint | Use |
|----------|-----|
| `/api/healthz` | Readiness: 503 `{"ready": false, "reason": "loading"}` while the store loads, then 200 with load counts |
| `/api/config/theme` | Cheap liveness check |
| `/api/stats` | Packet, node and observer counts, version and commit |
| `/api/perf` | Store size and memory (`packetStore.trackedMB` against `maxMB`), database statistics, request timings |
| `/api/perf/write-sources` | The ingestor's counters (from the `ingestor_stats` table) |

```bash
curl -f https://corescope.example.org/api/stats
```

```json
{
  "totalPackets": 56234,
  "totalNodes": 142,
  "totalObservers": 12,
  "packetsLastHour": 830,
  "packetsLast24h": 19644,
  "engine": "go",
  "version": "v3.4.1"
}
```

(Abridged.) Logs go to stdout: `kubectl logs deploy/corescope-server`,
`kubectl logs deploy/corescope-ingestor`. Lines carry a component prefix
such as `[db]`, `[store]`, `[prune]`.

---

## Backup & Restore

All state is in the Postgres database: the analyzer tables, the handoff
tables and, with user management, the `users` schema. CoreScope has no
backup endpoint; back up the database.

- **CloudNativePG**: configure `spec.backup` (an object store) and a
  `ScheduledBackup`; restore by bootstrapping a new `Cluster` with
  `bootstrap.recovery`. See the CloudNativePG documentation.
- **Plain Postgres**:

  ```bash
  pg_dump -Fc "$CORESCOPE_POSTGRES_DSN" > corescope-$(date +%Y%m%d).dump
  # restore into an empty, C-collated database:
  pg_restore --no-owner -d "$TARGET_DSN" corescope-20261022.dump
  ```

Keep your config.json (and theme.json, if any) with your manifests.

---

## Troubleshooting

### A binary exits with "no database configured"

Neither `CORESCOPE_POSTGRES_DSN` nor `db.postgres` is set for that
container.

### A binary refuses the database's collation

The database was created with a locale collation such as `en_US.UTF-8`.
Create a new one with `LC_COLLATE 'C'` / `LC_CTYPE 'C'` (CloudNativePG:
`localeCollate: C`, `localeCType: C`) and move the data with `pg_dump` /
`pg_restore`.

### The server exits with "schema not ready" or "table 'transmissions' not found"

The ingestor has not created or migrated the tables yet. Start it (or run
`corescope-ingestor -init-db` once); the server's restarts then succeed.

### The dashboard is empty

Normal until packets arrive. Check the ingestor log for MQTT connection
errors, and that `mqttSources` points at a reachable broker with the right
topics and credentials (`mosquitto_sub -h <broker> -t 'meshcore/#'` from a
machine that can reach it shows whether anything is published).

### WebSocket disconnects / real-time updates stop

Make sure the proxy forwards the upgrade (see [TLS / HTTPS](#tls--https))
and that its read timeout is long (at least 300 s).

### High memory usage

The server's in-memory packet store grows with retained packets. Bound it:

```json
{
  "packetStore": {
    "retentionHours": 24,
    "maxMemoryMB": 512
  },
  "retention": {
    "nodeDays": 7,
    "packetDays": 30
  }
}
```

`packetStore.maxMemoryMB` sets a budget for stored packets, the decoded-packet cache and per-packet index entries. The startup loader estimates how many transmissions fit. A transmission heard by many observers can take more memory than that estimate allows. During live ingestion the store evicts oldest-first when it exceeds its budget. Leaving the value unset means no store budget. Compare `packetStore.trackedMB` with `maxMB` on `/api/perf`. See [Cold-start memory](#cold-start-memory) for measured process and cgroup peaks. `retention.*` (run by the ingestor) deletes old rows from the database itself.

### ARM

Images are built for `linux/arm64` as well as `linux/amd64`; 32-bit ARM is
not supported.
