#!/usr/bin/env bash
# Runs every fuzz target for FUZZTIME (default 30s). Seed corpora also run
# in the normal test suite; this explores beyond them.
set -euo pipefail
fuzztime="${FUZZTIME:-30s}"
for pkg in $(go list ./internal/...); do
  for target in $(go test -list '^Fuzz' "$pkg" | grep '^Fuzz' || true); do
    echo "== $pkg $target ($fuzztime)"
    go test -run='^$' -fuzz="^${target}\$" -fuzztime="$fuzztime" "$pkg"
  done
done
