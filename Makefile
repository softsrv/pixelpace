APP_NAME         := app
BIN_DIR          := ./bin
MODULE           := github.com/softsrv/starter
# The one owner of the sqlc version: CI installs it via `make sqlc-install`,
# and sqlc-check refuses any other version (it is recorded in the headers of
# the generated files under internal/db).
SQLC_VERSION     := v1.31.1
# sha256 of each release tarball (GitHub's asset digests for $(SQLC_VERSION)),
# one per OS/arch. Bump them together with SQLC_VERSION.
SQLC_SHA256_linux_amd64  := 497ae4fcdfa64c5b0c311ffe4c2bd991e43991e82e5367792ed78bc2dca27354
SQLC_SHA256_linux_arm64  := b7cae247740d0c51a1e657479e5b2d21e6fef428f596682a01bc55bf4ab8a23d
SQLC_SHA256_darwin_amd64 := c5af76772e3785d21663a62697056b383f07629979b1bd25b93872e73dbd519b
SQLC_SHA256_darwin_arm64 := 21602158c99eb1f2bae197a66abfb1941d1e9e50b23125bb193349c6b1acc71e
SQLC_OS          ?= $(shell uname -s | tr '[:upper:]' '[:lower:]')
SQLC_ARCH        ?= $(shell uname -m | sed -e 's/x86_64/amd64/' -e 's/aarch64/arm64/')
SQLC_SHA256      ?= $(SQLC_SHA256_$(SQLC_OS)_$(SQLC_ARCH))
SQLC_DOWNLOAD_BASE ?= https://github.com/sqlc-dev/sqlc/releases/download/$(SQLC_VERSION)
SQLC_URL         ?= $(SQLC_DOWNLOAD_BASE)/sqlc_$(SQLC_VERSION:v%=%)_$(SQLC_OS)_$(SQLC_ARCH).tar.gz
# Where `make sqlc-install` puts sqlc: a repo-local dir (.local/ is gitignored),
# because `go install` links a 56MB binary that fails under a small file-size
# limit (ulimit -f). The sqlc targets run that binary when it exists, so they
# work without it on PATH (as in CI); otherwise they use `sqlc` on PATH.
SQLC_INSTALL_DIR ?= $(CURDIR)/.local/bin
SQLC              = $(if $(wildcard $(SQLC_INSTALL_DIR)/sqlc),$(SQLC_INSTALL_DIR)/sqlc,sqlc)

# Load .env if present (for local dev convenience)
-include .env
export
# Make-only: keep the bare `export` above from running `uname` for every recipe.
unexport SQLC_INSTALL_DIR SQLC SQLC_OS SQLC_ARCH SQLC_SHA256 SQLC_URL

.PHONY: dev dev-logs dev-stop air run build test test-integration test-integration-env fmt fmt-check lint \
        daisyui-install pixi-install tailwind tailwind-watch \
        migrate-up migrate-down migrate-create migrate-status \
        sqlc-install sqlc-generate sqlc-check \
        docker-build docker-run prod clean

## ── Development ─────────────────────────────────────────────────────────────

# The whole dev stack via compose.yaml: Postgres, Valkey, smtp4dev, a one-shot
# migrate, and the app running air with the source tree mounted at /src, so
# every change rebuilds the CSS and the binary and restarts the app. Detached;
# follow the app with `make dev-logs`, stop everything with `make dev-stop`
# or `docker compose down`.
dev:
	@test -f .env || { echo "no .env: copy .env.example to .env first" >&2; exit 1; }
	docker compose up -d --build

dev-logs:
	docker compose logs -f app

dev-stop:
	docker compose down

air:
	air

run:
	go run ./cmd/app

build:
	go build -ldflags="-s -w" -o $(BIN_DIR)/$(APP_NAME) ./cmd/app

## ── Quality ──────────────────────────────────────────────────────────────────

test:
	go test ./...

# Services: IT_SERVICES=docker starts containers; IT_SERVICES=local starts the
# pinned local Postgres and Valkey (no Docker); IT_SERVICES=env uses the
# TEST_DATABASE_URL (a fresh, empty database each run) and VALKEY_ADDR you give.
# Unset: docker when it is reachable, local when the docker command is missing
# or `docker info` fails; with docker present but no timeout/gtimeout to probe
# it, the docker path runs and names the missing tool (no fallback).
test-integration:
	./scripts/test-integration.sh

# CI's form: env mode with docker, psql, timeout and gtimeout denied, so the
# run fails if env mode ever needs one of them.
test-integration-env:
	IT_SERVICES=env ./scripts/without-docker.sh ./scripts/test-integration.sh

test-cover:
	go test -coverprofile=coverage.out ./...
	go tool cover -html=coverage.out

fmt:
	gofmt -w .

# CI's gofmt step: names every unformatted Go file and fails; also fails when
# gofmt itself fails (a file that does not parse), which -l alone would hide
# behind a possibly empty list.
fmt-check:
	@out=$$(gofmt -l .) || { [ -z "$$out" ] || echo "$$out"; echo "gofmt failed" >&2; exit 1; }; \
	if [ -n "$$out" ]; then echo "Unformatted files:"; echo "$$out"; exit 1; fi

lint:
	golangci-lint run

## ── CSS ──────────────────────────────────────────────────────────────────────

# Download DaisyUI .mjs bundles next to app.css so the @plugin directive
# can resolve them. These bundles are vendored (checked into git) so a
# fresh clone builds without a network fetch; re-run this whenever you
# want to upgrade DaisyUI and commit the resulting files.
daisyui-install:
	curl -sLo web/static/css/daisyui.mjs \
	  https://github.com/saadeghi/daisyui/releases/latest/download/daisyui.mjs
	curl -sLo web/static/css/daisyui-theme.mjs \
	  https://github.com/saadeghi/daisyui/releases/latest/download/daisyui-theme.mjs
	@echo "DaisyUI bundles downloaded to web/static/css/"

# Download the PixiJS browser bundle used by the race page. Vendored like
# DaisyUI; unsafe-eval.min.js patches PixiJS to run under our CSP, which has no
# 'unsafe-eval'. Bump PIXI_VERSION, re-run, and commit the resulting files.
PIXI_VERSION ?= 8.22.0
pixi-install:
	curl -sfLo web/static/js/vendor/pixi/pixi.min.js \
	  https://cdn.jsdelivr.net/npm/pixi.js@$(PIXI_VERSION)/dist/pixi.min.js
	curl -sfLo web/static/js/vendor/pixi/unsafe-eval.min.js \
	  https://cdn.jsdelivr.net/npm/pixi.js@$(PIXI_VERSION)/dist/packages/unsafe-eval.min.js
	curl -sfLo web/static/js/vendor/pixi/LICENSE \
	  https://cdn.jsdelivr.net/npm/pixi.js@$(PIXI_VERSION)/LICENSE
	@echo "PixiJS $(PIXI_VERSION) downloaded to web/static/js/vendor/pixi/"

tailwind:
	tailwindcss -i ./web/static/css/app.css -o ./web/static/css/dist/app.css --minify

tailwind-watch:
	tailwindcss -i ./web/static/css/app.css -o ./web/static/css/dist/app.css --watch

## ── Database ─────────────────────────────────────────────────────────────────

migrate-up:
	migrate -path db/migrations -database "$(DATABASE_URL)" up

migrate-down:
	migrate -path db/migrations -database "$(DATABASE_URL)" down 1

migrate-create:
	@test -n "$(NAME)" || (echo "Usage: make migrate-create NAME=<name>" && exit 1)
	migrate create -ext sql -dir db/migrations -seq $(NAME)

migrate-status:
	migrate -path db/migrations -database "$(DATABASE_URL)" version

sqlc-generate:
	$(SQLC) generate -f db/sqlc.yaml

# Downloads the pinned release tarball, installs its sqlc only when the sha256
# matches the pinned digest, and otherwise exits non-zero leaving
# $(SQLC_INSTALL_DIR) untouched. curl's timeouts bound a dead or stalled host.
sqlc-install:
	@test -n "$(SQLC_SHA256)" || { \
		echo "sqlc-install: no pinned sha256 for $(SQLC_OS)/$(SQLC_ARCH) in the Makefile" >&2; \
		exit 1; \
	}
	@tmp=$$(mktemp -d) || { echo "sqlc-install: mktemp failed" >&2; exit 1; }; \
	trap 'rm -rf "$$tmp"' EXIT; \
	curl -fsSL --connect-timeout 20 --max-time 300 -o "$$tmp/sqlc.tar.gz" "$(SQLC_URL)" || { \
		echo "sqlc-install: download of $(SQLC_URL) failed" >&2; \
		exit 1; \
	}; \
	if command -v sha256sum >/dev/null 2>&1; then got=$$(sha256sum "$$tmp/sqlc.tar.gz"); else got=$$(shasum -a 256 "$$tmp/sqlc.tar.gz"); fi || { \
		echo "sqlc-install: computing the sha256 failed" >&2; \
		exit 1; \
	}; \
	got=$${got%% *}; \
	if [ "$$got" != "$(SQLC_SHA256)" ]; then \
		echo "sqlc-install: sha256 mismatch for $(SQLC_URL): got $$got, pinned $(SQLC_SHA256)" >&2; \
		exit 1; \
	fi; \
	tar -xzf "$$tmp/sqlc.tar.gz" -C "$$tmp" sqlc || { echo "sqlc-install: no sqlc in the tarball" >&2; exit 1; }; \
	mkdir -p "$(SQLC_INSTALL_DIR)" && \
	install -m 755 "$$tmp/sqlc" "$(SQLC_INSTALL_DIR)/.sqlc.$$$$" && \
	mv -f "$(SQLC_INSTALL_DIR)/.sqlc.$$$$" "$(SQLC_INSTALL_DIR)/sqlc" || { \
		echo "sqlc-install: installing into $(SQLC_INSTALL_DIR) failed" >&2; \
		exit 1; \
	}; \
	echo "sqlc $(SQLC_VERSION) installed to $(SQLC_INSTALL_DIR)/sqlc"

# Fails when sqlc is missing or not $(SQLC_VERSION), when git fails, or when
# regenerating changes or adds any file under internal/db.
sqlc-check:
	@command -v $(SQLC) >/dev/null 2>&1 || { \
		echo "sqlc not found in $(SQLC_INSTALL_DIR) or on PATH: run 'make sqlc-install' (installs sqlc $(SQLC_VERSION))" >&2; \
		exit 1; \
	}
	@v=$$($(SQLC) version) || { echo "sqlc-check: 'sqlc version' failed" >&2; exit 1; }; \
	if [ "$$v" != "$(SQLC_VERSION)" ]; then \
		echo "sqlc $$v found, but internal/db is generated with $(SQLC_VERSION): run 'make sqlc-install'" >&2; \
		exit 1; \
	fi
	@$(MAKE) --no-print-directory sqlc-generate
	@out=$$(git status --porcelain -- internal/db) || { echo "sqlc-check: git status failed" >&2; exit 1; }; \
	if [ -n "$$out" ]; then \
		echo "internal/db is stale; run 'make sqlc-generate' and commit:" >&2; \
		echo "$$out"; \
		git diff -- internal/db; \
		exit 1; \
	fi

## ── Docker ───────────────────────────────────────────────────────────────────

docker-build:
	docker build -t $(APP_NAME):dev .

docker-run:
	docker run --rm -d \
	  -v "$(CURDIR)/.env":/config/.env:ro \
	  -p $(or $(PORT),8080):$(or $(PORT),8080) \
	  $(APP_NAME):dev

prod:
	docker build -t $(APP_NAME):prod --build-arg APP_ENV=production .

## ── Clean ────────────────────────────────────────────────────────────────────

clean:
	rm -rf $(BIN_DIR) tmp/
