APP_NAME := opensync
MODULE   := github.com/chenbin3625/OpenSync-fnOS
GO       ?= go
NPM      ?= npm

# Skip Go cache probes for targets that do not invoke Go.
NO_GO_TARGETS := help clean web web-install icons
ifneq ($(filter-out $(NO_GO_TARGETS),$(MAKECMDGOALS)),)
# Fall back GOCACHE / GOMODCACHE to a per-user /tmp directory when the default
# paths (e.g., an unmounted external volume) are not writable.
GO_FALLBACK_ROOT := /tmp/opensync-go-cache-$(shell id -u)
DEFAULT_GOCACHE    := $(shell $(GO) env GOCACHE)
DEFAULT_GOMODCACHE := $(shell $(GO) env GOMODCACHE)

GOCACHE_WRITABLE    := $(shell d="$(DEFAULT_GOCACHE)"; if [ -n "$$d" ] && mkdir -p "$$d" 2>/dev/null && [ -w "$$d" ]; then echo yes; else echo no; fi)
GOMODCACHE_WRITABLE := $(shell d="$(DEFAULT_GOMODCACHE)"; if [ -n "$$d" ] && mkdir -p "$$d" 2>/dev/null && [ -w "$$d" ]; then echo yes; else echo no; fi)

ifeq ($(GOCACHE_WRITABLE),no)
export GOCACHE := $(GO_FALLBACK_ROOT)/build-cache
_MKDIR_GOCACHE := $(shell mkdir -p "$(GO_FALLBACK_ROOT)/build-cache")
endif

ifeq ($(GOMODCACHE_WRITABLE),no)
export GOMODCACHE := $(GO_FALLBACK_ROOT)/mod
_MKDIR_GOMODCACHE := $(shell mkdir -p "$(GO_FALLBACK_ROOT)/mod")
endif
endif

VERSION    ?= $(shell if [ -f VERSION ]; then tr -d '[:space:]' < VERSION; else v=$$(git describe --tags --exact-match 2>/dev/null || git describe --tags --abbrev=0 2>/dev/null || true); if [ -n "$$v" ]; then printf '%s\n' "$$v" | sed 's/^v//'; else echo "0.1.0-dev"; fi; fi)
FPK_VERSION ?= $(patsubst %-dev,%,$(VERSION))
COMMIT     ?= $(shell git rev-parse --short HEAD 2>/dev/null || echo "local")
BUILD_TIME ?= $(shell date -u +%Y-%m-%dT%H:%M:%SZ)

LDFLAGS_META    = -X $(MODULE)/internal/config.Version=$(VERSION) \
                  -X $(MODULE)/internal/config.Commit=$(COMMIT) \
                  -X $(MODULE)/internal/config.BuildTime=$(BUILD_TIME)
RELEASE_LDFLAGS = -s -w $(LDFLAGS_META)

BIN_DIR      := bin
DIST_DIR     := dist
STRESS_SEEDS ?= 10000

.PHONY: help web-install web check-web build dev test stress-10k bench-100k bench-e2e bench-e2e-smoke bench-e2e-full build-linux-amd64 build-linux-arm64 fpk-stage icons clean

help:
	@echo "opensync build targets:"
	@echo "  make web-install        Install frontend dependencies in web/"
	@echo "  make web                Build React + Semi Design UI into internal/webui/dist"
	@echo "  make build              Build native local binary ($(BIN_DIR)/$(APP_NAME))"
	@echo "  make dev                Run Go backend locally in --dev mode (127.0.0.1:8080)"
	@echo "  make test               Run Go unit tests with race detector"
	@echo "  make stress-10k         Run 10,000-seed randomized bidirectional sync model stress test"
	@echo "  make bench-100k         Run 100K-file scale & memory benchmark (store + engine)"
	@echo "  make bench-e2e          Run end-to-end benchmark at CI scale, 3 runs (stability check)"
	@echo "  make bench-e2e-smoke    Run end-to-end benchmark at smoke scale (fast sanity run)"
	@echo "  make bench-e2e-full     Run end-to-end benchmark at full scale (5 GiB / 100 MiB / 10K files)"
	@echo "  make build-linux-amd64  Cross-compile static linux/amd64 binary"
	@echo "  make build-linux-arm64  Cross-compile static linux/arm64 binary"
	@echo "  make fpk-stage          Cross-compile both arches & stage dist/fpk-{x86,arm}"
	@echo "  make icons              Regenerate fpk PNG icons"
	@echo "  make clean              Remove build, dist, and temporary packaging outputs"

web-install:
	cd web && if [ -f package-lock.json ]; then $(NPM) ci; else $(NPM) install; fi

web:
	cd web && $(NPM) run build

check-web:
	@test -f internal/webui/dist/index.html || { echo "Error: internal/webui/dist/index.html is missing; run 'make web' first." >&2; exit 1; }

build: check-web
	@mkdir -p $(BIN_DIR)
	$(GO) build -trimpath -ldflags "$(LDFLAGS_META)" -o $(BIN_DIR)/$(APP_NAME) ./cmd/opensync

dev: check-web
	$(GO) run -ldflags "$(LDFLAGS_META)" ./cmd/opensync --dev --listen 127.0.0.1:8080

test:
	$(GO) test -race ./...

stress-10k:
	OPENSYNC_STRESS_SEEDS=$(STRESS_SEEDS) $(GO) test -v -timeout=15m -run TestStressBidirectionalModel ./internal/engine/...

bench-100k:
	OPENSYNC_PERF_100K=1 $(GO) test -v -timeout=10m -run TestScale100K ./internal/store/... ./internal/engine/...

# End-to-end benchmark: in-process WebDAV server, real SQLite store and sync
# executor. Excluded from `go test ./...` by the e2e_bench build tag.
bench-e2e:
	$(GO) run -tags e2e_bench ./cmd/perfbench --scale=ci --runs=3 --label=$$(git describe --tags --always 2>/dev/null || echo dev) --out=perf-report.json

bench-e2e-smoke:
	$(GO) run -tags e2e_bench ./cmd/perfbench --scale=smoke --runs=1 --out=perf-report-smoke.json

bench-e2e-full:
	$(GO) run -tags e2e_bench ./cmd/perfbench --scale=full --runs=1 --label=$$(git describe --tags --always 2>/dev/null || echo dev) --out=perf-report-full.json

build-linux-amd64: check-web
	@mkdir -p $(DIST_DIR)/bin/linux-amd64
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 $(GO) build \
		-trimpath \
		-ldflags "$(RELEASE_LDFLAGS)" \
		-o $(DIST_DIR)/bin/linux-amd64/$(APP_NAME) \
		./cmd/opensync

build-linux-arm64: check-web
	@mkdir -p $(DIST_DIR)/bin/linux-arm64
	CGO_ENABLED=0 GOOS=linux GOARCH=arm64 $(GO) build \
		-trimpath \
		-ldflags "$(RELEASE_LDFLAGS)" \
		-o $(DIST_DIR)/bin/linux-arm64/$(APP_NAME) \
		./cmd/opensync

fpk-stage: build-linux-amd64 build-linux-arm64
	./scripts/stage-fpk.sh x86 $(DIST_DIR)/bin/linux-amd64/$(APP_NAME) "$(FPK_VERSION)" $(DIST_DIR)/fpk-x86
	./scripts/stage-fpk.sh arm $(DIST_DIR)/bin/linux-arm64/$(APP_NAME) "$(FPK_VERSION)" $(DIST_DIR)/fpk-arm

icons:
	python3 scripts/generate-icons.py

clean:
	rm -rf $(BIN_DIR)/$(APP_NAME) $(DIST_DIR) build *.fpk coverage.out perf-report*.json
