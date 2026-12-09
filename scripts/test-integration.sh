#!/usr/bin/env bash
set -euo pipefail

# The pinned, sha256-verified local Postgres and Valkey (functions only, among
# them abs_dir, which resolves a directory without consulting CDPATH). Sourced
# by its path next to this script, which needs no cd.
# shellcheck source=scripts/local-services.sh
source "$(dirname "${BASH_SOURCE[0]}")/local-services.sh"

REPO_ROOT="$(abs_dir "$LOCAL_SERVICES_LIB_DIR/..")"
cd -- "$REPO_ROOT"

# Where the services come from, chosen by IT_SERVICES:
#   docker  start Postgres and Valkey containers for this run; a Docker that
#           is not reachable is an error.
#   local   start the pinned local Postgres and Valkey binaries (no Docker;
#           linux/x86_64, non-root; see scripts/local-services.sh).
#   env     use the TEST_DATABASE_URL and VALKEY_ADDR given (CI's service
#           containers). Nothing else is started, so no docker, psql or
#           GNU timeout is needed.
#   unset   docker when `docker info` succeeds, else local.
AUTO_MODE=0
if [ -z "${IT_SERVICES+set}" ]; then
  AUTO_MODE=1
  IT_SERVICES=docker
fi
case "$IT_SERVICES" in
  docker | local) ;;
  env)
    for var in TEST_DATABASE_URL VALKEY_ADDR; do
      if [ -z "${!var:-}" ]; then
        echo "Error: IT_SERVICES=env needs ${var} set to a non-empty value" >&2
        exit 2
      fi
    done
    ;;
  *)
    echo "Error: IT_SERVICES=${IT_SERVICES} is not valid; use env, docker or local (unset means docker when it is reachable, else local)" >&2
    exit 2
    ;;
esac

# Per-file migration time limit in whole seconds, honoured in both modes (the
# old psql loop bounded each file by it); handed to the migrator's -timeout.
MIGRATION_TIMEOUT="${MIGRATION_TIMEOUT:-120}"
if ! [[ "$MIGRATION_TIMEOUT" =~ ^[0-9]+$ ]] || [ "$((10#$MIGRATION_TIMEOUT))" -eq 0 ]; then
  echo "Error: MIGRATION_TIMEOUT=${MIGRATION_TIMEOUT} is not valid; give a positive whole number of seconds" >&2
  exit 2
fi
MIGRATION_TIMEOUT="$((10#$MIGRATION_TIMEOUT))"

# State read by cleanup: set before the trap so it never meets an unbound name.
SUCCESS=0
DOCKER_RUN_INCOMPLETE=0
TEST_LOG=""
SUFFIX=""
PG_CONTAINER=""
VALKEY_CONTAINER=""
TIMEOUT_BIN=""

cleanup() {
  local rc=$? clean=0
  trap - EXIT INT TERM HUP
  if [ "$IT_SERVICES" = local ]; then
    stop_local_services || clean=1
  fi
  # SUFFIX is set just before the first container is created: with it empty no
  # container exists, and the removal (which needs TIMEOUT_BIN) is not tried.
  if [ "$IT_SERVICES" = docker ] && [ -n "$SUFFIX" ]; then
    remove_run_containers || clean=1
    if [ "$DOCKER_RUN_INCOMPLETE" -eq 1 ]; then
      # A killed `docker run` client can leave the daemon creating the container
      # after the first removal; sweep by label again to catch it.
      for _ in 1 2 3; do
        sleep 3
        remove_run_containers || clean=1
      done
    fi
  fi
  if [ -n "$TEST_LOG" ]; then
    rm -f "$TEST_LOG"
  fi
  if [ "$rc" -eq 0 ] && { [ "$SUCCESS" -ne 1 ] || [ "$clean" -ne 0 ]; }; then
    rc=1
  fi
  exit "$rc"
}
trap cleanup EXIT INT TERM HUP

# repocheck: docker-mode begin
# ---- Docker mode only: the functions below run only when IT_SERVICES=docker.
# (The markers delimit the only code in this script that may run docker; the
# guard in internal/repocheck refuses docker, psql and pg_isready elsewhere.)

# run_bounded <secs> <step> <cmd...>: run cmd with a time limit; on timeout name the step.
run_bounded() {
  local secs="$1" step="$2" status=0
  shift 2
  "$TIMEOUT_BIN" -k 5 "$secs" "$@" || status=$?
  if [ "$status" -eq 124 ] || [ "$status" -eq 137 ]; then
    echo "Error: ${step} timed out after ${secs}s" >&2
  fi
  return "$status"
}

# remove_run_containers: remove every container labelled with this run, plus
# both names (a name can exist before its labels are visible). Prints the
# containers it could not remove and returns non-zero if any remain.
remove_run_containers() {
  local ids="" target left="" rm_out
  if ! ids="$(run_bounded 15 "docker ps (cleanup)" docker ps -aq --filter "label=pixelpace-it.run=${SUFFIX}")"; then
    left="(label pixelpace-it.run=${SUFFIX}: listing failed)"
    ids=""
  fi
  for target in $ids "$PG_CONTAINER" "$VALKEY_CONTAINER"; do
    if rm_out="$(run_bounded 30 "docker rm ${target} (cleanup)" docker rm -f -v "$target" 2>&1)"; then
      continue
    fi
    case "$rm_out" in
      *"No such container"*) ;;
      *) left="${left} ${target}" ;;
    esac
  done
  if [ -n "$left" ]; then
    echo "Error: cleanup left integration containers behind:${left}" >&2
    echo "  remove them with: docker rm -f -v \$(docker ps -aq --filter label=pixelpace-it.run=${SUFFIX})" >&2
    return 1
  fi
  return 0
}

# resolve_timeout_bin: set TIMEOUT_BIN to GNU timeout or gtimeout, else "".
resolve_timeout_bin() {
  if command -v timeout >/dev/null 2>&1; then
    TIMEOUT_BIN=timeout
  elif command -v gtimeout >/dev/null 2>&1; then
    TIMEOUT_BIN=gtimeout
  else
    TIMEOUT_BIN=""
  fi
}

# start_docker_services: start both containers, wait until they answer, and
# export TEST_DATABASE_URL and VALKEY_ADDR for the migrator and go test.
start_docker_services() {
  # Every docker call runs under a time limit so a stalled registry or a wedged
  # daemon fails the run with a named step instead of hanging it.
  resolve_timeout_bin
  if [ -z "$TIMEOUT_BIN" ]; then
    echo "Error: GNU coreutils 'timeout' (or 'gtimeout') is required to bound service calls; install GNU coreutils" >&2
    exit 1
  fi

  PULL_TIMEOUT="${PULL_TIMEOUT:-600}"
  DOCKER_TIMEOUT="${DOCKER_TIMEOUT:-60}"
  PROBE_TIMEOUT="${PROBE_TIMEOUT:-5}"

  if ! run_bounded 15 "docker info" docker info >/dev/null 2>&1; then
    echo "Error: Docker is not running or unreachable (docker info failed or timed out)" >&2
    exit 1
  fi

  PG_IMAGE="postgres:17"
  VALKEY_IMAGE="valkey/valkey"

  SUFFIX="${$}_${RANDOM}"
  PG_CONTAINER="pixelpace-it-${SUFFIX}-pg"
  VALKEY_CONTAINER="pixelpace-it-${SUFFIX}-valkey"
  HOST_LABEL="$(hostname 2>/dev/null || echo unknown)"
  UID_LABEL="$(id -u)"
  LABEL_ARGS=(
    --label "pixelpace-it=1"
    --label "pixelpace-it.run=${SUFFIX}"
    --label "pixelpace-it.pid=$$"
    --label "pixelpace-it.host=${HOST_LABEL}"
    --label "pixelpace-it.uid=${UID_LABEL}"
  )

  # Startup sweep: remove containers left by an earlier run on this host whose
  # process is gone (SIGKILL, host crash). A live run's containers are never touched.
  if stale="$(run_bounded 15 "docker ps (stale sweep)" docker ps -a \
    --filter "label=pixelpace-it=1" \
    --filter "label=pixelpace-it.host=${HOST_LABEL}" \
    --filter "label=pixelpace-it.uid=${UID_LABEL}" \
    --format '{{.ID}} {{.Label "pixelpace-it.pid"}}')"; then
    while read -r cid cpid; do
      [ -n "$cid" ] || continue
      if [ -n "$cpid" ]; then
        if ps -p "$cpid" >/dev/null 2>&1 || kill -0 "$cpid" 2>/dev/null; then
          continue
        fi
        kill_err="$(LC_ALL=C kill -0 "$cpid" 2>&1 || true)"
        case "$kill_err" in
          *"Operation not permitted"*|*"operation not permitted"*|*"EPERM"*)
            continue
            ;;
        esac
      fi
      echo "Removing stale integration container ${cid} (run pid ${cpid:-unknown} is gone)"
      run_bounded 30 "docker rm (stale ${cid})" docker rm -f -v "$cid" >/dev/null ||
        echo "Warning: could not remove stale container ${cid}; remove it with: docker rm -f -v ${cid}" >&2
    done <<<"$stale"
  else
    echo "Warning: could not list stale integration containers; continuing" >&2
  fi

  for image in "$PG_IMAGE" "$VALKEY_IMAGE"; do
    if ! run_bounded "$PULL_TIMEOUT" "docker pull ${image}" docker pull "$image" >/dev/null; then
      echo "Error: Failed to pull image: ${image}" >&2
      exit 1
    fi
  done

  if ! run_bounded "$DOCKER_TIMEOUT" "docker run ${PG_IMAGE}" docker run -d \
    --name "$PG_CONTAINER" \
    "${LABEL_ARGS[@]}" \
    -e POSTGRES_USER=postgres \
    -e POSTGRES_PASSWORD=postgres \
    -e POSTGRES_DB=pixelpace_test \
    -p 127.0.0.1::5432 \
    "$PG_IMAGE" >/dev/null; then
    DOCKER_RUN_INCOMPLETE=1
    echo "Error: Failed to start Postgres container" >&2
    exit 1
  fi

  if ! run_bounded "$DOCKER_TIMEOUT" "docker run ${VALKEY_IMAGE}" docker run -d \
    --name "$VALKEY_CONTAINER" \
    "${LABEL_ARGS[@]}" \
    -p 127.0.0.1::6379 \
    "$VALKEY_IMAGE" >/dev/null; then
    DOCKER_RUN_INCOMPLETE=1
    echo "Error: Failed to start Valkey container" >&2
    exit 1
  fi

  # No pipeline here: under errexit+pipefail a failing `docker port` inside a
  # pipeline would exit before the named error below could be printed.
  if ! PG_PORT_RAW="$(run_bounded 15 "docker port (Postgres)" docker port "$PG_CONTAINER" 5432)"; then
    echo "Error: Failed to obtain mapped host port for Postgres (docker port failed)" >&2
    exit 1
  fi
  if ! VALKEY_PORT_RAW="$(run_bounded 15 "docker port (Valkey)" docker port "$VALKEY_CONTAINER" 6379)"; then
    echo "Error: Failed to obtain mapped host port for Valkey (docker port failed)" >&2
    exit 1
  fi
  PG_PORT="${PG_PORT_RAW%%$'\n'*}"
  PG_PORT="${PG_PORT##*:}"
  VALKEY_PORT="${VALKEY_PORT_RAW%%$'\n'*}"
  VALKEY_PORT="${VALKEY_PORT##*:}"

  if [ -z "$PG_PORT" ] || [ -z "$VALKEY_PORT" ]; then
    echo "Error: Failed to obtain mapped host ports for containers" >&2
    exit 1
  fi

  READY_ATTEMPTS="${READY_ATTEMPTS:-60}"
  READY_INTERVAL="${READY_INTERVAL:-1}"

  pg_ready=0
  for ((i = 1; i <= READY_ATTEMPTS; i++)); do
    # Probe over TCP: the image's init-phase temp server listens only on the unix
    # socket, so a socket probe can pass just before that server shuts down.
    if run_bounded "$PROBE_TIMEOUT" "pg_isready probe" docker exec "$PG_CONTAINER" pg_isready -h 127.0.0.1 -p 5432 -U postgres -d pixelpace_test >/dev/null 2>&1; then
      pg_ready=1
      break
    fi
    sleep "$READY_INTERVAL"
  done

  if [ "$pg_ready" -ne 1 ]; then
    echo "Error: Postgres failed to become ready within timeout (${READY_ATTEMPTS} attempts)" >&2
    exit 1
  fi

  valkey_ready=0
  for ((i = 1; i <= READY_ATTEMPTS; i++)); do
    if run_bounded "$PROBE_TIMEOUT" "valkey-cli ping probe" docker exec "$VALKEY_CONTAINER" valkey-cli ping >/dev/null 2>&1; then
      valkey_ready=1
      break
    fi
    sleep "$READY_INTERVAL"
  done

  if [ "$valkey_ready" -ne 1 ]; then
    echo "Error: Valkey failed to become ready within timeout (${READY_ATTEMPTS} attempts)" >&2
    exit 1
  fi

  export TEST_DATABASE_URL="postgres://postgres:postgres@127.0.0.1:${PG_PORT}/pixelpace_test?sslmode=disable"
  export VALKEY_ADDR="127.0.0.1:${VALKEY_PORT}"
}

# repocheck: docker-mode end

# repocheck: docker-mode begin
# IT_SERVICES unset: use Docker when it answers, else the local binaries. With
# no docker command Docker is unreachable, so local is used. The probe needs a
# time limit: with docker present but no timeout/gtimeout, reachability is
# unknown, so the Docker path runs and names the missing prerequisite rather
# than treating a missing tool as an unreachable Docker.
if [ "$AUTO_MODE" -eq 1 ]; then
  resolve_timeout_bin
  if ! command -v docker >/dev/null 2>&1; then
    IT_SERVICES=local
    echo "Docker is not installed: starting local Postgres and Valkey (IT_SERVICES=docker requires Docker)" >&2
  elif [ -n "$TIMEOUT_BIN" ] && ! run_bounded 15 "docker info" docker info >/dev/null 2>&1; then
    IT_SERVICES=local
    echo "Docker is not reachable: starting local Postgres and Valkey (IT_SERVICES=docker requires Docker)" >&2
  fi
fi
# repocheck: docker-mode end

if [ "$IT_SERVICES" = docker ]; then
  start_docker_services
elif [ "$IT_SERVICES" = local ]; then
  # In the main shell, never in $(...): the pids it records must stay known to
  # the cleanup trap. Its status (3 = download failed, 4 = checksum) is kept.
  start_local_services || exit $?
fi

# Every mode applies the migrations the same way, to the URL in the environment
# (the one given in env mode, the container's or local server's otherwise), and stop on the
# first failure. The migrator refuses a database that is already migrated: each
# run needs a fresh, disposable database (docker and local modes make one; in env mode
# the caller supplies one).
if ! go run ./cmd/migrate-test -timeout "${MIGRATION_TIMEOUT}s"; then
  echo "Error: applying migrations failed" >&2
  exit 1
fi

# -v so every skip is visible: the integration tests skip when their service is
# unreachable, and a skip is not a failure to go test, so this run checks for it.
# Extra arguments (e.g. -run TestName) are forwarded to go test. ${@+"$@"} keeps
# bash 3.2 (macOS) from treating an empty "$@" as unbound under set -u.
# -count=1 turns off test result caching (build caching stays): the PASS lines
# checked below must come from this run against these services, never a replay.
TEST_LOG="$(mktemp)"
set +e
go test -count=1 -tags integration -p 1 -timeout "${IT_TIMEOUT:-15m}" -v ./... ${@+"$@"} 2>&1 | tee "$TEST_LOG"
test_rc=${PIPESTATUS[0]}
set -e

if [ "$test_rc" -ne 0 ]; then
  echo "Error: integration tests failed (go test exit ${test_rc})" >&2
  exit "$test_rc"
fi

if grep -Eq '^[[:space:]]*--- SKIP:' "$TEST_LOG"; then
  echo "Error: integration tests skipped (this run must not skip any):" >&2
  grep -E '^[[:space:]]*--- SKIP:' "$TEST_LOG" | sed -E 's/^[[:space:]]*--- SKIP: /  /' >&2
  exit 1
fi

if ! grep -Eq '^[[:space:]]*--- PASS:' "$TEST_LOG"; then
  echo "Error: no integration test ran (check the -run filter or the integration build tag)" >&2
  exit 1
fi

SUCCESS=1
