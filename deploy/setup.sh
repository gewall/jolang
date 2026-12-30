#!/usr/bin/env bash
# Prepares ./config and ./data next to compose.yaml: configuration, admin
# token (saved to admin.env, never printed) and master key. Existing files
# are left untouched, so it is safe to rerun. Needs docker and sudo.
set -euo pipefail
cd "$(dirname "$0")"
umask 077

if [ -f .env ]; then set -a; . ./.env; set +a; fi
image="${JOLANG_IMAGE:-ghcr.io/gewall/jolang:latest}"
uid=65532 # the image's nonroot user

mkdir -p config data
if ! sudo test -f config/jolang.toml; then
  out="$(docker run --rm --network none "$image" admin-token)"
  token="$(sed -n 's/^Admin token (shown only now): //p' <<<"$out")"
  hash="$(sed -n 's/^ *token_sha256 = //p' <<<"$out")"
  [ -n "$token" ] && [ -n "$hash" ] || { echo "could not generate an admin token" >&2; exit 1; }
  printf 'JOLANG_ADMIN_TOKEN=%s\n' "$token" > admin.env
  # Listening on every interface is confined to the container; compose.yaml
  # publishes the ports on the host's localhost only.
  sudo tee config/jolang.toml >/dev/null <<CONFIG
data_dir = "/var/lib/jolang"
master_key_file = "/etc/jolang/master.key"

[s3_api]
listen = "0.0.0.0:3900"

[admin_api]
listen = "0.0.0.0:3903"
token_sha256 = ${hash}

# Browser interface at /ui/ on port 3904. Uncomment to turn it on.
# [web_ui]
# listen = "0.0.0.0:3904"
# s3_url = "https://s3.example.com"
CONFIG
  echo "config created; admin token saved to $PWD/admin.env"
fi
sudo chown -R "$uid:$uid" config
sudo chown "$uid:$uid" data
sudo chmod 700 config data
sudo chmod 600 config/jolang.toml
docker run --rm --network none \
  -v "$PWD/config:/etc/jolang" -v "$PWD/data:/var/lib/jolang" "$image" init
