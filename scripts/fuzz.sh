#!/usr/bin/env bash
# Runs every fuzz target for FUZZTIME (default 30s). Seed corpora also run
# in the normal test suite; this explores beyond them.
# Usage: fuzz.sh [TARGET]   (default: all of them, one after another)
set -euo pipefail
fuzztime="${FUZZTIME:-30s}"
only="${1:-}"
ran=0
for pkg in $(go list ./internal/...); do
  for target in $(go test -list '^Fuzz' "$pkg" | grep '^Fuzz' || true); do
    [ -z "$only" ] || [ "$only" = "$target" ] || continue
    ran=$((ran + 1))
    echo "== $pkg $target ($fuzztime)"
    go test -run='^$' -fuzz="^${target}\$" -fuzztime="$fuzztime" "$pkg"
  done
done
[ "$ran" -gt 0 ] || { echo "no fuzz target named $only" >&2; exit 1; }
