#!/bin/sh
set -eu

if [ "$(id -u)" = "0" ]; then
  mkdir -p /app/data
  # Ensure existing root-owned bind mounts (e.g. /app/data/data.db + -wal/-shm)
  # are writable by the unprivileged nofx user on upgrade boots.
  find /app/data \( ! -user nofx -o ! -group nofx \) -exec chown nofx:nofx {} + 2>/dev/null || chown -R nofx:nofx /app/data
  exec su-exec nofx "$@"
fi

exec "$@"
