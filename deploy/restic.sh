# Sourced by backup.sh and restore.sh: runs restic in a container, with the
# data directory at /data and the repository and credentials of backup.env.
if [ -f .env ]; then set -a; . ./.env; set +a; fi
[ -f backup.env ] || { echo "backup.env is missing: copy backup.env.example and fill it in" >&2; exit 1; }
if [ -n "$(find backup.env -perm /077)" ]; then
  echo "backup.env holds secrets: run chmod 600 backup.env" >&2
  exit 1
fi
restic_image="restic/restic:0.20.0@sha256:93999df80d4ac6cb148e82d2ef1fe6a81996f17ff535e772723538211b31555a"
restic_data=ro # restore.sh needs rw

restic() {
  # BACKUP_DOCKER_ARGS: extra docker options, for example to mount a disk.
  # shellcheck disable=SC2086
  docker run --rm --hostname jolang --env-file backup.env --memory 512m \
    -v "$PWD/data:/data:$restic_data" -v jolang-restic-cache:/root/.cache/restic \
    ${BACKUP_DOCKER_ARGS:-} "$restic_image" "$@"
}
