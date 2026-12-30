#!/usr/bin/env bash
# Deploys a newly published image; does nothing when it has not changed.
#   */5 * * * * /path/to/jolang/auto-pull.sh >> /path/to/jolang/autopull.log 2>&1
set -euo pipefail
cd "$(dirname "$0")"

if [ -f .env ]; then set -a; . ./.env; set +a; fi
image="${JOLANG_IMAGE:-ghcr.io/gewall/jolang:latest}"
health="http://127.0.0.1:${JOLANG_ADMIN_PORT:-3903}/health"

before="$(docker image inspect --format '{{.Id}}' "$image" 2>/dev/null || echo none)"
docker compose pull -q
after="$(docker image inspect --format '{{.Id}}' "$image")"
[ "$before" != "$after" ] || exit 0

echo "$(date -Is) new image $after, deploying"
docker compose up -d
for _ in $(seq 30); do
  if curl -sf -o /dev/null "$health"; then
    echo "$(date -Is) healthy"
    exit 0
  fi
  sleep 1
done
echo "$(date -Is) FAIL: not healthy after 30s, previous image was $before" >&2
exit 1
