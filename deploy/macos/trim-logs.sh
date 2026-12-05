#!/bin/sh
# Keep the launchd-managed logs from filling the disk.
#
# launchd appends to StandardOutPath forever and has no rotation, and a full boot volume is
# what takes a database down. For every log over the cap, keep one gzipped copy beside it and
# truncate the live file in place. The writers all open their log with O_APPEND, so truncation
# is safe; only the lines written during the copy are lost.
#
# Runs from com.conductor.trim-logs every hour.
#   TRIM_LOGS_CAP_MB  size a log may reach before it is trimmed (default 64)
#   TRIM_LOGS         space-separated list of logs (default: the control plane's two)
set -eu

CAP_MB="${TRIM_LOGS_CAP_MB:-64}"
RUNTIME="${CONDUCTOR_RUNTIME:-$HOME/.conductor/runtime}"
LOGS="${TRIM_LOGS:-$RUNTIME/conductord.log $RUNTIME/postgres.log}"

case "$CAP_MB" in
  ''|*[!0-9]*) echo "trim-logs: TRIM_LOGS_CAP_MB must be a whole number of MB, got '$CAP_MB'" >&2; exit 2 ;;
esac
[ "$CAP_MB" -gt 0 ] || { echo "trim-logs: TRIM_LOGS_CAP_MB must be positive" >&2; exit 2; }
CAP=$((CAP_MB * 1048576))

for log in $LOGS; do
  [ -f "$log" ] || continue
  size=$(stat -f %z "$log")
  [ "$size" -gt "$CAP" ] || continue
  # Same volume, so cp is a real copy; gzip replaces the copy, never the live file.
  if ! cp -p "$log" "$log.1"; then
    echo "$(date -u +%FT%TZ) trim-logs: could not copy $log; leaving it" >&2
    continue
  fi
  gzip -f "$log.1"
  : > "$log"
  echo "$(date -u +%FT%TZ) trim-logs: trimmed $log ($size bytes kept as $(basename "$log").1.gz)"
done
