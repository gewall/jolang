# jolang

[![ci](https://github.com/gewall/jolang/actions/workflows/ci.yml/badge.svg)](https://github.com/gewall/jolang/actions/workflows/ci.yml)

jolang is a single-node, S3-compatible object storage server written in Go.
It is one binary with a small footprint, built to run on a modest VPS and to
be used by any S3 client: the AWS CLI, the AWS SDKs, rclone.

Security and durability come before features:

- an object is only visible once its data is safely on disk;
- secrets never leave the server in plain text;
- every change must pass race, fuzz and vulnerability checks.

- [Status](#status)
- [Features](#features)
- [Quick start](#quick-start)
- [Using S3 clients](#using-s3-clients)
- [Keys, buckets and access](#keys-buckets-and-access)
- [Operations](#operations)
- [Backup and restore](#backup-and-restore)
- [Deploying on a VPS](#deploying-on-a-vps)
- [Configuration](#configuration)
- [Development](#development)

## Status

**Phase 4 of 4: hardening, on the way to v1.0.**

| Phase | Scope | State |
| --- | --- | --- |
| 0 | Config, HTTP server, S3 router, XML errors, CI | done |
| 1 | Buckets, objects, listing, SigV4 and presigned URLs, bbolt metadata, block store, sealed secrets | done |
| 2 | Multipart, aws-chunked uploads, checksums, copy, virtual-host style, limits, fuzzing | done |
| 3 | Admin API, garbage collection, scrub, snapshots, audit log, Prometheus metrics | done |
| 4 | Hardening: crash testing, long fuzzing, security review, off-site backups, v1.0 | in progress |

After v1.0: multi-node cluster, static website hosting and CORS,
lifecycle rules, encryption at rest, object tagging.

## Features

**S3 API**

| Area | Operations |
| --- | --- |
| Buckets | `ListBuckets`, `CreateBucket`, `HeadBucket`, `DeleteBucket`, `GetBucketLocation` |
| Objects | `PutObject`, `GetObject` (ranges, `partNumber`, conditional headers), `HeadObject`, `DeleteObject`, `DeleteObjects`, `CopyObject` |
| Listing | `ListObjects`, `ListObjectsV2`, `ListMultipartUploads`, `ListParts` |
| Multipart | `CreateMultipartUpload`, `UploadPart`, `UploadPartCopy`, `CompleteMultipartUpload`, `AbortMultipartUpload` |

- **Authentication:** AWS Signature V4, either in the header or as a
  presigned URL (valid for up to 7 days).
- **Upload formats:** aws-chunked uploads, signed and unsigned, with trailing
  checksums.
- **Checksums:** CRC32, CRC32C, CRC64NVME, SHA-1 and SHA-256.
- **Addressing:** path-style (`https://s3.example.com/bucket/key`) and
  virtual-host style (`https://bucket.s3.example.com/key`).
- **Size limits:** objects up to 5 GiB in a single PUT, and up to 10,000 parts
  of 5 GiB each with multipart.

Not supported: versioning, bucket policies and ACLs, CORS, lifecycle rules,
server-side encryption, tagging, object lock. Requests for them get a clean
`NotImplemented` error. They are never silently ignored.

**Storage**

- **Blocks:** data is split into blocks of up to 1 MiB, named by their BLAKE3
  hash. Identical blocks are stored once.
- **Small objects:** objects of 3 KiB or less are kept inline in the metadata.
- **Write path:**
  1. A block is written to a temporary file, fsynced, renamed into place, and
     its directory is fsynced.
  2. The metadata (bbolt) is committed last.
  
  A crash therefore never exposes a half-written object.
- **Secrets:** access key secrets are sealed with a master key kept outside
  the data directory.

**Operations**

- **Web UI** (optional) for files, buckets, access keys, grants and maintenance.
- **Admin API** on its own port, protected by a bearer token. The server
  stores only the token's SHA-256.
- **Background maintenance:**
  - garbage collection of unreferenced blocks;
  - scrub, which checks every block against its hash;
  - online snapshots of the metadata.
- **Audit and metrics:** every request is logged with the access key that
  made it, and Prometheus metrics are served at `/metrics`.
- **Request limits:** a rate limit per access key, a cap on concurrent
  requests, and timeouts for slow or stalled clients.
- **Full disk:** uploads are refused with `507 InsufficientStorage` while less
  than 5% of the disk is free, so deletes and garbage collection keep working.

## Quick start

Build jolang (requires Go 1.27 or newer; `make build` does the same with a
version stamp):

```sh
go build -o bin/jolang ./cmd/jolang
```

The steps below are for Linux or macOS. On Windows, use paths like
`C:/jolang/data` in the config.

1. Create a config. `data_dir` and `master_key_file` must be absolute paths,
   and the master key must live outside `data_dir`:

   ```sh
   cp jolang.example.toml jolang.toml
   # edit jolang.toml, for example:
   #   data_dir        = "/home/me/jolang/data"
   #   master_key_file = "/home/me/jolang/master.key"
   ```

2. Create the data directory and the master key:

   ```sh
   ./bin/jolang init
   ```

3. Create an admin token. The command prints the token once, and a
   `token_sha256 = "..."` line:

   ```sh
   ./bin/jolang admin-token
   ```

   Put the `token_sha256` line in the `[admin_api]` section of `jolang.toml`,
   then export the token for the CLI:

   ```sh
   export JOLANG_ADMIN_TOKEN=...
   ```

4. Start the server. It serves the S3 API on `127.0.0.1:3900` and the Admin
   API on `127.0.0.1:3903`:

   ```sh
   ./bin/jolang server
   ```

5. In another terminal (with `JOLANG_ADMIN_TOKEN` set), create an access key.
   Its secret is printed only once:

   ```sh
   ./bin/jolang key create laptop --create-bucket
   ```

6. Use it from any S3 client:

   ```sh
   export AWS_ACCESS_KEY_ID=JK... AWS_SECRET_ACCESS_KEY=... AWS_DEFAULT_REGION=jolang
   aws --endpoint-url http://127.0.0.1:3900 s3 mb s3://photos
   aws --endpoint-url http://127.0.0.1:3900 s3 cp picture.jpg s3://photos/
   aws --endpoint-url http://127.0.0.1:3900 s3 ls s3://photos/
   ```

The config path defaults to `./jolang.toml`. Use `-c PATH` or the
`JOLANG_CONFIG` variable to choose another file. Unknown keys in the file are
rejected, so a typo never silently disables a setting.

## Using S3 clients

The region is the `region` value from the config (`jolang` by default).
Clients must sign their requests for that region.

**AWS CLI.** Add a profile to `~/.aws/config`:

```ini
[profile jolang]
region = jolang
endpoint_url = https://s3.example.com
```

Put the key in `~/.aws/credentials`:

```ini
[jolang]
aws_access_key_id = JK...
aws_secret_access_key = ...
```

Then use the profile:

```sh
aws --profile jolang s3 sync ./backup s3://backup/laptop/
aws --profile jolang s3 presign s3://photos/picture.jpg --expires-in 3600
```

**rclone** (`rclone config`, or `~/.config/rclone/rclone.conf`):

```ini
[jolang]
type = s3
provider = Other
access_key_id = JK...
secret_access_key = ...
region = jolang
endpoint = https://s3.example.com
force_path_style = true
```

```sh
rclone sync ./photos jolang:photos --progress
```

**AWS SDK for Go v2:**

```go
cfg, _ := config.LoadDefaultConfig(ctx, config.WithRegion("jolang"))
client := s3.NewFromConfig(cfg, func(o *s3.Options) {
	o.BaseEndpoint = aws.String("https://s3.example.com")
	o.UsePathStyle = true // or false, when root_domain is configured
})
```

Other SDKs work the same way: set the endpoint and the region, and turn on
path-style addressing unless virtual-host style is set up (see
[`root_domain`](#virtual-host-style)).

## Keys, buckets and access

Access is denied unless it was granted.

- **Bucket creation:** a key created with `--create-bucket` may create
  buckets, and owns every bucket it creates.
- **Other keys:** they need a grant on each bucket they use.
  - `read`: get and list objects.
  - `write`: put and delete objects.
  - `owner`: delete the bucket.

```sh
jolang key create backup-job                 # a key that cannot create buckets
jolang bucket create backup --owner JK...    # a bucket owned by another key
jolang bucket allow backup --key JK... --read --write
jolang bucket deny backup --key JK...        # revoke every permission
jolang bucket list                           # buckets, owners and grants
jolang key list
jolang key delete JK...                      # also revokes all its grants
```

These commands call the Admin API of the running server. They read the token
from `JOLANG_ADMIN_TOKEN`, never from a flag, so it stays out of shell history
and process listings. By default they connect to `admin_api.listen` from the
config; `--admin-url http://host:3903` points them elsewhere.

## Operations

### Commands

| Command | What it does |
| --- | --- |
| `jolang server` | Run the S3 API, the Admin API and background maintenance |
| `jolang init` | Create the data directory and the master key (safe to rerun) |
| `jolang admin-token` | Generate an admin token and the hash to configure |
| `jolang key create\|list\|delete` | Manage access keys |
| `jolang bucket create\|list\|allow\|deny` | Manage buckets and grants |
| `jolang status` | Show the version, uptime, record counts and the last maintenance runs |
| `jolang gc [--sweep]` | Collect garbage now |
| `jolang scrub` | Verify every block now; exits non-zero if it finds damage |
| `jolang snapshot` | Snapshot the metadata now |
| `jolang restore-snapshot PATH` | Replace the metadata with a snapshot (server stopped) |
| `jolang version` | Print the version |

### Background maintenance

The server runs these jobs on its own, one at a time:

| Job | Default interval | What it does |
| --- | --- | --- |
| Garbage collection | 1h | Deletes blocks that have been unreferenced for longer than `gc_grace` (24h by default, at least 1h). Space from deleted or overwritten objects and aborted uploads is reclaimed here. |
| Sweep | 24h | Also walks every block file, to find orphans left by an interrupted upload. |
| Scrub | 168h | Re-reads every block and checks its hash, limited to `scrub_rate_mib` (50 MiB/s), and checks that every referenced block exists. |
| Snapshot | 24h | Copies `meta.db` to `data_dir/snapshots/` without stopping writes, and keeps the newest `snapshot_keep` (7). |

The grace period protects uploads that are still in flight: a block is never
deleted while a client could still be writing an object that needs it. Blocks
of deleted objects get the same grace period, counted from the delete, so a
backup in progress or a recent snapshot still finds them.

Set an interval to `0` to turn that job off. To run a job right away, use the
matching command (`jolang gc`, `jolang scrub`, `jolang snapshot`).

### Web UI

The web UI manages files, buckets, access keys, grants and maintenance from a
browser: browse folders, upload by dragging files or folders in, download and
delete. Files over 5 GiB need an S3 client. It is off by default. To turn it on:

```toml
[web_ui]
listen = "127.0.0.1:3904"
s3_url = "https://s3.example.com"   # shown in client setup instructions
```

Open `http://127.0.0.1:3904/ui/` and sign in with the admin token. On a remote
server, reach it through an SSH tunnel (`ssh -L 3904:127.0.0.1:3904 user@vps`),
or [publish it through nginx](#publishing-the-web-ui).

- **Sessions** end after an hour without activity, after 12 hours, or when
  the server restarts.
- **Wrong tokens:** an address is blocked for 10 minutes after 10 of them.
- **Admin token:** with the UI on, whoever holds it can read and delete every
  stored file, not only manage keys.
- **Audit:** sign-ins, changes, uploads and downloads are logged as `msg="web ui"` lines.
- **Stored files:** while the UI is on, S3 responses carry
  `Content-Security-Policy: sandbox`, so a stored HTML file cannot act with
  your session. S3 clients are unaffected, but browsers do not run scripts in
  stored pages, and some do not preview PDFs.

### Admin API

Only `/health` and `/metrics` are open. Every `/v1` endpoint needs the
`Authorization: Bearer <token>` header. Without a configured `token_sha256`,
`/v1` answers `403`.

| Method and path | Purpose |
| --- | --- |
| `GET /health` | Liveness check, no token needed |
| `GET /metrics` | Prometheus metrics, no token needed |
| `GET /v1/status` | Version, uptime, record counts, last maintenance runs |
| `GET`, `POST /v1/keys` | List or create access keys |
| `DELETE /v1/keys/{id}` | Delete a key and its grants |
| `GET`, `POST /v1/buckets` | List or create buckets |
| `PUT`, `DELETE /v1/buckets/{name}/grants/{key}` | Grant or revoke access |
| `POST /v1/maintenance/gc[?sweep=true]`, `/scrub`, `/snapshot` | Run a job now |

```sh
curl -s -H "Authorization: Bearer $JOLANG_ADMIN_TOKEN" http://127.0.0.1:3903/v1/status
```

Keep the Admin API on localhost or a private network. It is plain HTTP and
must never be exposed to the internet.

### Logs, audit trail and metrics

The server logs to stderr, in text or JSON (`[log] format`).

- **S3 requests:** every request writes one line with its operation, status,
  duration, bytes and `access_key`.
- **Admin requests:** they write `msg=admin` lines with the method, path and
  status.

Together these lines are the audit trail: who did what, and when. Behind a
reverse proxy, `remote` is the proxy's address, so the proxy's own access log
shows the client IP.

`/metrics` exposes:

- request counters and latency histograms (`jolang_s3_requests_total`,
  `jolang_s3_request_duration_seconds`);
- bytes in and out;
- the results of GC, scrub and snapshot runs;
- record counts (`jolang_objects`, `jolang_gc_queue_blocks`, …);
- the usual Go and process metrics.

Worth alerting on:

- `jolang_scrub_corrupt_blocks` or `jolang_scrub_missing_blocks` above zero;
- `jolang_snapshot_last_success_timestamp_seconds` older than two days;
- `jolang_disk_free_bytes` below 10% of `jolang_disk_size_bytes`: uploads stop
  at 5%.

## Backup and restore

jolang runs on a single node: without an off-site backup, a dead disk means
the data is gone. With Docker, [`deploy/backup.sh`](deploy/backup.sh) does all
of this; see [Off-site backups](#off-site-backups). This section explains what
a backup consists of.

The data directory looks like this:

```
data_dir/
  meta.db        metadata: buckets, keys, objects, block references
  blocks/        content-addressed blocks, never modified once written
  snapshots/     consistent copies of meta.db
  tmp/           uploads in progress
```

A complete backup has three parts:

1. **The master key file**, stored apart from the data. Without it, no access
   key works: every key must be recreated and its new secret handed to its
   clients.
2. **A metadata snapshot.** Run `jolang snapshot` and copy the newest
   `snapshots/meta-*.db`. Never copy a live `meta.db`, because the copy can be
   torn.
3. **The `blocks/` directory**, copied after the snapshot. Blocks never
   change, so an incremental copy (rsync, restic, rclone) is enough.

The block copy must finish within `gc_grace` (24h) of the snapshot. Within
that window, garbage collection cannot remove a block the snapshot still
refers to.

To restore:

```sh
sudo systemctl stop jolang
sudo -u jolang jolang -c /etc/jolang/jolang.toml restore-snapshot /backup/meta-20261222T030000Z.db
sudo systemctl start jolang
jolang scrub
```

`restore-snapshot` does several checks before it replaces anything:

- it checks that the snapshot opens and has the right schema;
- it refuses to run while the server still holds `meta.db`;
- it keeps the old file as `meta.db.before-restore-<time>`.

The server refuses to start when `blocks/` has data but `meta.db` is missing.
Starting with empty metadata would turn every block into garbage.

After a restore:

- **Objects written after the snapshot are gone.** Their blocks become
  orphans, and the next sweep removes them.
- **Run `jolang scrub`.** It reports any block that the restored metadata
  expects but that is missing from disk.

## Deploying on a VPS

This setup puts jolang behind nginx, which terminates TLS. jolang itself
listens only on localhost. Run it either with Docker or natively with
systemd, then [put nginx in front](#nginx).

### Docker

CI publishes `ghcr.io/gewall/jolang` (linux/amd64) from `main` once every test
has passed: `latest`, plus `sha-<commit>` tags to pin. The image has no shell
and runs as an unprivileged user (uid 65532).

Copy the files in [`deploy/`](deploy) to a directory on the server, such as
`~/apps/jolang`, and run:

```sh
bash setup.sh          # config, admin token (saved to admin.env), master key
docker compose up -d
curl -i http://127.0.0.1:3903/health
```

If ports 3900, 3903 and 3904 (web UI) are taken, set `JOLANG_S3_PORT`,
`JOLANG_ADMIN_PORT` and `JOLANG_UI_PORT` in a `.env` file next to `compose.yaml`.

Admin commands run inside the container:

```sh
docker exec --env-file admin.env jolang jolang key create laptop --create-bucket
docker exec --env-file admin.env jolang jolang status
```

To deploy new images automatically, run `auto-pull.sh` from cron. The server
pulls the image, so CI needs no access to it:

```
*/5 * * * * $HOME/apps/jolang/auto-pull.sh >> $HOME/apps/jolang/autopull.log 2>&1
```

Back up `config/master.key` off the server. To restore a snapshot:

```sh
docker compose stop
docker run --rm -v "$PWD/config:/etc/jolang:ro" -v "$PWD/data:/var/lib/jolang" \
  ghcr.io/gewall/jolang restore-snapshot /var/lib/jolang/snapshots/meta-20261222T030000Z.db
docker compose start
```

### Off-site backups

`backup.sh` takes a metadata snapshot and copies it with every block to a
[restic](https://restic.net) repository: encrypted, incremental, and kept for
7 days, 4 weeks and 6 months. The repository can be any storage restic
supports, as long as it is not on the same server.

```sh
cp backup.env.example backup.env && chmod 600 backup.env
# edit backup.env: repository, its credentials, and a long random RESTIC_PASSWORD
bash backup.sh --check
```

Then run it daily from cron, and look at the log now and then. Failures are
logged as lines with `FAIL`:

```
30 19 * * * $HOME/apps/jolang/backup.sh >> $HOME/apps/jolang/backup.log 2>&1
```

Keep these two in a password manager, **not** on the server only:

- `RESTIC_PASSWORD`: without it the backup cannot be decrypted;
- `config/master.key`: without it no access key works after a recovery. The
  backup leaves it out on purpose.

#### Recovery on a new server

CI runs exactly these steps for every change.

1. Copy the files of `deploy/` to the new server, with your `backup.env`.
2. Put the original master key in place, then create the rest of the config:

   ```sh
   mkdir config && cp /safe/place/master.key config/
   bash setup.sh          # keeps the master key, creates a new admin token
   ```

3. Restore the newest backup and start:

   ```sh
   bash restore.sh        # or: restore.sh <restic snapshot ID>
   docker compose up -d
   docker exec --env-file admin.env jolang jolang scrub
   ```

   The scrub must report no corrupt and no missing block.
4. Point DNS at the new server and set up [nginx](#nginx). Clients keep their
   access keys.

Practise this once a quarter on a spare machine. A backup that was never
restored is a guess.

### Native install with systemd

#### 1. Install the binary

On your machine, build for the server:

```sh
GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go build -trimpath -ldflags "-s -w" -o jolang ./cmd/jolang
scp jolang user@vps:/tmp/
```

On the VPS, install it and create a system user, the config directory and the
data directory:

```sh
sudo install -m 0755 /tmp/jolang /usr/local/bin/jolang
sudo useradd --system --home /var/lib/jolang --shell /usr/sbin/nologin jolang
sudo install -d -o jolang -g jolang -m 0700 /etc/jolang /var/lib/jolang
```

#### 2. Configure

Create `/etc/jolang/jolang.toml` from `jolang.example.toml`. The defaults
already point at `/var/lib/jolang` and `/etc/jolang/master.key`.

```sh
sudo install -o jolang -g jolang -m 0600 jolang.example.toml /etc/jolang/jolang.toml
sudo -u jolang jolang -c /etc/jolang/jolang.toml init
jolang admin-token
sudoedit /etc/jolang/jolang.toml   # add the token_sha256 line under [admin_api]
```

- Store the admin token in your password manager.
- Back up `/etc/jolang/master.key` somewhere other than the VPS.
- Only the `jolang` user can read the config. When you run admin commands as
  yourself, give them the Admin API address instead, for example
  `alias jolang='jolang --admin-url http://127.0.0.1:3903'`, with
  `JOLANG_ADMIN_TOKEN` exported.

#### 3. Run the service

`/etc/systemd/system/jolang.service`:

```ini
[Unit]
Description=jolang S3-compatible object storage
After=network-online.target
Wants=network-online.target

[Service]
User=jolang
Group=jolang
Environment=JOLANG_CONFIG=/etc/jolang/jolang.toml
ExecStart=/usr/local/bin/jolang server
Restart=on-failure
TimeoutStopSec=60
LimitNOFILE=65536

NoNewPrivileges=yes
ProtectSystem=strict
ProtectHome=yes
PrivateTmp=yes
PrivateDevices=yes
ReadWritePaths=/var/lib/jolang
ReadOnlyPaths=/etc/jolang
RestrictAddressFamilies=AF_INET AF_INET6 AF_UNIX
CapabilityBoundingSet=
SystemCallFilter=@system-service

[Install]
WantedBy=multi-user.target
```

```sh
sudo systemctl daemon-reload
sudo systemctl enable --now jolang
journalctl -u jolang -f
curl -s http://127.0.0.1:3903/health
```

On `SIGTERM`, jolang stops accepting requests and lets running ones finish,
for up to `limits.shutdown_timeout` (30s). Keep `TimeoutStopSec` above that.

### nginx

Point a DNS record (for example `s3.example.com`) at the VPS and get a
certificate, for instance with `certbot --nginx -d s3.example.com`. Then add
this server block:

```nginx
server {
    listen 443 ssl;
    server_name s3.example.com;

    ssl_certificate     /etc/letsencrypt/live/s3.example.com/fullchain.pem;
    ssl_certificate_key /etc/letsencrypt/live/s3.example.com/privkey.pem;

    # Objects can be large: let jolang enforce its own limits, and stream
    # bodies instead of spooling them to disk.
    client_max_body_size    0;
    proxy_request_buffering off;
    proxy_buffering         off;

    location / {
        proxy_pass http://127.0.0.1:3900;
        proxy_http_version 1.1;
        # SigV4 signs the Host header: pass it through unchanged.
        proxy_set_header Host $host;
        proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;
        proxy_set_header X-Forwarded-Proto $scheme;
        proxy_read_timeout 300s;
        proxy_send_timeout 300s;
    }
}
```

Requirements for this block:

- **Keep `proxy_set_header Host $host`.** Clients sign the `Host` header, and
  the signature must still match when the request reaches jolang.
- **Do not rewrite or drop other headers.** The same applies to any other
  signed header.

Reload nginx with `sudo nginx -t && sudo systemctl reload nginx`. Clients can
then use `https://s3.example.com` as their endpoint.

The firewall only needs 22, 80 and 443 open. Ports 3900 and 3903 stay bound
to localhost.

### Publishing the web UI

The UI can share the S3 domain: `ui` is too short to be a bucket name, so
`/ui/` never hides one. Add this next to `location /`:

```nginx
    location /ui/ {
        proxy_pass http://127.0.0.1:3904;
        proxy_set_header Host $host;
        proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;
        proxy_set_header X-Forwarded-Proto $scheme;
        # Uploads up to 5 GiB, streamed; jolang limits everything else itself.
        client_max_body_size    5g;
        proxy_http_version      1.1;
        proxy_request_buffering off;
        proxy_buffering         off;
        proxy_read_timeout      300s;
        proxy_send_timeout      300s;
    }
```

Anyone who gets the admin token can then sign in from anywhere. If you always
connect from the same addresses, add `allow <address>; deny all;`.

### Virtual-host style

To serve `https://photos.s3.example.com/key` as well:

1. Set `root_domain = "s3.example.com"` under `[s3_api]`.
2. Add a wildcard DNS record `*.s3.example.com`.
3. Add `*.s3.example.com` to `server_name`.
4. Get a wildcard certificate, which requires the DNS-01 challenge.

Path-style requests keep working.

### Monitoring

Scrape `http://127.0.0.1:3903/metrics` from a Prometheus on the same host, or
through an SSH tunnel. Use `/health` for uptime checks.

### Upgrading a native install

1. Run `jolang snapshot`.
2. Replace `/usr/local/bin/jolang`.
3. Run `sudo systemctl restart jolang`.

The metadata schema version is stored in `meta.db`. A binary refuses to open
a database written by a newer schema, so rolling back to an older binary
fails loudly instead of corrupting data. If an upgrade has to be undone,
restore the snapshot taken before it.

## Configuration

All settings, with their defaults and explanations, are in
[`jolang.example.toml`](jolang.example.toml):

| Section | What it configures |
| --- | --- |
| top level | `data_dir`, `master_key_file`, `region` |
| `[s3_api]` | `listen`, `root_domain` |
| `[admin_api]` | `listen`, `token_sha256` |
| `[web_ui]` | `listen`, `s3_url` |
| `[maintenance]` | intervals, grace period, scrub rate, snapshot retention |
| `[limits]` | timeouts, header size, body idle timeout, per-key rate limit |
| `[log]` | level and format |

## Development

```sh
go test ./...          # unit and integration tests
bash scripts/cover.sh  # tests with -race (when cgo is available) and the 85% coverage gate
golangci-lint run      # lint, including gosec and the package layering rules
bash scripts/fuzz.sh   # fuzz the parsers (30s per target by default)
bash scripts/gate.sh   # end to end: AWS CLI 5 GiB round trip, rclone 10k files, memory ceiling
bash scripts/image-smoke.sh IMAGE  # setup, upload, restore, backup and recovery with a built image
go test ./test/crash -v -rounds 1000 -timeout 60m  # SIGKILL the server 1000 times under load
```

`make check` runs lint, coverage and govulncheck.

The code is layered, and imports flow one way:

```
cmd/jolang  →  adapters (s3api, adminapi, webui)  →  services (object, bucket, keys, maintenance)  →  domain (meta, block)
```

Rules every change follows:

- **Interfaces:** services depend on small interfaces that they declare
  themselves. `cmd/jolang` is the only place that wires concrete
  implementations together, and a lint rule enforces the layering.
- **Tests:** every service and every piece of business logic ships with unit
  tests in the same change. They are table-driven, use hand-written in-memory
  fakes, and cover failure paths and durability invariants.
- **Coverage:** every package under `internal/` keeps at least 85% statement
  coverage.

### Crash testing

CI kills a running server 1000 times, at random moments, while clients upload,
overwrite, copy, delete and assemble multipart uploads, and while garbage
collection runs. After each restart, every acknowledged write must be there
with the right content, and the metadata must match the blocks exactly.

Killing a process does not simulate a power loss, because the kernel still
writes out what it holds. For that, unit tests check that files and their
directories are fsynced before the metadata commit.

### Releases

1. Fuzz every parser for 24 hours: `gh workflow run fuzz-long.yml`.
2. Once CI is green on `main`, push a tag: `git tag -a v1.0.0 -m v1.0.0 && git push origin v1.0.0`.

The release holds static Linux binaries, an SBOM, `SHA256SUMS` and signed
provenance. To check a download:

```sh
sha256sum --check --ignore-missing SHA256SUMS
gh attestation verify jolang-v1.0.0-linux-amd64 --repo gewall/jolang
```

## Security

See [SECURITY.md](SECURITY.md) to report a vulnerability privately.

## License

[MIT](LICENSE)
