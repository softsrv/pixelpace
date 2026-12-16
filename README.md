# PixelPace

PixelPace is a web app for racing other rowers in real time on Concept2 rowing machines. Create or join a race room and watch each rower's progress on a shared virtual track.

## Quickstart

Run the app locally for development with a single command:

```sh
make dev
```

`make dev` runs `docker compose up -d --build` on [compose.yaml](compose.yaml), which brings up the whole development stack:

- **postgres** (`postgres:17`, data in the `pgdata` volume), published on `localhost:5432` (user, password and database all `pixelpace`)
- **migrate**, a one-shot [golang-migrate](https://github.com/golang-migrate/migrate) run that applies pending migrations and exits; the app waits for it
- **valkey**, for live race fan-out, on `localhost:6379`
- **smtp4dev**, the mail-catcher: SMTP on `localhost:2525`, web UI at [http://localhost:5000](http://localhost:5000)
- **app**, built from `Dockerfile.dev`, with the source tree mounted at `/src`. [air](https://github.com/air-verse/air) rebuilds the Tailwind CSS and the Go binary on every change to Go, template, CSS or JS files and restarts the app on [http://localhost:8080](http://localhost:8080).

Re-running `make dev` is safe: compose recreates only what changed, and `migrate up` is a no-op at head.

```sh
make dev-logs        # follow the app and build output (docker compose logs -f app)
docker compose down  # stop everything (also: make dev-stop); the database survives
docker compose down -v  # stop and wipe the database and Go caches
```

`.env` is mounted read-only into the app container at `/config/.env`, where the app reads it. Compose overrides `DATABASE_URL`, `VALKEY_ADDR`, `SMTP_HOST` and `SMTP_PORT` so the app always uses the stack's own services, whatever `.env` points at. `PORT`, `DEV_PG_PORT`, `VALKEY_PORT`, `SMTP4DEV_SMTP_PORT` and `SMTP4DEV_WEB_PORT` change the host ports.

### Configuration file

The app loads its settings from a dotenv file at startup (via [godotenv](https://github.com/joho/godotenv)):

- `CONFIG_FILE` names the file. When it is set, the file must exist, or the app exits at startup.
- With `CONFIG_FILE` unset or empty, the app reads `./.env` if there is one, so `make run` and `go run ./cmd/app` pick up the repo's `.env`.
- Variables already set in the environment win over the file, so a single value can still be overridden at launch.
- The production image sets `CONFIG_FILE=/config/.env` and expects the file mounted there: `docker run -v "$PWD/.env":/config/.env:ro …` (`make docker-run` does this). The image runs as uid 65532, so on Linux the file must be readable by that user. Set `CONFIG_FILE` to another path to move it, or to an empty string to configure the container with environment variables alone.

### Prerequisites

Before running `make dev`, make sure you have:

- **A `.env` file.** Copy `.env.example` to `.env` and fill in the required values. The app reads it itself (see [Configuration file](#configuration-file)), the Makefile also loads it (`-include .env`) for targets such as `make migrate-up` (point its `DATABASE_URL` at the dev stack's Postgres, as `.env.example` does, so host tools use the same database), and `.env` is gitignored so your local values stay local:

  ```sh
  cp .env.example .env
  ```

  The app fails fast at startup (exits non-zero) if any of these required variables is missing or empty: `APP_BASE_URL`, `DATABASE_URL`, `JWT_SECRET` (must be at least 32 bytes), `SMTP_HOST`, `SMTP_PORT`, `SMTP_FROM_EMAIL`. Note that `JWT_SECRET` also derives the encryption key for Concept2 OAuth tokens at rest; rotating it forces every Concept2 connection to reconnect.

  Optional variables include `CONCEPT2_CLIENT_ID`, `CONCEPT2_CLIENT_SECRET`, and `CONCEPT2_BASE_URL` (defaults to `https://log-dev.concept2.com` until trusted client approval from Concept2; switch to `https://log.concept2.com` after approval). When configuring Concept2 integration, register `<APP_BASE_URL>/profile/concept2/callback` as the OAuth redirect URI with Concept2.
- **Docker with Compose v2, installed and running.** `make dev` runs the app and every service it needs in containers.
- **Required CLI tooling on your `PATH`:**
  - [`migrate`](https://github.com/golang-migrate/migrate) (golang-migrate CLI) only for `make migrate-*` from the host; `make dev` applies migrations itself
  - [Go](https://go.dev/) and [`tailwindcss`](https://tailwindcss.com/) only for running tests or `make run`/`make tailwind` outside Docker; `make dev` uses the copies in the dev image

## Running with Docker Compose

[deploy/docker-compose.yml](deploy/docker-compose.yml) runs the whole production stack on one machine: [Caddy](https://caddyserver.com/) for HTTPS, the published `trriplejay/pixelpace` image, Postgres, a private Valkey for live race updates, and a nightly database backup. (The repo-root `compose.yaml` is the development stack.) Run the commands below from the repo root; the file's relative paths resolve against `deploy/`.

The stack's own settings live in `deploy/.env`. Which `.env` compose reads by default differs between Compose versions, so every command below passes `--env-file deploy/.env` to select it.

1. Point the domain's A/AAAA records at the machine and open ports 80 and 443. Caddy gets the certificate on first start, so DNS has to resolve before then.
2. Create `deploy/.env` from [deploy/.env.example](deploy/.env.example): the domain (`PIXELPACE_DOMAIN`), the database password (`POSTGRES_PASSWORD`, URL-safe, e.g. `openssl rand -hex 32`), the off-site backup bucket, and `PIXELPACE_SYSLOG_ADDRESS` (see Logs below). Instead of keeping the syslog address in the file you can export it in the shell, which takes precedence, for example:

   ```sh
   export PIXELPACE_SYSLOG_ADDRESS=192.0.2.10:514
   ```

3. Create the repo-root `.env` from `.env.example` for the app: `APP_ENV=production`, `JWT_SECRET`, the `SMTP_*` settings and so on. Compose sets `DATABASE_URL`, `VALKEY_ADDR`, `APP_BASE_URL` (`https://` + the domain) and `TRUSTED_PROXY_COUNT=1` itself, overriding the file. Compose mounts the file read-only at `/config/.env`; on Linux, make it readable by uid 65532, the user the app runs as. `PIXELPACE_CONFIG=/path/to/file` in `deploy/.env` picks a different file.
4. Apply migrations (they never run on startup):

   ```sh
   docker compose --env-file deploy/.env -f deploy/docker-compose.yml run --rm migrate
   ```

5. Start everything:

   ```sh
   docker compose --env-file deploy/.env -f deploy/docker-compose.yml up -d
   ```

The app publishes no port of its own; only Caddy reaches it. `PIXELPACE_TAG` in `deploy/.env` pins an image tag such as `sha-6a7d038`, and `docker compose --env-file deploy/.env -f deploy/docker-compose.yml build app` builds the image from this checkout instead.

To update:

```sh
docker compose --env-file deploy/.env -f deploy/docker-compose.yml pull && docker compose --env-file deploy/.env -f deploy/docker-compose.yml run --rm migrate && docker compose --env-file deploy/.env -f deploy/docker-compose.yml up -d
```

### Backups

The `backup` service ([deploy/backup/](deploy/backup/)) runs `pg_dump` every day at `BACKUP_TIME` (UTC, default `03:00`), keeps `BACKUP_KEEP_DAYS` (14) of dumps in `deploy/backups/`, and, when `BACKUP_S3_BUCKET` is set, copies each dump to S3-compatible object storage (Backblaze B2, Cloudflare R2, Hetzner Object Storage, AWS S3) and prunes copies there older than `BACKUP_REMOTE_KEEP_DAYS` (30). Without a bucket the backups live only on the same disk as the database, so set one. Look for `FAILED` lines in the backup service's logs.

Take a backup now (do this before risky migrations):

```sh
docker compose --env-file deploy/.env -f deploy/docker-compose.yml exec backup backup-once
```

Restore one, replacing the current data:

```sh
docker compose --env-file deploy/.env -f deploy/docker-compose.yml stop app
# From off-site, if the local copy is gone:
#   docker compose --env-file deploy/.env -f deploy/docker-compose.yml exec backup rclone copy offsite:<bucket>/pixelpace/<file> /backups
docker compose --env-file deploy/.env -f deploy/docker-compose.yml exec backup pg_restore --clean --if-exists --no-owner -d pixelpace /backups/<file>
docker compose --env-file deploy/.env -f deploy/docker-compose.yml start app
```

### Logs

Every service in the deploy file (Caddy, the app, Postgres, Valkey, the backup service and the one-off `migrate`) sends its logs to one syslog server, tagged `pixelpace/<container name>`. Set `PIXELPACE_SYSLOG_ADDRESS` to the server's `host:port`, for example `192.0.2.10:514`, in your shell or `deploy/.env`. A value exported in the shell takes precedence over any `.env` file. If you keep it in `deploy/.env` instead, add `--env-file deploy/.env` to every command on this file (for example `docker compose --env-file deploy/.env -f deploy/docker-compose.yml up -d`), so compose reads that file and not another `.env` it may find by default. The deploy file adds the `udp://` scheme itself. Because the variable is required, compose refuses to run any command on this file (`up`, `run`, `pull`, `config`, `down`, `ps`) until it is set. Use an IPv4 address or a resolvable hostname; an IPv6 address needs brackets, such as `[2001:db8::1]:514`.

Delivery is meant to be best-effort: the file sets UDP and non-blocking mode with a bounded 4 MB buffer, so a slow or dead log server is not expected to stall a container, and messages can be lost on the network. A hostname that cannot be resolved still stops a container from starting. Request logs include visitors' IP addresses and browsers, and UDP syslog is unencrypted, so send them only over a network you trust. `docker logs` is expected to keep working as a best-effort local copy. `deploy/deploy_test.go` runs in CI and fails if any service in the deploy file lacks this setting.
