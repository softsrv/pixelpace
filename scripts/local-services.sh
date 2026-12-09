#!/usr/bin/env bash
# Local Postgres 17 and Valkey 8.1 with no Docker: pinned release archives are
# downloaded, checked against their sha256, cached under .local/cache and
# started on random loopback ports for one run. SOURCE this file; it defines
# functions only and sets no shell options.
#
#   source scripts/local-services.sh
#   trap stop_local_services EXIT      # plus INT/TERM/HUP handlers that exit
#   start_local_services || exit 1     # main shell, never inside $(...):
#                                      # the run directory would be lost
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

# abs_dir DIR: print DIR as exactly one line, its absolute path. A relative DIR
# is resolved as ./DIR, so bash's cd never consults CDPATH (which would jump
# to another directory of the same name and print it); cd's own output is
# discarded. Fails, naming DIR, when DIR is empty or not a directory.
abs_dir() {
  local d="$1"
  if [ -z "$d" ]; then
    echo "Error: abs_dir: an empty name is not a directory" >&2
    return 1
  fi
  case "$d" in
    /*) ;;
    *) d="./$d" ;;
  esac
  if [ ! -d "$d" ]; then
    echo "Error: $1 is not a directory" >&2
    return 1
  fi
  (cd -- "$d" >/dev/null 2>&1 && pwd) || {
    echo "Error: cannot enter the directory $1" >&2
    return 1
  }
}

LOCAL_SERVICES_LIB_DIR="$(abs_dir "$(dirname "${BASH_SOURCE[0]}")")"
# The directory of the current run; set by start_local_services, read by
# stop_local_services.
LOCAL_SERVICES_RUN_DIR=""
# The descriptor this shell holds on the run's run.lock while it launches a
# service (run_lock_open); empty when none is open.
LOCAL_SERVICES_LOCK_FD=""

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

# run_base: the directory run directories pixelpace-it.* live in (TMPDIR, else
# /tmp) as one absolute path line, resolved once by abs_dir so no run path
# depends on the caller's working directory or CDPATH.
run_base() {
  local base="${TMPDIR:-/tmp}"
  abs_dir "$base" 2>/dev/null || {
    echo "Error: the run base TMPDIR=$base is not a directory" >&2
    return 1
  }
}

# --- run identity -------------------------------------------------------------
#
# A run's processes are the processes that hold its run.lock open. The file is
# created in the run directory before the run becomes visible; the owner shell
# opens it on a descriptor immediately before each launch and closes it right
# after, so every launched process (pg_ctl, the postmaster and its children,
# valkey-server, and a launcher killed before it reaches exec) inherits it at
# fork, and nothing the owner starts later (go test, probes, sleep) carries
# it. A process that only names the run directory, stands in it or reads its
# files does not hold the descriptor and is never a run's process.

# run_lock_open DIR: open DIR/run.lock on a descriptor of this shell.
run_lock_open() {
  run_lock_close
  exec {LOCAL_SERVICES_LOCK_FD}<"$1/run.lock" || {
    LOCAL_SERVICES_LOCK_FD=""
    echo "Error: cannot open the run lock $1/run.lock" >&2
    return 1
  }
}

# run_lock_close: close the descriptor run_lock_open opened, if one is open.
run_lock_close() {
  if [ -n "${LOCAL_SERVICES_LOCK_FD:-}" ]; then
    exec {LOCAL_SERVICES_LOCK_FD}<&-
    LOCAL_SERVICES_LOCK_FD=""
  fi
  return 0
}

# run_lock_id DIR: the device:inode of DIR/run.lock, the run's identity.
run_lock_id() {
  stat -c '%d:%i' "$1/run.lock"
}

# run_holder_pids DIR ID: the pids, one per line, of this user's live
# processes (zombies excluded, this shell excluded) holding an open descriptor
# on the file whose device:inode is ID, the run.lock of DIR. Descriptors are
# compared by the device and inode of the file they are open on, never by a
# path, so a removed run.lock is still matched while a holder keeps it open.
run_holder_pids() {
  local id="$2" dev ino fddir fdev pid
  local -A seen=()
  dev="${id%%:*}" ino="${id##*:}"
  if [ -z "$dev" ] || [ -z "$ino" ] || [ "$dev" = "$id" ]; then
    echo "Error: bad run lock id '$id' for $1" >&2
    return 1
  fi
  while read -r fddir fdev; do
    [ "$fdev" = "$dev" ] || continue
    pid="${fddir#/proc/}"
    pid="${pid%/fd}"
    [ -z "${seen[$pid]-}" ] || continue
    seen[$pid]=1
    [ "$pid" != "$$" ] && [ "$pid" != "$BASHPID" ] || continue
    [ -O "/proc/$pid" ] || continue
    pid_alive "$pid" && echo "$pid"
  done < <(find -L /proc/[0-9]*/fd -mindepth 1 -maxdepth 1 -inum "$ino" -printf '%h %D\n' 2>/dev/null)
  return 0
}

# STOP_RUN_DIR_ROUNDS: how many scans stop_run_dir makes before it gives up.
STOP_RUN_DIR_ROUNDS=6

# stop_run_dir DIR: stop every process holding DIR's run.lock
# (run_holder_pids), then remove DIR, within STOP_RUN_DIR_ROUNDS rounds. The
# first round asks politely (INT, a fast shutdown, to a postmaster; TERM to
# anything that is not a postmaster's child, which its postmaster stops) and
# waits up to 10s; later rounds KILL and wait up to 10s for the processes to
# go. No run.lock means nothing was ever launched for DIR: it is removed at
# once. DIR is removed only once a scan finds no holder (then no launch can
# start: only the owner shell launches, and it is gone or cleaning up).
# Returns 1, naming DIR and the pids left, when the rounds are spent.
stop_run_dir() {
  local dir="$1" id round pid ppid comm pcomm i alive
  local -a pids signalled
  # This shell may have been interrupted mid-launch: never hold the lock
  # while looking for its holders.
  run_lock_close
  if [ ! -e "$dir/run.lock" ]; then
    rm -rf "$dir"
    return 0
  fi
  # Read once, before anything is removed: the identity of every holder.
  id="$(run_lock_id "$dir")" || {
    echo "Error: cannot read the run lock of $dir" >&2
    return 1
  }
  for ((round = 1; round <= STOP_RUN_DIR_ROUNDS; round++)); do
    mapfile -t pids < <(run_holder_pids "$dir" "$id")
    if [ "${#pids[@]}" -eq 0 ]; then
      rm -rf "$dir"
      return 0
    fi
    signalled=()
    for pid in "${pids[@]}"; do
      if [ "$round" -gt 1 ]; then
        kill -KILL "$pid" 2>/dev/null || true
        signalled+=("$pid")
        continue
      fi
      comm="" pcomm=""
      read -r comm 2>/dev/null <"/proc/$pid/comm" || true
      if [ "$comm" = postgres ]; then
        ppid="$(awk '{ sub(/^.*\) /, ""); print $2 }' "/proc/$pid/stat" 2>/dev/null)"
        read -r pcomm 2>/dev/null <"/proc/${ppid:-0}/comm" || true
        # A postmaster's child is stopped by its postmaster.
        [ "$pcomm" = postgres ] && continue
        kill -INT "$pid" 2>/dev/null || true
      else
        kill -TERM "$pid" 2>/dev/null || true
      fi
      signalled+=("$pid")
    done
    for i in $(seq 1 100); do
      alive=0
      for pid in ${signalled[@]+"${signalled[@]}"}; do
        if pid_alive "$pid"; then
          alive=1
          break
        fi
      done
      [ "$alive" -eq 0 ] && break
      sleep 0.1
    done
    # Reap a child of this shell only once it is gone, so a zombie does not
    # linger: a wait on a live child (stopped, or ignoring the signal) would
    # block here and the next round's KILL would never come.
    for pid in ${signalled[@]+"${signalled[@]}"}; do
      if ! pid_alive "$pid"; then
        wait "$pid" 2>/dev/null || true
      fi
    done
  done
  echo "Error: could not stop the processes of run directory $dir within $STOP_RUN_DIR_ROUNDS rounds; still running: $(run_holder_pids "$dir" "$id" | tr '\n' ' ')" >&2
  return 1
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
# directories, finding the services by their run.lock (run_holder_pids). A run
# whose owner shell is alive is never touched. Returns 1 if a stale run could
# not be stopped.
sweep_stale_runs() {
  local base dir owner_pid owner_start rc=0
  base="$(run_base)" || return 1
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
    stop_run_dir "$dir" || rc=1
  done
  return "$rc"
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
  local base staging dir pg_port valkey_port pid
  local rc=0 attempts="${READY_ATTEMPTS:-50}" interval="${READY_INTERVAL:-0.2}" i ready

  require_supported_host || return 1
  require_non_root || return 1
  command -v timeout >/dev/null || {
    echo "Error: local services need GNU timeout on PATH to bound Valkey readiness probes" >&2
    return 1
  }

  # Absolute from here on: every run path (data, logs, Valkey's --dir) is
  # built from it, so none depends on the caller's working directory.
  base="$(run_base)" || return 1
  sweep_stale_runs || {
    echo "Error: an earlier run's local services could not be stopped (see above)" >&2
    return 1
  }
  mkdir -p "$cache" || return 1
  cache="$(abs_dir "$cache")" || return 1
  fetch_verified "$PG_JAR_URL" "$cache/embedded-postgres-${PG_VERSION}.jar" "$PG_JAR_SHA256" || {
    rc=$?
    return "$rc"
  }
  fetch_verified "$VALKEY_URL" "$cache/valkey-${VALKEY_VERSION}-noble-x86_64.tar.gz" "$VALKEY_SHA256" || {
    rc=$?
    return "$rc"
  }
  extract_archives "$cache" || return 1

  # Create the run directory under a name the sweep ignores, record its owner
  # and create its run.lock (the identity every launched process inherits),
  # then rename it: a concurrent sweep never sees a run with no owner.
  staging="$(mktemp -d "$base/pixelpace-it-new.XXXXXX")" || return 1
  printf '%s %s\n' "$$" "$(pid_starttime "$$")" >"$staging/owner"
  : >"$staging/run.lock" || {
    rm -rf "$staging"
    return 1
  }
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
  # Each launch forks while this shell holds the run.lock descriptor, so the
  # launched process and everything it starts inherit it from the moment of
  # fork, even one interrupted before exec. No pid is recorded: cleanup
  # (stop_run_dir) finds them all as the holders of run.lock. The descriptor
  # is closed right after, so later children of this shell never carry it.
  run_lock_open "$dir" || return 1
  "$LS_PG_HOME/bin/pg_ctl" -D "$dir/pgdata" -o "-p $pg_port" -l "$dir/postgres.log" -w -t 60 start \
    >"$dir/pg_ctl.log" 2>&1 </dev/null || rc=$?
  run_lock_close
  if [ "$rc" -ne 0 ]; then
    echo "Error: PostgreSQL did not become ready on port $pg_port within 60s:" >&2
    tail -n 20 "$dir/pg_ctl.log" "$dir/postgres.log" >&2 2>/dev/null
    return 1
  fi

  # Valkey: in memory only, launched holding the run.lock descriptor.
  mkdir -p "$dir/valkey"
  run_lock_open "$dir" || return 1
  "$LS_VALKEY_HOME/bin/valkey-server" --port "$valkey_port" --bind 127.0.0.1 \
    --save "" --appendonly no --dir "$dir/valkey" \
    >"$dir/valkey.log" 2>&1 </dev/null &
  pid=$!
  run_lock_close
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
