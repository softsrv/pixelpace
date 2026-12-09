#!/usr/bin/env bash
# The one verified-fetch helper: every download a CI step reaches goes through
# it, so a file is verified before it ever reaches its final path.
#
#   scripts/fetch-verified.sh URL DEST SHA256    # run it as a command, or
#   source scripts/fetch-verified.sh             # define fetch_verified only
#   fetch_verified URL DEST SHA256
#
# Sourced, it defines functions only: it sets no shell options and never exits.
# Run as a command, it sets `set -euo pipefail`, takes exactly three arguments
# and exits with fetch_verified's status.
#
# Settings (optional):
#   LOCAL_SERVICES_DOWNLOAD_DEADLINE  seconds one download may spend retrying,
#                                     Retry-After waits included (600)
#
# Exit codes: 0 ok, 2 bad arguments (wrong count, or a SHA256 that is not 64
# lowercase hex digits; nothing is fetched or created, and a file already at
# DEST is removed), 3 download failed (its stderr line starts with
# "download failed:", or names a DEST it cannot clear), 4 checksum mismatch.
# On every non-zero exit no file is left at DEST (a directory at DEST is
# refused and left alone). That absence assumes DEST's directory is writable:
# when a file at DEST cannot be removed, the helper says so on stderr ("cannot
# remove the unverified file at DEST") and fails, and the file it names is
# unverified and must not be used.

# _fetch_verified_sha256 FILE: print FILE's sha256 (sha256sum, else
# `shasum -a 256`, so macOS works). Fails, with a message, when neither tool
# is on PATH or the tool fails.
_fetch_verified_sha256() {
  local out
  if command -v sha256sum >/dev/null 2>&1; then
    out="$(sha256sum "$1")" || return 1
  elif command -v shasum >/dev/null 2>&1; then
    out="$(shasum -a 256 "$1")" || return 1
  else
    echo "fetch-verified: neither sha256sum nor shasum is on PATH" >&2
    return 1
  fi
  printf '%s\n' "${out%% *}"
}

# _fetch_verified_clear DEST: remove the file (or symlink) at DEST, if any, so
# nothing unverified stays there. A directory at DEST, or a file that cannot
# be removed, fails with a message naming DEST.
_fetch_verified_clear() {
  [ -n "$1" ] || return 0
  if [ -d "$1" ] && [ ! -L "$1" ]; then
    echo "fetch-verified: $1 is a directory, not a file; leaving it and failing" >&2
    return 1
  fi
  if [ -e "$1" ] || [ -L "$1" ]; then
    rm -f -- "$1" || {
      echo "fetch-verified: cannot remove the unverified file at $1" >&2
      return 1
    }
  fi
}

# fetch_verified URL DEST SHA256: leave DEST as a file whose sha256 is SHA256,
# or leave nothing at DEST. A SHA256 that is not 64 lowercase hex digits is
# refused (2) before anything is fetched or created, and any file already at
# DEST is removed (it can no longer be verified against a pin). A cached DEST
# that matches is reused without a download; a cached DEST that does not
# match is removed and fetched again (a DEST that cannot be removed is a
# failure, 3, never left in place).
# The download goes to a fresh DEST.partial.* file that is moved into place
# only after its digest matches, so a leftover partial file never counts as
# the file and an unverified file is never left at DEST.
# Retries are bounded by LOCAL_SERVICES_DOWNLOAD_DEADLINE seconds (600): no
# retry starts, and no Retry-After wait is honoured, past that budget, so one
# download ends within the budget plus one transfer's --max-time.
# Returns 0 ok, 2 bad digest, 3 download failed, 4 checksum mismatch (the
# message on stderr names DEST).
fetch_verified() {
  local url="${1-}" dest="${2-}" want="${3-}" have partial status=0
  local deadline="${LOCAL_SERVICES_DOWNLOAD_DEADLINE:-600}"
  if ! [[ "$want" =~ ^[0-9a-f]{64}$ ]]; then
    echo "fetch-verified: SHA256 '$want' for $dest is not 64 lowercase hex digits; refusing to download $url" >&2
    _fetch_verified_clear "$dest" || return 2
    return 2
  fi
  if [ -e "$dest" ] || [ -L "$dest" ]; then
    have="$(_fetch_verified_sha256 "$dest")" || have=""
    if [ "$have" = "$want" ]; then
      return 0
    fi
    echo "cached file $dest has sha256 ${have:-(unknown)}, not $want; fetching it again" >&2
    _fetch_verified_clear "$dest" || return 3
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
  have="$(_fetch_verified_sha256 "$partial")" || have=""
  if [ "$have" != "$want" ]; then
    rm -f "$partial"
    echo "checksum mismatch for $dest: got ${have:-(no digest computed)}, want $want (from $url); not using it" >&2
    return 4
  fi
  mv -f "$partial" "$dest" || {
    rm -f "$partial"
    echo "download failed: cannot move the verified file into place at $dest" >&2
    return 3
  }
  return 0
}

if [ "${BASH_SOURCE[0]}" = "$0" ]; then
  set -euo pipefail
  if [ "$#" -ne 3 ]; then
    echo "usage: $0 URL DEST SHA256" >&2
    # URL and DEST without a digest: the digest is missing, so what is at
    # DEST cannot be verified and is removed, as for an invalid digest.
    if [ "$#" -eq 2 ]; then
      _fetch_verified_clear "$2" || true
    fi
    exit 2
  fi
  status=0
  fetch_verified "$@" || status=$?
  exit "$status"
fi
