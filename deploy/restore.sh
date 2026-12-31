#!/usr/bin/env bash
# Rebuilds ./data from the off-site backup, on this server or a new one.
# Usage: restore.sh [RESTIC_SNAPSHOT_ID]   (default: latest)
#
# Before running it: config/master.key is the ORIGINAL key, setup.sh has run,
# and the server is stopped. It refuses to touch a data directory in use.
set -euo pipefail
cd "$(dirname "$0")"
. ./restic.sh
restic_data=rw
image="${JOLANG_IMAGE:-ghcr.io/gewall/jolang:latest}"

if [ -n "$(docker ps -q --filter "name=^${JOLANG_CONTAINER:-jolang}\$")" ]; then
  echo "stop the server first: docker compose stop" >&2; exit 1
fi
sudo test -f config/master.key || { echo "config/master.key is missing: run setup.sh first" >&2; exit 1; }
if sudo test -e data/meta.db || [ -n "$(sudo find data/blocks -mindepth 1 -print -quit 2>/dev/null)" ]; then
  echo "data/ already holds data; move it away first: sudo mv data data.old && mkdir data" >&2; exit 1
fi

restic restore "${1:-latest}:/data" --host jolang --tag jolang --target /data
sudo chown -R 65532:65532 data
sudo chmod 700 data
snapshot="$(sudo find data/snapshots -name 'meta-*.db' -printf '%f\n' | sort | tail -1)"
[ -n "$snapshot" ] || { echo "the backup holds no metadata snapshot" >&2; exit 1; }
docker run --rm --network none -v "$PWD/config:/etc/jolang:ro" -v "$PWD/data:/var/lib/jolang" \
  "$image" restore-snapshot "/var/lib/jolang/snapshots/$snapshot"
echo
echo "Restored $snapshot. Now start the server and verify every block:"
echo "  docker compose up -d"
echo "  docker exec --env-file admin.env ${JOLANG_CONTAINER:-jolang} jolang scrub"
