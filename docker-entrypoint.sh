#!/bin/sh
set -eu

PUID="${PUID:-1000}"
PGID="${PGID:-1000}"

case "$PUID:$PGID" in
  *[!0-9:]*|:|*:)
    echo "PUID and PGID must be numeric." >&2
    exit 1
    ;;
esac

# The named database volume may be newly created or left over from an earlier
# container UID. Adjust only the app-data directory; media mounts stay read-only.
mkdir -p /data
chown -R "$PUID:$PGID" /data

exec su-exec "$PUID:$PGID" /usr/local/bin/whereisit "$@"
