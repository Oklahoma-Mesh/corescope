# corescope-decrypt

Standalone CLI tool to decrypt and export MeshCore hashtag channel messages from a CoreScope Postgres database.

## Why

MeshCore hashtag channels use symmetric encryption where the key is derived deterministically from the channel name. The CoreScope ingestor stores **all** `GRP_TXT` packets in the database, including those it cannot decrypt at ingest time.

This tool enables:

- **Retroactive decryption** — decrypt historical messages for any channel whose name you learn after the fact
- **Forensics & analysis** — export channel traffic for offline review
- **Bulk export** — dump an entire channel's history as JSON, HTML, or plain text

## Installation

### From the container image

The binary is included in the CoreScope image at `/app/corescope-decrypt`. The image has no
shell, so run it as its own command, with the same `CORESCOPE_POSTGRES_DSN` the server uses.
In Kubernetes, for example (with the DSN from the Secret CloudNativePG generates, `<cluster>-app`, key `uri`):

```bash
kubectl run corescope-decrypt --rm -i --restart=Never \
  --image=<your-corescope-image> \
  --overrides='{"spec":{"containers":[{"name":"corescope-decrypt","image":"<your-corescope-image>",
    "command":["/app/corescope-decrypt","--channel","#wardriving"],
    "env":[{"name":"CORESCOPE_POSTGRES_DSN","valueFrom":{"secretKeyRef":{"name":"<cluster>-app","key":"uri"}}}]}]}}'
```

### Build from source

```bash
make build-decrypt    # writes dist/corescope-decrypt
```

The binary is pure Go and statically linked — no dependencies, runs on any Linux
(`make crossbuild` builds linux/amd64 and linux/arm64).

## Usage

```
corescope-decrypt --channel NAME --postgres DSN [--format FORMAT] [--output FILE]
```

`--postgres` defaults to `$CORESCOPE_POSTGRES_DSN`, so inside the CoreScope container, which
has it set, `--channel` is enough. The session is read-only.

Run `corescope-decrypt --help` for full flag documentation.

### JSON output (default)

Machine-readable, includes all metadata (observers, path hops, raw hex):

```bash
corescope-decrypt --channel "#wardriving"
```

```json
[
  {
    "hash": "a1b2c3...",
    "timestamp": "2026-04-12T17:19:09Z",
    "sender": "XMD Tag 1",
    "message": "@[MapperBot] 37.76985, -122.40525 [0.3w]",
    "channel": "#wardriving",
    "raw_hex": "150206...",
    "path": ["A3", "B0"],
    "observers": [
      {"name": "Observer1", "snr": 9.5, "rssi": -56, "timestamp": "2026-04-12T17:19:10Z"}
    ]
  }
]
```

### HTML output

Self-contained interactive viewer — search, sortable columns, expandable detail rows:

```bash
corescope-decrypt --channel "#wardriving" --format html --output wardriving.html
open wardriving.html
```

No external dependencies. The JSON data is embedded directly in the HTML file.

### IRC / log output

Plain-text, one line per message — ideal for `grep`, `awk`, and piping:

```bash
corescope-decrypt --channel "#wardriving" --format irc
```

```
[2026-04-12 17:19:09] <XMD Tag 1> @[MapperBot] 37.76985, -122.40525 [0.3w]
[2026-04-12 17:20:25] <XMD Tag 1> @[MapperBot] 37.78075, -122.39774 [0.3w]
[2026-04-12 17:25:30] <mk 🤠> @[MapperBot] 35.32444, -120.62077
```

```bash
# Find all messages from a specific sender
corescope-decrypt --channel "#wardriving" --format irc | grep "KE6QR"
```

## How channel encryption works

MeshCore hashtag channels derive their encryption key from the channel name:

1. **Key derivation**: `AES-128 key = SHA-256("#channelname")[:16]` (first 16 bytes)
2. **Channel hash**: `SHA-256(key)[0]` — 1-byte identifier in the packet header, used for fast filtering
3. **Encryption**: AES-128-ECB
4. **MAC**: HMAC-SHA256 with a 32-byte secret (key + 16 zero bytes), truncated to 2 bytes
5. **Plaintext format**: `timestamp(4 LE) + flags(1) + "sender: message\0"`

See the firmware source at `firmware/src/helpers/BaseChatMesh.cpp` for the canonical implementation.

## Testing

```bash
cd cmd/decrypt
CORESCOPE_TEST_PG_DSN=postgres://... go test ./...

# Manual test against a database built from the E2E fixture (scripts/e2e-db.sh):
go run . --channel "#wardriving" --postgres "$DSN" --format irc
```

The shared crypto library also has independent tests:

```bash
cd internal/channel
go test -v ./...
```

## Limitations

- **Hashtag channels only.** Only channels where the key is derived from `SHA-256("#name")` are supported. Custom PSK channels require the raw key (not implemented).
- **No DM decryption.** Direct messages (`TXT_MSG`) use per-peer asymmetric encryption and cannot be decrypted by this tool.
- **Read-only.** The tool opens the database read-only (a read-only Postgres session) and never modifies it.
- **Timestamps are UTC.** The sender's embedded timestamp is used when available, displayed in UTC.
