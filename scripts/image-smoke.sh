#!/usr/bin/env bash
# Runs a built image through the files in deploy/, as a user would: setup,
# upload, restart, scrub, snapshot, restore, then off-site backup and disaster
# recovery (deploy/backup.sh and restore.sh) onto an empty server. Usage: image-smoke.sh IMAGE
# Needs: docker with compose, aws (CLI v2), curl, sudo.
set -euo pipefail

work="$(mktemp -d)"
cp "$(dirname "$0")"/../deploy/* "$work/"
cd "$work"
cat > .env <<ENV
JOLANG_IMAGE=$1
JOLANG_CONTAINER=jolang-smoke
JOLANG_S3_PORT=39200
JOLANG_ADMIN_PORT=39203
JOLANG_UI_PORT=39204
ENV
cleanup() {
  status=$?
  [ "$status" -eq 0 ] || docker compose logs --tail 50 || true
  docker compose down -t 45 >/dev/null 2>&1 || true
  docker volume rm jolang-restic-cache >/dev/null 2>&1 || true
  sudo rm -rf "$work"
}
trap cleanup EXIT

wait_healthy() {
  for _ in $(seq 50); do curl -sf -o /dev/null http://127.0.0.1:39203/health && return; sleep 0.2; done
  echo "FAIL: server is not healthy"; exit 1
}
admin() { docker exec --env-file admin.env jolang-smoke jolang "$@"; }
aws() { command aws --endpoint-url http://127.0.0.1:39200 "$@"; }
same() { aws s3 cp --quiet s3://smoke/big back && cmp big back; }

bash setup.sh
bash setup.sh # rerunning must not replace the token or the master key
sudo sed -i 's/^# \(\[web_ui\]\|listen = \)/\1/' config/jolang.toml
docker compose up -d
wait_healthy

creds="$(admin key create smoke --create-bucket)"
AWS_ACCESS_KEY_ID="$(sed -n 's/^Access key ID: *//p' <<<"$creds")"
AWS_SECRET_ACCESS_KEY="$(sed -n 's/^Secret access key: *//p' <<<"$creds")"
export AWS_ACCESS_KEY_ID AWS_SECRET_ACCESS_KEY AWS_DEFAULT_REGION=jolang

head -c 30000000 /dev/urandom > big
aws s3 mb s3://smoke
aws s3 cp --quiet big s3://smoke/big
same
admin scrub
snapshot="$(admin snapshot | sed -n 's/^ *"path": "\(.*\)",*$/\1/p')"
jar="$(. ./admin.env && curl -s -c - -o /dev/null --data-urlencode "token=$JOLANG_ADMIN_TOKEN" http://127.0.0.1:39204/ui/login)"
grep -q "All data is intact" <<<"$(curl -s -b - http://127.0.0.1:39204/ui/ <<<"$jar")" || { echo "FAIL: web UI"; exit 1; }
echo "ok: upload, download, scrub, snapshot, web UI"

aws s3 rm --quiet s3://smoke/big
docker compose stop
grep -q 'jolang stopped' <<<"$(docker compose logs 2>&1)" || { echo "FAIL: no clean shutdown"; exit 1; }
docker run --rm --network none -v "$PWD/config:/etc/jolang:ro" -v "$PWD/data:/var/lib/jolang" "$1" restore-snapshot "$snapshot"
docker compose start
wait_healthy
same
admin scrub
echo "ok: clean stop, restore, restart"

# Disaster: everything on the server is lost except what the runbook says to
# keep elsewhere: the master key, the backup and its password.
mkdir offsite
cat > backup.env <<ENV
RESTIC_REPOSITORY=/offsite
RESTIC_PASSWORD=smoke-test
ENV
chmod 600 backup.env
echo "BACKUP_DOCKER_ARGS='-v $work/offsite:/offsite'" >> .env
bash backup.sh --check
head -c 5000000 /dev/urandom > second
aws s3 cp --quiet second s3://smoke/second
bash backup.sh # incremental, into the existing repository
if RESTIC_OUT="$(sed -i 's/smoke-test/wrong/' backup.env; bash backup.sh 2>&1)"; then
  echo "FAIL: backup with a wrong password succeeded: $RESTIC_OUT"; exit 1
fi
sed -i 's/wrong/smoke-test/' backup.env

if bash restore.sh; then echo "FAIL: restore over a running server"; exit 1; fi
docker compose down -t 45
if bash restore.sh; then echo "FAIL: restore over existing data"; exit 1; fi
sudo cp config/master.key kept.key
sudo rm -rf config data admin.env
mkdir config
sudo mv kept.key config/master.key
bash setup.sh
bash restore.sh
docker compose up -d
wait_healthy
same
aws s3 cp --quiet s3://smoke/second back
cmp second back
admin scrub
echo "ok: off-site backup, recovery on an empty server; the old access key still works"
