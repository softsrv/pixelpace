#!/usr/bin/env bash
# Run a command with docker, psql, timeout and gtimeout made unavailable:
# stand-ins for all four come first on PATH, and DOCKER_HOST points at a socket
# that does not exist. A stand-in records that it ran, prints which tool it
# was, and exits 99; if any ran, this script fails even when the command
# swallowed that exit status.
#
# Usage: scripts/without-docker.sh <command> [args...]
#
# WITHOUT_DOCKER_MARKER, when set, is the file a stand-in appends its name to
# (default: a file in the stand-in directory). The caller owns that file.
set -euo pipefail

if [ "$#" -eq 0 ]; then
  echo "usage: scripts/without-docker.sh <command> [args...]" >&2
  exit 2
fi

# The closed set of tools denied to the command.
DENIED_TOOLS=(docker psql timeout gtimeout)

shim_dir="$(mktemp -d)"
trap 'rm -rf "$shim_dir"' EXIT
marker="${WITHOUT_DOCKER_MARKER:-$shim_dir/ran}"

for tool in "${DENIED_TOOLS[@]}"; do
  cat >"$shim_dir/$tool" <<SHIM
#!/bin/sh
echo "$tool" >>"$marker"
echo "Error: $tool is not available in this run (scripts/without-docker.sh)" >&2
exit 99
SHIM
  chmod +x "$shim_dir/$tool"
done

status=0
PATH="$shim_dir:$PATH" DOCKER_HOST="unix://$shim_dir/no-docker.sock" "$@" || status=$?

if [ -s "$marker" ]; then
  echo "Error: the command reached a tool it must not need: $(sort -u "$marker" | tr '\n' ' ')" >&2
  exit 1
fi
exit "$status"
