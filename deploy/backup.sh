#!/usr/bin/env bash
# Encrypted, incremental off-site backup with restic: a fresh metadata
# snapshot, then every block. Run it daily from cron:
#   30 19 * * * /path/to/jolang/backup.sh >> /path/to/jolang/backup.log 2>&1
#
# Needs backup.env (see backup.env.example). The master key is NOT included:
# keep a copy of config/master.key somewhere else, apart from this backup.
set -euo pipefail
cd "$(dirname "$0")"
. ./restic.sh

exec 9> .backup.lock
flock -n 9 || { echo "$(date -Is) FAIL: another backup is still running" >&2; exit 1; }
trap 'status=$?; [ "$status" -eq 0 ] || echo "$(date -Is) FAIL: backup did not finish (exit $status)" >&2' EXIT

# Tell "no repository yet" (exit 10) from "wrong password" or "no network":
# only the first may create one.
status=0
restic cat config >/dev/null || status=$?
if [ "$status" -eq 10 ]; then
  echo "$(date -Is) creating the repository"
  restic init
elif [ "$status" -ne 0 ]; then
  exit "$status"
fi

# Order matters: the snapshot first, the blocks after it. Blocks it refers to
# are not collected for gc_grace (24h), so the copy below finds all of them.
started=$SECONDS
report="$(docker exec --env-file admin.env "${JOLANG_CONTAINER:-jolang}" jolang snapshot)"
snapshot="$(sed -n 's|^ *"path": ".*/\(meta-[0-9TZ]*\.db\)".*|\1|p' <<<"$report")"
[ -n "$snapshot" ] || { echo "no snapshot in: $report" >&2; exit 1; }

restic backup --quiet --host jolang --tag jolang --group-by host,tags \
  "/data/snapshots/$snapshot" /data/blocks
took=$((SECONDS - started))
if [ "$took" -ge 72000 ]; then
  echo "FAIL: the copy took ${took}s; it must stay well under gc_grace (24h), or blocks can be missing" >&2
  exit 1
fi

restic forget --quiet --host jolang --tag jolang --group-by host,tags \
  --keep-daily 7 --keep-weekly 4 --keep-monthly 6 --prune
# Once a week, read part of the repository back to notice silent damage.
if [ "$(date +%u)" = 7 ] || [ "${1:-}" = --check ]; then
  restic check --quiet --read-data-subset=5%
fi
echo "$(date -Is) backup of $snapshot done in ${took}s"
