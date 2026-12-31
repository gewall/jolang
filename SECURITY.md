# Security policy

jolang stores other people's data, so security reports are handled before
any feature work.

## Reporting a vulnerability

**Do not open a public issue.** Report privately through GitHub:
[Report a vulnerability](https://github.com/gewall/jolang/security/advisories/new).

Please include:

- the jolang version (`jolang version`) or commit,
- what an attacker can do and what they need (network access, a valid key...),
- steps or a proof of concept to reproduce it.

You can expect an acknowledgement within 7 days. Once a fix is ready, a patch
release and a GitHub Security Advisory are published, crediting you unless you
prefer otherwise.

## Supported versions

The latest minor release receives security fixes, as does `main`.

## Scope

In scope: anything reachable through the S3 API, the Admin API or the web UI, the on-disk
format, and the release artifacts. Out of scope: attacks that need root on the
host, and denial of service from traffic volume alone (put jolang behind a
reverse proxy with rate limits).
