# syntax=docker/dockerfile:1
# Build stage always runs natively on the builder's arch ($BUILDPLATFORM) and
# cross-compiles to $TARGETOS/$TARGETARCH. No QEMU for compilation.
#
# Every binary is pure Go (Postgres through pgx, no cgo since M5), so the Go
# toolchain cross-compiles alone and the results are static.
#
# BUILDPLATFORM is set automatically by BuildKit (the default builder since
# Docker 23, and what buildx uses) to the machine doing the build. Declare it
# without a default: a default here overrides BuildKit's value, so a native
# build on an arm64 host (a Raspberry Pi, Apple silicon) pulled the amd64 Go
# image and failed with "exec format error" at the first RUN.
ARG BUILDPLATFORM
FROM --platform=$BUILDPLATFORM golang:1.27-alpine AS builder

ARG APP_VERSION=unknown
ARG GIT_COMMIT=unknown
ARG BUILD_TIME=unknown
# Provided by buildx for multi-arch builds
ARG TARGETOS
ARG TARGETARCH

ENV CGO_ENABLED=0

# Build server
WORKDIR /build/server
COPY cmd/server/go.mod cmd/server/go.sum ./
COPY internal/channel/ ../../internal/channel/
COPY internal/dbconfig/ ../../internal/dbconfig/
COPY internal/dbschema/ ../../internal/dbschema/
COPY internal/geofilter/ ../../internal/geofilter/
COPY internal/lora/ ../../internal/lora/
COPY internal/mailer/ ../../internal/mailer/
COPY internal/packetpath/ ../../internal/packetpath/
COPY internal/perfio/ ../../internal/perfio/
COPY internal/pgconn/ ../../internal/pgconn/
COPY internal/sigvalidate/ ../../internal/sigvalidate/
COPY internal/store/ ../../internal/store/
COPY internal/users/ ../../internal/users/
RUN --mount=type=cache,target=/root/.cache/go-build \
    --mount=type=cache,target=/go/pkg/mod \
    go mod download
COPY cmd/server/ ./
RUN --mount=type=cache,target=/root/.cache/go-build \
    --mount=type=cache,target=/go/pkg/mod \
    GOOS=${TARGETOS} GOARCH=${TARGETARCH} \
    go build -trimpath -ldflags "-s -w -X main.Version=${APP_VERSION} -X main.Commit=${GIT_COMMIT} -X main.BuildTime=${BUILD_TIME}" -o /corescope-server .

# Build ingestor
WORKDIR /build/ingestor
COPY cmd/ingestor/go.mod cmd/ingestor/go.sum ./
COPY internal/channel/ ../../internal/channel/
COPY internal/dbconfig/ ../../internal/dbconfig/
COPY internal/dbschema/ ../../internal/dbschema/
COPY internal/geofilter/ ../../internal/geofilter/
COPY internal/packetpath/ ../../internal/packetpath/
COPY internal/perfio/ ../../internal/perfio/
COPY internal/lora/ ../../internal/lora/
COPY internal/pgconn/ ../../internal/pgconn/
COPY internal/sigvalidate/ ../../internal/sigvalidate/
COPY internal/store/ ../../internal/store/
RUN --mount=type=cache,target=/root/.cache/go-build \
    --mount=type=cache,target=/go/pkg/mod \
    go mod download
COPY cmd/ingestor/ ./
RUN --mount=type=cache,target=/root/.cache/go-build \
    --mount=type=cache,target=/go/pkg/mod \
    GOOS=${TARGETOS} GOARCH=${TARGETARCH} \
    go build -trimpath -ldflags "-s -w" -o /corescope-ingestor .

# Build decrypt CLI
WORKDIR /build/decrypt
COPY cmd/decrypt/go.mod cmd/decrypt/go.sum ./
COPY internal/channel/ ../../internal/channel/
COPY internal/pgconn/ ../../internal/pgconn/
RUN --mount=type=cache,target=/root/.cache/go-build \
    --mount=type=cache,target=/go/pkg/mod \
    go mod download
COPY cmd/decrypt/ ./
RUN --mount=type=cache,target=/root/.cache/go-build \
    --mount=type=cache,target=/go/pkg/mod \
    GOOS=${TARGETOS} GOARCH=${TARGETARCH} \
    go build -trimpath -ldflags "-s -w -X main.version=${APP_VERSION}" -o /corescope-decrypt .

# Build topostgres (copies a SQLite analyzer database into Postgres, once, for the cutover; pure Go)
WORKDIR /build/topostgres
COPY cmd/topostgres/go.mod cmd/topostgres/go.sum ./
COPY internal/dbconfig/ ../../internal/dbconfig/
COPY internal/pgconn/ ../../internal/pgconn/
COPY internal/store/ ../../internal/store/
COPY internal/users/ ../../internal/users/
RUN --mount=type=cache,target=/root/.cache/go-build \
    --mount=type=cache,target=/go/pkg/mod \
    go mod download
COPY cmd/topostgres/ ./
RUN --mount=type=cache,target=/root/.cache/go-build \
    --mount=type=cache,target=/go/pkg/mod \
    GOOS=${TARGETOS} GOARCH=${TARGETARCH} \
    go build -trimpath -ldflags "-s -w" -o /corescope-topostgres .

# Runtime image: the four static binaries and the frontend, nothing else.
# distroless/static brings CA certificates (MQTT over TLS, the mail API),
# time zone data and a nonroot account (65532), and no shell. The default
# command runs the server; the ingestor is the same image with
# `/app/corescope-ingestor -config /app/config/config.json` (one replica:
# it is the only writer, D7).
#
# Configuration is mounted at /app/config/config.json; the database comes
# from CORESCOPE_POSTGRES_DSN (or db.postgres in the config). Nothing in the
# container is written to, so the root filesystem can be read-only.
FROM gcr.io/distroless/static-debian12:nonroot

WORKDIR /app
COPY --from=builder /corescope-server /corescope-ingestor /corescope-decrypt /corescope-topostgres /app/
COPY public/ /app/public/
COPY channel-rainbow.json /app/
ENV CHANNEL_KEYS_PATH=/app/channel-rainbow.json

USER nonroot:nonroot
EXPOSE 3000
ENTRYPOINT ["/app/corescope-server"]
CMD ["-config-dir", "/app/config", "-public", "/app/public", "-port", "3000"]
