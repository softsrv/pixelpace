#!/usr/bin/env bash
# Local Postgres 17 and Valkey 8.1 with no Docker: pinned release archives are
# downloaded, checked against their sha256, cached under .local/cache and
# started on random loopback ports for one run. SOURCE this file; it defines
# functions only and sets no shell options.
#
#   source scripts/local-services.sh
#   trap stop_local_services EXIT      # plus INT/TERM/HUP handlers that exit
#   start_local_services || exit 1     # main shell, never inside $(...):
#                                      # the recorded pids would be lost
#   # TEST_DATABASE_URL and VALKEY_ADDR are now exported.
#
# Supported host: linux/x86_64, non-root user (initdb refuses root), GNU
# timeout on PATH; anything else is refused by name before any download or
# process start.
#
# Settings (all optional):
#   LOCAL_SERVICES_CACHE        archive and extraction cache (.local/cache)
#   LOCAL_SERVICES_PG_PORT      Postgres port (random free loopback port)
#   LOCAL_SERVICES_VALKEY_PORT  Valkey port (random free loopback port)
#   LOCAL_SERVICES_DOWNLOAD_DEADLINE  seconds curl may spend retrying one
#                               archive, Retry-After waits included (600)
#   READY_ATTEMPTS, READY_INTERVAL  Valkey readiness loop (50 x 0.2s; each
#                               probe is itself bounded by VALKEY_PROBE_SECONDS)
#   TMPDIR                      where run directories pixelpace-it.* live
#
# Exit codes of start_local_services: 1 any failure, 3 a download failed (its
# stderr line starts with "download failed:"), 4 a checksum did not match.

# --- pins: the one owner of what is downloaded --------------------------------
PG_VERSION="17.6.0"
PG_JAR_URL="https://repo1.maven.org/maven2/io/zonky/test/postgres/embedded-postgres-binaries-linux-amd64/${PG_VERSION}/embedded-postgres-binaries-linux-amd64-${PG_VERSION}.jar"
PG_JAR_SHA256="23da5a044b4fb7a5a081a45008c95749c873305328d73f86aefd56922ce1d29d"
VALKEY_VERSION="8.1.4"
VALKEY_URL="https://download.valkey.io/releases/valkey-${VALKEY_VERSION}-noble-x86_64.tar.gz"
VALKEY_SHA256="85ebb3d4316ac960113f455a678f171c1509233284419164e5241b67f5144f50"
# The longest one Valkey readiness probe may wait for an answer.
VALKEY_PROBE_SECONDS=2

LOCAL_SERVICES_LIB_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# The directory of the current run; set by start_local_services, read by
# stop_local_services.
LOCAL_SERVICES_RUN_DIR=""

# --- download -----------------------------------------------------------------

# fetch_verified URL DEST SHA256: leave DEST as a file whose sha256 is SHA256.
# A cached DEST that matches is reused without a download; a cached DEST that
# does not match is removed and fetched again. The download goes to a fresh
# DEST.partial.* file that is moved into place only after its digest matches,
# so a leftover partial file never counts as the archive and an unverified
# file is never left at DEST.
# Retries are bounded by LOCAL_SERVICES_DOWNLOAD_DEADLINE seconds (600): no
# retry starts, and no Retry-After wait is honoured, past that budget, so one
# download ends within the budget plus one transfer's --max-time.
# Returns 0 ok, 3 download failed, 4 checksum mismatch (message on stderr names DEST).
fetch_verified() {
  local url="$1" dest="$2" want="$3" have partial status=0
  local deadline="${LOCAL_SERVICES_DOWNLOAD_DEADLINE:-600}"
  if [ -f "$dest" ]; then
    have="$(sha256sum "$dest" | cut -d' ' -f1)"
    if [ "$have" = "$want" ]; then
      return 0
    fi
    echo "cached file $dest has sha256 $have, not $want; fetching it again" >&2
    rm -f "$dest"
  fi
  mkdir -p "$(dirname "$dest")" || return 3
  partial="$(mktemp "$dest.partial.XXXXXX")" || {
    echo "download failed: cannot create a temporary file next to $dest" >&2
    return 3
  }
  curl --fail --silent --show-error --location \
    --connect-timeout 20 --max-time 300 --retry 2 --retry-max-time "$deadline" \
    --output "$partial" "$url" || status=$?
  if [ "$status" -ne 0 ]; then
    rm -f "$partial"
    echo "download failed: $url -> $dest (curl exit $status; retries are bounded by ${deadline}s)" >&2
    return 3
  fi
  have="$(sha256sum "$partial" | cut -d' ' -f1)"
  if [ "$have" != "$want" ]; then
    rm -f "$partial"
    echo "checksum mismatch for $dest: got $have, want $want (from $url); not using it" >&2
    return 4
  fi
  mv -f "$partial" "$dest" || {
    rm -f "$partial"
    echo "download failed: cannot move the verified file into place at $dest" >&2
    return 3
  }
  return 0
}

# --- host checks --------------------------------------------------------------

# require_supported_host [OS ARCH]: only linux/x86_64 is supported.
require_supported_host() {
  local os="${1:-$(uname -s)}" arch="${2:-$(uname -m)}"
  case "$os/$arch" in
    Linux/x86_64 | linux/x86_64) return 0 ;;
  esac
  echo "Error: local services support linux/x86_64 only; this host is ${os}/${arch}. Use IT_SERVICES=docker or IT_SERVICES=env." >&2
  return 1
}

# require_non_root: initdb refuses to run as root.
require_non_root() {
  if [ "$(id -u)" = "0" ]; then
    echo "Error: local services cannot run as root (initdb refuses root); run as a non-root user." >&2
    return 1
  fi
  return 0
}

# --- process helpers ----------------------------------------------------------

# pid_alive PID: running (a zombie is not alive).
pid_alive() {
  local pid="$1" state
  kill -0 "$pid" 2>/dev/null || return 1
  state="$(awk '{ sub(/^.*\) /, ""); print substr($0, 1, 1) }' "/proc/$pid/stat" 2>/dev/null)" || return 1
  [ -n "$state" ] && [ "$state" != "Z" ]
}

# pid_starttime PID: field 22 of /proc/PID/stat; it tells a pid's reuse apart.
pid_starttime() {
  awk '{ sub(/^.*\) /, ""); print $20 }' "/proc/$1/stat" 2>/dev/null
}

# pid_exe PID: canonical path of the running binary, empty when unknown.
pid_exe() {
  readlink -f "/proc/$1/exe" 2>/dev/null || true
}

# free_port: a random loopback port nothing accepts connections on now.
free_port() {
  local port i
  for i in $(seq 1 50); do
    port=$((20000 + RANDOM % 40000))
    if ! (exec 3<>"/dev/tcp/127.0.0.1/$port") 2>/dev/null; then
      echo "$port"
      return 0
    fi
  done
  echo "Error: no free loopback port found" >&2
  return 1
}

# stop_run_dir DIR: stop every process recorded in DIR/procs whose binary is
# still the one recorded for it, then remove DIR. A recorded pid whose
# /proc/<pid>/exe differs (the pid was reused) is never signalled.
stop_run_dir() {
  local dir="$1" pid exe sig i alive
  local -a pids=()
  if [ -f "$dir/procs" ]; then
    while IFS=$'\t' read -r pid exe; do
      [ -n "$pid" ] || continue
      if pid_alive "$pid" && [ "$(pid_exe "$pid")" = "$exe" ]; then
        pids+=("$pid")
      fi
    done <"$dir/procs"
  fi
  # A postmaster whose start was interrupted (pg_ctl had not returned, so
  # procs has no line for it) is found through its own lock file, and stopped
  # only when it runs the binary written to DIR/pg_exe before pg_ctl ran.
  if [ -f "$dir/pg_exe" ] && [ -f "$dir/pgdata/postmaster.pid" ]; then
    read -r exe <"$dir/pg_exe" || true
    pid="$(head -n 1 "$dir/pgdata/postmaster.pid" 2>/dev/null)"
    if [ -n "$pid" ] && [ -n "$exe" ] && pid_alive "$pid" && [ "$(pid_exe "$pid")" = "$exe" ]; then
      case " ${pids[*]-} " in
        *" $pid "*) ;;
        *) pids+=("$pid") ;;
      esac
    fi
  fi
  # Fast shutdown for Postgres, termination for Valkey; both exit promptly.
  for pid in ${pids[@]+"${pids[@]}"}; do
    exe="$(pid_exe "$pid")"
    case "$exe" in
      */bin/postgres) sig=INT ;;
      *) sig=TERM ;;
    esac
    kill "-$sig" "$pid" 2>/dev/null || true
  done
  for i in $(seq 1 100); do
    alive=0
    for pid in ${pids[@]+"${pids[@]}"}; do
      if pid_alive "$pid"; then alive=1; fi
    done
    [ "$alive" -eq 0 ] && break
    sleep 0.1
  done
  for pid in ${pids[@]+"${pids[@]}"}; do
    if pid_alive "$pid"; then
      kill -KILL "$pid" 2>/dev/null || true
    fi
  done
  # Reap children of this shell so a zombie does not read as alive.
  for pid in ${pids[@]+"${pids[@]}"}; do
    for i in $(seq 1 50); do
      pid_alive "$pid" || break
      sleep 0.1
    done
    wait "$pid" 2>/dev/null || true
  done
  rm -rf "$dir"
  return 0
}

# stop_local_services: stop this run's Postgres and Valkey and remove its run
# directory. Safe to call twice and from a trap.
stop_local_services() {
  local dir="$LOCAL_SERVICES_RUN_DIR"
  LOCAL_SERVICES_RUN_DIR=""
  [ -n "$dir" ] || return 0
  stop_run_dir "$dir"
}

# sweep_stale_runs: stop the services of earlier runs of this user whose owner
# shell is gone (killed with SIGKILL, so no trap ran) and remove their run
# directories. A run whose owner shell is alive is never touched.
sweep_stale_runs() {
  local base="${TMPDIR:-/tmp}" dir owner_pid owner_start
  for dir in "$base"/pixelpace-it.*; do
    [ -d "$dir" ] && [ ! -L "$dir" ] && [ -O "$dir" ] || continue
    owner_pid="" owner_start=""
    if [ -f "$dir/owner" ]; then
      read -r owner_pid owner_start <"$dir/owner" || true
    fi
    if [ -n "$owner_pid" ] && pid_alive "$owner_pid" &&
      [ "$(pid_starttime "$owner_pid")" = "$owner_start" ]; then
      continue
    fi
    stop_run_dir "$dir"
  done
  return 0
}

# --- start --------------------------------------------------------------------

# extract_archives CACHE: unpack both archives once into CACHE; sets
# LS_PG_HOME and LS_VALKEY_HOME. Extraction goes to a temp directory moved into
# place with one rename, so a racing run never sees a half-extracted tree.
extract_archives() {
  local cache="$1" tmp
  local jar="$cache/embedded-postgres-${PG_VERSION}.jar"
  local vtar="$cache/valkey-${VALKEY_VERSION}-noble-x86_64.tar.gz"
  LS_PG_HOME="$cache/postgres-${PG_VERSION}-${PG_JAR_SHA256:0:12}"
  LS_VALKEY_HOME="$cache/valkey-${VALKEY_VERSION}-${VALKEY_SHA256:0:12}"

  if [ ! -x "$LS_PG_HOME/bin/postgres" ]; then
    command -v unzip >/dev/null && command -v xz >/dev/null || {
      echo "Error: local PostgreSQL needs unzip and xz on PATH" >&2
      return 1
    }
    tmp="$(mktemp -d "$cache/extract-pg.XXXXXX")" || return 1
    if unzip -q -o "$jar" postgres-linux-x86_64.txz -d "$tmp" &&
      mkdir "$tmp/tree" &&
      tar -xJf "$tmp/postgres-linux-x86_64.txz" -C "$tmp/tree"; then
      mv -T "$tmp/tree" "$LS_PG_HOME" 2>/dev/null || true
    fi
    rm -rf "$tmp"
    if [ ! -x "$LS_PG_HOME/bin/postgres" ] || [ ! -x "$LS_PG_HOME/bin/initdb" ] || [ ! -x "$LS_PG_HOME/bin/pg_ctl" ]; then
      echo "Error: PostgreSQL archive $jar did not unpack to bin/postgres, bin/initdb and bin/pg_ctl" >&2
      return 1
    fi
  fi

  if [ ! -x "$LS_VALKEY_HOME/bin/valkey-server" ]; then
    tmp="$(mktemp -d "$cache/extract-valkey.XXXXXX")" || return 1
    if mkdir "$tmp/tree" && tar -xzf "$vtar" -C "$tmp/tree" --strip-components=1; then
      mv -T "$tmp/tree" "$LS_VALKEY_HOME" 2>/dev/null || true
    fi
    rm -rf "$tmp"
    if [ ! -x "$LS_VALKEY_HOME/bin/valkey-server" ] || [ ! -x "$LS_VALKEY_HOME/bin/valkey-cli" ]; then
      echo "Error: Valkey archive $vtar did not unpack to bin/valkey-server and bin/valkey-cli" >&2
      return 1
    fi
  fi
  return 0
}

# record_proc DIR PID EXE: note a started process and the binary it was
# started as in DIR/procs. EXE is what the caller executed, never read back
# from /proc/PID/exe: a child just forked by `&` may not have reached exec
# yet and would read as the shell, which cleanup would then skip.
record_proc() {
  printf '%s\t%s\n' "$2" "$(readlink -f "$3")" >>"$1/procs"
}

# valkey_answers CLI PORT PID: the Valkey on loopback PORT answers INFO with
# process_id PID. One probe waits at most VALKEY_PROBE_SECONDS, so a listener
# that accepts and never answers fails the probe instead of hanging the start.
valkey_answers() {
  timeout -k 1 "$VALKEY_PROBE_SECONDS" "$1" -h 127.0.0.1 -p "$2" info server 2>/dev/null |
    grep -Eq "^process_id:${3}[[:space:]]*\$"
}

# start_local_services: download (once), then start Postgres and Valkey and
# export TEST_DATABASE_URL and VALKEY_ADDR. Call it in the main shell with
# `trap stop_local_services EXIT` set: on any failure it returns nonzero with
# the run directory set so the caller's trap removes whatever was started.
start_local_services() {
  local cache="${LOCAL_SERVICES_CACHE:-$LOCAL_SERVICES_LIB_DIR/../.local/cache}"
  local base="${TMPDIR:-/tmp}" staging dir pg_port valkey_port pid
  local rc=0 attempts="${READY_ATTEMPTS:-50}" interval="${READY_INTERVAL:-0.2}" i ready

  require_supported_host || return 1
  require_non_root || return 1
  command -v timeout >/dev/null || {
    echo "Error: local services need GNU timeout on PATH to bound Valkey readiness probes" >&2
    return 1
  }

  sweep_stale_runs

  mkdir -p "$cache" || return 1
  cache="$(cd "$cache" && pwd)"
  fetch_verified "$PG_JAR_URL" "$cache/embedded-postgres-${PG_VERSION}.jar" "$PG_JAR_SHA256" || {
    rc=$?
    return "$rc"
  }
  fetch_verified "$VALKEY_URL" "$cache/valkey-${VALKEY_VERSION}-noble-x86_64.tar.gz" "$VALKEY_SHA256" || {
    rc=$?
    return "$rc"
  }
  extract_archives "$cache" || return 1

  # Create the run directory under a name the sweep ignores, record its owner,
  # then rename it: a concurrent sweep never sees a run with no owner.
  staging="$(mktemp -d "$base/pixelpace-it-new.XXXXXX")" || return 1
  printf '%s %s\n' "$$" "$(pid_starttime "$$")" >"$staging/owner"
  dir="$base/pixelpace-it.${staging##*.}"
  mv -T "$staging" "$dir" || {
    rm -rf "$staging"
    return 1
  }
  LOCAL_SERVICES_RUN_DIR="$dir"

  pg_port="${LOCAL_SERVICES_PG_PORT:-$(free_port)}" || return 1
  valkey_port="${LOCAL_SERVICES_VALKEY_PORT:-$(free_port)}" || return 1
  if [ "$pg_port" = "$valkey_port" ]; then
    echo "Error: PostgreSQL and Valkey were given the same port $pg_port" >&2
    return 1
  fi

  # PostgreSQL: trust auth for user postgres on loopback TCP only, no durability.
  "$LS_PG_HOME/bin/initdb" -D "$dir/pgdata" -U postgres -A trust -E UTF8 --locale=C --no-sync \
    >"$dir/initdb.log" 2>&1 || {
    echo "Error: PostgreSQL initdb failed:" >&2
    tail -n 20 "$dir/initdb.log" >&2
    return 1
  }
  cat >>"$dir/pgdata/postgresql.conf" <<CONF
listen_addresses = '127.0.0.1'
unix_socket_directories = ''
fsync = off
synchronous_commit = off
full_page_writes = off
CONF
  # Name the postmaster binary before it starts: a TERM or SIGKILL while
  # pg_ctl waits leaves no procs line, and cleanup finds the postmaster
  # through pgdata/postmaster.pid and this file instead (stop_run_dir).
  readlink -f "$LS_PG_HOME/bin/postgres" >"$dir/pg_exe" || return 1
  "$LS_PG_HOME/bin/pg_ctl" -D "$dir/pgdata" -o "-p $pg_port" -l "$dir/postgres.log" -w -t 60 start \
    >"$dir/pg_ctl.log" 2>&1 </dev/null || rc=$?
  # Record the postmaster even when it is not ready, so the trap stops it.
  if [ -f "$dir/pgdata/postmaster.pid" ]; then
    pid="$(head -n 1 "$dir/pgdata/postmaster.pid")"
    [ -n "$pid" ] && record_proc "$dir" "$pid" "$LS_PG_HOME/bin/postgres"
  fi
  if [ "$rc" -ne 0 ]; then
    echo "Error: PostgreSQL did not become ready on port $pg_port within 60s:" >&2
    tail -n 20 "$dir/pg_ctl.log" "$dir/postgres.log" >&2 2>/dev/null
    return 1
  fi

  # Valkey: in memory only.
  mkdir -p "$dir/valkey"
  "$LS_VALKEY_HOME/bin/valkey-server" --port "$valkey_port" --bind 127.0.0.1 \
    --save "" --appendonly no --dir "$dir/valkey" \
    >"$dir/valkey.log" 2>&1 </dev/null &
  pid=$!
  record_proc "$dir" "$pid" "$LS_VALKEY_HOME/bin/valkey-server"
  ready=0
  for i in $(seq 1 "$attempts"); do
    sleep "$interval"
    if ! pid_alive "$pid"; then
      echo "Error: Valkey exited before it was ready (is port $valkey_port taken?):" >&2
      tail -n 20 "$dir/valkey.log" >&2
      return 1
    fi
    # The answer must come from this process, not from another listener.
    if valkey_answers "$LS_VALKEY_HOME/bin/valkey-cli" "$valkey_port" "$pid" && pid_alive "$pid"; then
      ready=1
      break
    fi
  done
  if [ "$ready" -ne 1 ]; then
    echo "Error: Valkey did not answer on port $valkey_port after $attempts attempts of ${interval}s (each probe bounded by ${VALKEY_PROBE_SECONDS}s)" >&2
    return 1
  fi

  export TEST_DATABASE_URL="postgres://postgres@127.0.0.1:${pg_port}/postgres?sslmode=disable"
  export VALKEY_ADDR="127.0.0.1:${valkey_port}"
  return 0
}
