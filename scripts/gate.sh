#!/usr/bin/env bash
# Release gate: real clients against a real jolang process (Linux).
#
#   1. AWS CLI streams GATE_SIZE_GIB (default 5) GiB from stdin as a
#      multipart upload; the download must hash identically.
#   2. rclone syncs GATE_FILES (default 10000) small files, `rclone check`
#      finds no difference, and a second sync copies nothing.
#   3. Through the Admin API: a scrub finds no damage, a snapshot is taken,
#      and /metrics reports the traffic.
#   4. The server's peak resident memory stays under GATE_MAX_RSS_MB
#      (default 100), it logs no errors, and the audit trail is there.
#
#   5. The release binary is under 30 MB, answers within a second of its
#      start, and uses under 50 MB when idle.
#
# Needs: go, aws (CLI v2), rclone, curl.
set -euo pipefail

size_gib="${GATE_SIZE_GIB:-5}"
files="${GATE_FILES:-10000}"
max_rss_mb="${GATE_MAX_RSS_MB:-100}"
port="${GATE_PORT:-39100}"
admin_port="$((port + 1))"
endpoint="http://127.0.0.1:${port}"
admin="http://127.0.0.1:${admin_port}"

work="$(mktemp -d)"
pid=""
cleanup() {
  if [ -n "$pid" ] && kill -0 "$pid" 2>/dev/null; then kill "$pid"; wait "$pid" || true; fi
  rm -rf "$work"
}
trap cleanup EXIT
step() { printf '\n== %s\n' "$*"; }

step "build and start jolang"
CGO_ENABLED=0 go build -trimpath -ldflags "-s -w" -o "$work/jolang" ./cmd/jolang
size_mb="$(($(stat -c %s "$work/jolang") / 1000000))"
echo "binary: ${size_mb} MB (limit 30 MB)"
[ "$size_mb" -lt 30 ] || { echo "FAIL: binary too large"; exit 1; }
token_out="$("$work/jolang" admin-token)"
JOLANG_ADMIN_TOKEN="$(sed -n 's/^Admin token (shown only now): //p' <<<"$token_out")"
token_hash="$(sed -n 's/^ *token_sha256 = //p' <<<"$token_out")"
export JOLANG_ADMIN_TOKEN
cat > "$work/jolang.toml" <<CONFIG
data_dir = '$work/data'
master_key_file = '$work/keys/master.key'
[s3_api]
listen = '127.0.0.1:${port}'
[admin_api]
listen = '127.0.0.1:${admin_port}'
token_sha256 = ${token_hash}
[maintenance]
scrub_rate_mib = 0
CONFIG
jolang() { "$work/jolang" -c "$work/jolang.toml" "$@"; }
jolang init >/dev/null
# Start the binary itself, not the function: a backgrounded function runs in
# a subshell, and $! would then be that shell instead of the server.
started_ms="$(date +%s%3N)"
"$work/jolang" -c "$work/jolang.toml" server 2>"$work/server.log" &
pid=$!
for _ in $(seq 500); do curl -sf -o /dev/null "$admin/health" && break; sleep 0.02; done
start_ms="$(($(date +%s%3N) - started_ms))"
idle_kb="$(awk '/^VmRSS/ {print $2}' "/proc/$pid/status")"
echo "ready in ${start_ms} ms (limit 1000), idle memory $((idle_kb / 1024)) MB (limit 50)"
[ "$start_ms" -lt 1000 ] || { echo "FAIL: slow start"; exit 1; }
[ "$((idle_kb / 1024))" -lt 50 ] || { echo "FAIL: idle memory over the limit"; exit 1; }
creds="$(jolang key create gate --create-bucket)"
AWS_ACCESS_KEY_ID="$(sed -n 's/^Access key ID: *//p' <<<"$creds")"
AWS_SECRET_ACCESS_KEY="$(sed -n 's/^Secret access key: *//p' <<<"$creds")"
export AWS_ACCESS_KEY_ID AWS_SECRET_ACCESS_KEY AWS_DEFAULT_REGION=jolang
aws() { command aws --endpoint-url "$endpoint" "$@"; }
aws s3 mb s3://gate

step "1. ${size_gib} GiB streamed through the AWS CLI (multipart from stdin)"
start=$SECONDS
head -c "$((size_gib << 30))" /dev/urandom \
  | tee >(sha256sum | cut -c1-64 > "$work/up.sha") \
  | aws s3 cp - s3://gate/big.bin --expected-size "$((size_gib << 30))" --only-show-errors
sleep 1 # let the tee'd hash finish writing
echo "uploaded in $((SECONDS - start))s"
start=$SECONDS
down="$(aws s3 cp s3://gate/big.bin - --only-show-errors | sha256sum | cut -c1-64)"
echo "downloaded in $((SECONDS - start))s"
[ "$down" = "$(cat "$work/up.sha")" ] || { echo "FAIL: downloaded content differs"; exit 1; }
echo "SHA-256 identical: $down"

step "2. rclone sync of ${files} files"
mkdir -p "$work/tree"
python3 - "$work/tree" "$files" <<'EOF'
import os, sys
root, n = sys.argv[1], int(sys.argv[2])
for i in range(n):
    d = os.path.join(root, f"d{i % 100:02d}")
    os.makedirs(d, exist_ok=True)
    with open(os.path.join(d, f"f{i:05d}.bin"), "wb") as f:
        f.write(os.urandom(1 + (i * 7919) % 4096))
EOF
export RCLONE_CONFIG_J_TYPE=s3 RCLONE_CONFIG_J_PROVIDER=Other RCLONE_CONFIG_J_ENDPOINT="$endpoint" \
  RCLONE_CONFIG_J_REGION=jolang RCLONE_CONFIG_J_FORCE_PATH_STYLE=true \
  RCLONE_CONFIG_J_ACCESS_KEY_ID="$AWS_ACCESS_KEY_ID" RCLONE_CONFIG_J_SECRET_ACCESS_KEY="$AWS_SECRET_ACCESS_KEY"
start=$SECONDS
rclone sync "$work/tree" j:gate/tree --transfers 16 --checkers 16
echo "synced in $((SECONDS - start))s"
rclone check "$work/tree" j:gate/tree
copied="$(rclone sync "$work/tree" j:gate/tree --transfers 16 --checkers 16 -v 2>&1 | grep -c ': Copied' || true)"
[ "$copied" -eq 0 ] || { echo "FAIL: a second sync copied $copied files"; exit 1; }
echo "second sync copied nothing"

step "3. maintenance through the Admin API"
start=$SECONDS
jolang scrub
echo "scrubbed in $((SECONDS - start))s, no damage"
jolang snapshot
metrics="$(curl -sf "$admin/metrics")"
grep -q 'jolang_s3_requests_total{op="PutObject",status="2xx"}' <<<"$metrics" || { echo "FAIL: /metrics lacks request counts"; exit 1; }
grep -q '^jolang_objects ' <<<"$metrics" || { echo "FAIL: /metrics lacks record counts"; exit 1; }
echo "metrics: $(grep -c '^jolang_' <<<"$metrics") jolang series"

step "4. resources and logs"
rss_kb="$(awk '/^VmHWM/ {print $2}' "/proc/$pid/status")"
echo "peak resident memory: $((rss_kb / 1024)) MB (limit ${max_rss_mb} MB)"
[ "$((rss_kb / 1024))" -lt "$max_rss_mb" ] || { echo "FAIL: memory over the limit"; exit 1; }
pending="$(aws s3api list-multipart-uploads --bucket gate --query 'length(Uploads || `[]`)' --output text)"
[ "$pending" = "0" ] || { echo "FAIL: $pending multipart uploads left pending"; exit 1; }
if grep -E 'level=ERROR' "$work/server.log"; then echo "FAIL: server logged errors"; exit 1; fi
grep -q 'msg=admin method=POST path=/v1/keys status=201' "$work/server.log" || { echo "FAIL: admin action not audited"; exit 1; }
grep -q "access_key=$AWS_ACCESS_KEY_ID" "$work/server.log" || { echo "FAIL: S3 requests not audited with their key"; exit 1; }

kill -TERM "$pid"
wait "$pid"
pid=""
grep -q 'jolang stopped' "$work/server.log" || { echo "FAIL: no clean shutdown"; exit 1; }
echo
echo "gate passed"
