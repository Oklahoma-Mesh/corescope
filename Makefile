# corescope build entry point.
#
# This repo is several Go modules wired with `replace ../../internal/*` and no
# go.work, so every recipe changes into its module. Every binary is pure Go
# (Postgres through pgx), so builds and cross-builds need only the Go toolchain
# and the results are static.
#
# Quick reference:
#   make build                    # all binaries for the host
#   make build-server             # just one
#   make crossbuild               # linux/amd64 + linux/arm64 into dist/
#   make test / vet / fmt-check   # across all modules (tests need CORESCOPE_TEST_PG_DSN)
#   make docker-build             # multi-arch image via buildx
#   make web API_BASE=… AUTH=…    # the UI alone, for a static host, into dist/web

GO                ?= $(shell command -v go)
GIT_COMMIT        ?= $(shell git rev-parse --short=7 HEAD 2>/dev/null || echo unknown)
# Same shape as CI (.forgejo/workflows/build.yml): the upstream point the fork is built on, then the fork commit.
GIT_VERSION       ?= $(shell tr -d '[:space:]' < UPSTREAM_VERSION 2>/dev/null || echo unknown)-fork.$(GIT_COMMIT)
BUILD_TIME        ?= $(shell date -u +%Y-%m-%dT%H:%M:%SZ)

GOENV_GOOS        := $(shell $(GO) env GOOS)
GOENV_GOARCH      := $(shell $(GO) env GOARCH)
GOOS              ?= $(GOENV_GOOS)
GOARCH            ?= $(GOENV_GOARCH)

# Exported: a bare make variable never reaches the go toolchain.
export CGO_ENABLED ?= 0

GO_BUILD_FLAGS    ?= -trimpath
GO_LDFLAGS_OPTIMS ?= -s -w

CMDS              := server ingestor decrypt topostgres
DIST              := dist

# Per-binary version stamping. Only server and decrypt read build metadata.
LDFLAGS_server     := -X main.Version=$(GIT_VERSION) -X main.Commit=$(GIT_COMMIT) -X main.BuildTime=$(BUILD_TIME)
LDFLAGS_ingestor   :=
LDFLAGS_decrypt    := -X main.version=$(GIT_VERSION)
LDFLAGS_topostgres :=

CROSS_PLATFORMS   := linux/amd64 linux/arm64

DOCKER_IMAGE      ?= corescope
DOCKER_TAG        ?= $(GIT_VERSION)
DOCKER_PLATFORMS  ?= linux/amd64,linux/arm64

.PHONY: all build crossbuild test vet fmt-check tidy clean web docker-build docker-push help

all: build

help:
	@echo "targets: build crossbuild test vet fmt-check tidy clean web docker-build docker-push"
	@echo "         build-{$(shell echo $(CMDS) | tr ' ' ',')}"

# -- builds --------------------------------------------------------------------

build: $(addprefix build-,$(CMDS))

build-%:
	@mkdir -p $(DIST)
	cd cmd/$* && GOOS=$(GOOS) GOARCH=$(GOARCH) $(GO) build $(GO_BUILD_FLAGS) \
		-ldflags "$(GO_LDFLAGS_OPTIMS) $(LDFLAGS_$*)" \
		-o ../../$(DIST)/corescope-$* .

crossbuild: $(foreach p,$(CROSS_PLATFORMS),$(foreach c,$(CMDS),crossbuild-$(c)-$(subst /,-,$(p))))

define CROSSBUILD_RULE
.PHONY: crossbuild-$(1)-$(2)-$(3)
crossbuild-$(1)-$(2)-$(3):
	@mkdir -p $$(DIST)
	cd cmd/$(1) && GOOS=$(2) GOARCH=$(3) $$(GO) build $$(GO_BUILD_FLAGS) \
		-ldflags '$$(GO_LDFLAGS_OPTIMS) $$(LDFLAGS_$(1))' \
		-o ../../$$(DIST)/corescope-$(1)-$(2)-$(3) .
endef

$(foreach c,$(CMDS),\
  $(eval $(call CROSSBUILD_RULE,$(c),linux,amd64))\
  $(eval $(call CROSSBUILD_RULE,$(c),linux,arm64)))

# -- checks --------------------------------------------------------------------

test:
	bash scripts/allmod.sh test ./...

vet:
	bash scripts/allmod.sh vet ./...

fmt-check:
	@unformatted=$$(gofmt -l $$(git ls-files '*.go')); \
	if [ -n "$$unformatted" ]; then echo "gofmt required on:"; echo "$$unformatted"; exit 1; fi; \
	echo "gofmt: clean"

tidy:
	bash scripts/allmod.sh mod tidy

clean:
	rm -rf $(DIST)

# -- static frontend ------------------------------------------------------------
#
# web packages public/ into dist/web for a static host or a CDN. It reads
# API_BASE, AUTH, CHANNEL, CLASSIC_URL and COMMIT; see scripts/static/build.sh.
# The Go binaries share dist/, which is why the UI gets a folder of its own.
web:
	bash scripts/static/build.sh


# -- docker --------------------------------------------------------------------

docker-build:
	docker buildx build . \
		--platform=$(DOCKER_PLATFORMS) \
		--build-arg=APP_VERSION=$(GIT_VERSION) \
		--build-arg=GIT_COMMIT=$(GIT_COMMIT) \
		--build-arg=BUILD_TIME=$(BUILD_TIME) \
		-t $(DOCKER_IMAGE):$(DOCKER_TAG)

docker-push: DOCKER_PUSH_FLAG := --push
docker-push:
	docker buildx build . \
		--platform=$(DOCKER_PLATFORMS) \
		--build-arg=APP_VERSION=$(GIT_VERSION) \
		--build-arg=GIT_COMMIT=$(GIT_COMMIT) \
		--build-arg=BUILD_TIME=$(BUILD_TIME) \
		-t $(DOCKER_IMAGE):$(DOCKER_TAG) $(DOCKER_PUSH_FLAG)
