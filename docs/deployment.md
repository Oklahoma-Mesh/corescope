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

---

## The image

Built from the repository's `Dockerfile` (`make docker-build`, or the
Forgejo workflow `.forgejo/workflows/build.yml`, which builds on every pull
request and pushes on `main`). It is `distroless/static`: no shell, no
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
| `CORESCOPE_SHORTLINKS_API_KEY`, `CORESCOPE_SHORTLINKS_BASE_URL` | server | Kutt API key and this site's public address for [short links](#short-links) (win over `shortLinks.apiKey` and `shortLinks.baseUrl`) |
| `ENABLE_PPROF`, `PPROF_PORT` | server, ingestor | Go profiler endpoint |

### Map tile providers

Tile providers are enabled and configured under `map.tiles` in config.json.
You can provide your own API credentials to activate external tile
services; once configured on the server, users pick their provider in the
Customizer and the choice is remembered.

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
`/api/elevation/profile` and `/api/planner/*`. Without it stock nginx passes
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

`packetStore.maxMemoryMB` bounds the store **and the caches that belong to
it**: the decoded-packet cache and per-packet index entries, not just the
stored rows. It is enforced in two places: the startup load stops at the
budget, and the store evicts oldest-first when it exceeds it. Leaving it
unset means no limit. Actual usage is on `/api/perf` as
`packetStore.trackedMB`, next to `maxMB`. `retention.*` (run by the
ingestor) deletes old rows from the database itself.

### ARM

Images are built for `linux/arm64` as well as `linux/amd64`; 32-bit ARM is
not supported.
