# CLAUDE.md

This file provides guidance to Claude Code (claude.ai/code) when working with code in this repository.

## Commands

```bash
make dev              # docker compose up -d --build: Postgres, Valkey, smtp4dev, one-shot migrate, and the app running air with the repo mounted (compose.yaml)
make dev-logs         # Follow the app container's output
make dev-stop         # docker compose down (plain `docker compose down` works too; add -v to wipe the dev database)
make run              # Run without hot-reload
make build            # Compile to ./bin/app
make test             # Run unit tests
make test-integration # Run integration tests (IT_SERVICES unset: disposable Postgres and Valkey containers when Docker answers, or when the docker command exists but no `timeout`/`gtimeout` can probe it (then the Docker path names the missing tool and never falls back), else pinned sha256-verified local Postgres 17 and Valkey 8.1 binaries cached in `.local/cache` (linux/x86_64, non-root only; needs curl, unzip, xz and GNU `timeout`, which bounds each Valkey readiness probe); IT_SERVICES=docker needs Docker and GNU `timeout`/`gtimeout` and never falls back; IT_SERVICES=local always uses the local binaries; IT_SERVICES=env: uses the TEST_DATABASE_URL and VALKEY_ADDR you give and needs neither; the database must be fresh and disposable, one per run: the migrator refuses one whose schema already holds tables (a retry needs a new database) and never drops or resets it. Either way it applies db/migrations with `go run ./cmd/migrate-test` (per-file limit MIGRATION_TIMEOUT seconds, default 120), runs integration-tagged tests one package at a time with -p 1 and -count=1 (no cached results), and fails if any test skips or none runs)
make test-integration-env # CI's form: IT_SERVICES=env with docker, psql, timeout and gtimeout denied (scripts/without-docker.sh); needs TEST_DATABASE_URL (a fresh database) and VALKEY_ADDR
make test-cover       # Run tests with HTML coverage report
make fmt              # gofmt the repo
make fmt-check        # CI's gofmt step: list unformatted files and fail if any
make lint             # golangci-lint run

# Database
make migrate-up                   # Apply pending migrations
make migrate-down                 # Roll back last migration
make migrate-create NAME=<name>   # Create new migration pair
make migrate-status               # Show current migration version
make sqlc-generate                # Regenerate internal/db/ from db/queries/
make sqlc-install                 # Download the pinned sqlc release (SQLC_VERSION in Makefile) through scripts/fetch-verified.sh, which verifies its sha256, and install it to .local/bin
make sqlc-check                   # Verify internal/db/ matches what sqlc generates (CI fails when internal/db is stale); fails if sqlc is not the pinned version

# CSS
make daisyui-install  # Download DaisyUI .mjs bundles (re-run on DaisyUI upgrades)
make tailwind         # One-shot CSS build
make tailwind-watch   # Watch mode (make dev rebuilds CSS through air instead)

# Docker
make docker-build     # Build dev image
make prod             # Build production image (multi-stage, distroless, non-root)
```

Merges into `main` require a pull request with `ci` green. Run `make fmt lint test test-integration` before opening a PR; see [docs/merge-gate.md](docs/merge-gate.md) for details on the merge gate.

Run the JavaScript suite directly with Node from the repository root (no npm script needed):

```bash
node --test web/static/js/*.test.mjs
```

To run a single Go test:
```bash
go test ./internal/auth/... -run TestJWTRoundTrip
./scripts/test-integration.sh -run TestMigration000020ReversibleIntegration  # same throwaway services as make test-integration (containers, or local binaries when Docker is unreachable); extra args go to go test, and a filter matching no test fails the run
TEST_DATABASE_URL=... VALKEY_ADDR=... go test -tags integration ./internal/app/... -run TestMigration000020ReversibleIntegration  # against services you run yourself; without TEST_DATABASE_URL (and VALKEY_ADDR where used) the test skips
```

## Architecture

`cmd/app/main.go` is bootstrap-only: config parsing, DB pool construction, dependency wiring, HTTP server start, and graceful shutdown (SIGINT/SIGTERM → 30s drain → pool close). No business logic lives here.

### Layer flow

```
HTTP handlers (internal/http/handlers/)
    ↓
Service layer (internal/app/)          ← business logic + orchestration
    ↓
DB layer (internal/db/)                ← sqlc-generated, pgx/v5 driver
    ↑
Middleware (internal/http/middleware/)  ← auth, rate limiting, security headers, body limit, logging, request ID
```

### Key packages

| Package | Purpose |
|---|---|
| `cmd/app` | Bootstrap: configuration, dependency wiring, background workers, HTTP startup and shutdown |
| `cmd/migrate-test` | Test-database migrator: applies `db/migrations/*.up.sql` in order with pgx (no psql), refusing a database that is already migrated; used by `make test-integration` |
| `scripts` | Go tests of `scripts/test-integration.sh` (its modes, run under `scripts/without-docker.sh`), of `scripts/local-services.sh` (pinned, sha256-verified local Postgres and Valkey, no Docker; cached in `.local/cache`) and of `scripts/fetch-verified.sh`, the only downloader for anything a CI step reaches (sqlc-install, local services): it moves a file into place only after its sha256 matches, and on any failure (an invalid or missing digest included) leaves no file at the destination, provided the destination's directory (the cache) is writable; if a stale file cannot be removed it reports `cannot remove the unverified file at <path>` and fails, and that path must not be used. The non-CI `daisyui-install` and `pixi-install` targets still download on their own |
| `internal/app` | `AuthService`, `UserService`, `RoomService`, `RaceService`, `QuickMatchService`, `FriendService`, `LeaderboardService`, `Concept2Service`, and `RunTokenCleanup` |
| `internal/auth` | JWT issue/validate, token hashing (SHA-256), refresh/reset/verification token generation |
| `internal/concept2` | Concept2 Logbook OAuth and API client; AES-GCM token sealing |
| `internal/db` | sqlc-generated repository code; never edit by hand — regenerate with `make sqlc-generate` |
| `internal/email` | `Mailer` interface, `SMTPMailer`, `NoopMailer` for tests, and email templates |
| `internal/http` | Route registration and middleware wiring in `router.go` |
| `internal/http/handlers` | Auth and page handlers, rooms and lobby, quick match, race page and WebSocket, leaderboard, and Concept2 |
| `internal/http/middleware` | Authentication, rate limiting, security headers, body limits, request logging, and request IDs |
| `internal/realtime` | `Broadcaster` interface, Valkey pub/sub on `race:<id>`, and an in-memory `Fake` for tests |
| `internal/repocheck` | Tests only: the guard that every step of CI job `ci` is a plain `make <targets>` (or `go test ./...`) the runner can run; it checks step shape, the allowlist of actions, asks GNU Make's own dry-run (`make -n`, in a copy of the tracked checkout with each step's env and CI's variables, and again with every presence combination of the `$(wildcard)` paths an earlier step may create, at most 6 such paths, more failing closed; `ifdef`, `$(origin)` and undefined variables fail closed) what each make step runs, allows only `-include .env` as an include, scans that text and every tracked `*.sh` in the tree (no directory skipped), command by command as the shell splits them (a comment ends at its newline, backslash continuations joined, quotes and heredocs respected), for psql (never), docker (only inside `# repocheck: docker-mode begin/end` blocks of a script) and any download outside `scripts/fetch-verified.sh` (no curl/wget, `go install`, module path, stray URL or non-loopback `/dev/tcp`), checks that each CI service has a no-Docker provider and that the integration step sets `TEST_DATABASE_URL` and `VALKEY_ADDR`; `TestRepoCI` runs it on the real tree and breaks it in turn (docker or psql in `scripts/test-integration.sh`, its markers removed, the provider no longer sourced, psql or a bare `make` in a CI recipe, psql in sqlc-check's installed-binary branch, an extra include, an empty `uses:`, sqlc fetched by curl or `go install`, a second URL, a remote `/dev/tcp`, a service removed with its endpoint, the helper keeping a mismatched file) to prove it is not vacuous |
| `internal/sqlcinstall` | Tests only: drive the real `make sqlc-install` offline (pinned release, sha256 check, install dir) |
| `internal/users` | Email normalization and validation, password validation |
| `web` | Embeds templates and static assets in the Go binary |
| `web/templates` | Server-rendered HTML page templates |
| `web/templates/partials` | Shared HTML fragments |
| `web/static/js` | PM5 and WebSocket client (`app.js`), race page and its track/results modules, vendored Pixi, and `node:test` tests |

### Product core

- **Rooms and quick match:** `RoomService` manages the lobby, membership, guest readiness and the host's start action. `QuickMatchService` handles quick match. See the room and quick-match routes in [`router.go`](internal/http/router.go).
- **Races and realtime:** `RaceService` coordinates equipment readiness, race start, sample storage and settlement. `GET /races/{id}/ws` takes telemetry from authenticated participants and streams race events. At startup [`main.go`](cmd/app/main.go) wires the Valkey broadcaster (`VALKEY_ADDR` defaults to `localhost:6379`) so events can reach racers connected to other app instances.
- **Concept2:** `Concept2Service` manages the Logbook connection and posting; see the Concept2 routes in [`router.go`](internal/http/router.go). Bootstrap starts `RunPoster` when Concept2 is configured and always starts `RunTokenCleanup` (at startup and then daily at 03:00).
- **Browser:** HTMX updates the lobby and other server-rendered views. `app.js` handles the PM5 and telemetry stream, and `race.mjs` drives the race page and track.

See [Race architecture](docs/architecture.md) for the room and race lifecycle, telemetry and reconnect, and Concept2 result posting.

### Auth design

- **Access tokens**: JWT (HS256), 15-minute lifetime, delivered as `access_token` httpOnly cookie and in response body.
- **Refresh tokens**: 32-byte random, SHA-256 hashed before DB storage, `refresh_token` httpOnly cookie at `Path=/`. **Sliding 10-day idle lifetime** (`REFRESH_TOKEN_EXPIRY`, default `240h`): each refresh moves `expires_at` to that long from now, so an active session never expires and one unused for 10 days must log in again. **No rotation** — `Refresh` issues a new access token and reuses the same refresh token, updating `last_used_at`, device metadata and `expires_at` in place.
- **Session refresh is server-side**: `middleware.Authenticate` (built with `WithSessionRefresh(authH)`) renews a missing, expired or invalid access token from the refresh cookie on the request itself via `AuthHandler.RefreshSession`, sets fresh cookies, and lets the request through; only a dead session is sent to `/login`. `GET /` does the same before choosing between the dashboard and the landing page. `POST /auth/refresh` remains for API clients.
- **A new login replaces the browser's old session**: `Login` and the `VerifyEmail` auto-login revoke every `refresh_token` cookie the request presents (`DeviceMeta.ReplacesRefreshTokens`) once the new session is issued, so re-logging in from the same browser doesn't pile up rows in the session list. A login from another device presents none and leaves other sessions alone.
- **Cookies**: `SameSite=Lax`, httpOnly, `Secure` in production. No CSRF tokens — CSRF is mitigated by SameSite=Lax plus same-origin form posts.
- **Email verification**: link-based. A 32-byte token (SHA-256 hashed in DB, 24h lifetime) is emailed; the public `GET /auth/verify-email?token=` endpoint marks the email verified and auto-logs the user in.
- **Login timing**: when the email is unknown, `Login` still runs a bcrypt comparison against a precomputed dummy hash so response latency doesn't reveal which emails are registered.
- **Account locking**: 10 failed login attempts → `locked_until = NOW() + 1h`.
- **Token cleanup**: background goroutine fires daily at 03:00; purges expired/revoked tokens per retention policy.

### Template rendering

`main.go` parses `base.html` once at startup into a base `*template.Template`. `handlers.TemplateRenderer` clones this base and parses the page-specific `.html` file on each request. This avoids the `{{define "content"}}` global-overwrite problem in Go's template engine when multiple page templates share a name.

### Middleware chain (outermost → innermost)

```
RequestID → Logging → SecurityHeaders → BodyLimit → mux
```

`BodyLimit` caps request bodies at 1 MiB (`DefaultMaxBodyBytes`) via `http.MaxBytesReader`. Auth middleware (`middleware.Authenticate`) is applied per-route, not globally.

### Rate limiting

In-memory (`sync.Map`), not shared across instances. Key functions: `IPKeyFunc`, `CookieRefreshTokenKeyFunc`, `FormEmailKeyFunc`. Limits: login 5/15min, register 3/hr, refresh 10/min, forgot-password 3/hr, reset-password 5/hr.

## Database

Migrations in `db/migrations/` (golang-migrate, run manually via `make migrate-up` — never on startup). SQL queries in `db/queries/` — edit these, then run `make sqlc-generate` to regenerate `internal/db/`.

pgxpool config: max 25 conns (`DB_MAX_CONNS`), min 5, max lifetime 1h, idle timeout 10min, health check 1min.

## Environment

Copy `.env.example` to `.env`. The app loads it itself at startup with godotenv (`loadConfigFile` in `cmd/app/main.go`): `CONFIG_FILE` names the file (it must then exist), else `./.env` is read if present; variables already in the environment override the file. Containers mount it at `/config/.env` (the images set `CONFIG_FILE`). Required vars: `DATABASE_URL`, `JWT_SECRET` (≥32 bytes), `APP_BASE_URL`, and all `SMTP_*` vars. `APP_ENV=production` gates JSON logging, secure cookies, and suppresses debug error detail.

For local development, `make dev` brings up the compose stack in `compose.yaml`; the app container's `DATABASE_URL`, `VALKEY_ADDR` and SMTP settings are overridden to the stack's own Postgres (also on `localhost:5432`, user/password/db `pixelpace`), Valkey and smtp4dev (SMTP `localhost:2525`, web UI `http://localhost:5000`). `deploy/docker-compose.yml` is the deployment stack.

## Tech constraints

- Go stdlib first; propose libraries with rationale before adding.
- `html/template` only (not `text/template`) — auto-escaping prevents XSS.
- Server-rendered HTML with HTMX for page updates; the race track uses vendored Pixi (`web/static/js/vendor/pixi`), not a frontend application framework.
- Parameterized SQL only (sqlc enforces this).
- bcrypt cost factor 12; passwords capped at 72 bytes (bcrypt's input limit) in `users.ValidatePassword`.
- UUIDv7 via `github.com/google/uuid`.

## Deploy and consumers

On pushes to `main` that pass CI, GitHub Actions publishes `trriplejay/pixelpace` to Docker Hub with `latest` and `sha-<short>` tags. To self-host, use [`deploy/docker-compose.yml`](deploy/docker-compose.yml), which runs that image. Follow the [Docker Compose instructions in the README](README.md#running-with-docker-compose) for setup.

PixelPace retains `github.com/softsrv/starter` as its historical Go module path.

## Agent skills

### Issue tracker

Issues live as GitHub issues in `softsrv/pixelpace` (via `gh` CLI). See `docs/agents/issue-tracker.md`.

### Domain docs

Single-context: root `CONTEXT.md` + `docs/adr/`. See `docs/agents/domain.md`.
