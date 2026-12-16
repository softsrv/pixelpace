#!/bin/sh
# The backup service's entrypoint: sleeps until BACKUP_TIME (HH:MM, UTC) each
# day and runs backup-once. A failed backup is logged and the loop carries on,
# so one bad night doesn't stop the next night's backup.
set -eu

: "${BACKUP_TIME:=03:00}"

echo "backup: daily backups at $BACKUP_TIME UTC"
while :; do
	now=$(date -u +%s)
	next=$(date -u -d "$BACKUP_TIME" +%s)
	if [ "$next" -le "$now" ]; then
		next=$((next + 86400))
	fi
	sleep $((next - now))

	if ! backup-once; then
		echo "backup: FAILED at $(date -u +%Y-%m-%dT%H:%M:%SZ)" >&2
	fi
done
