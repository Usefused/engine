#!/bin/bash
set -e

# The Engine image runs as an unprivileged user, so keep mounted runtime data
# writable before handing off to the process.
# Ensure the mounted runtime data directory exists and is writable by the unprivileged Engine user.
mkdir -p /app/data
chown -R fused:fused /app/data

exec gosu fused "$@"
