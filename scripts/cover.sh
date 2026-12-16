#!/usr/bin/env bash
# Runs every test and fails when a package under internal/ has no tests or
# less statement coverage than COVERAGE_MIN (default 85).
#
# The race detector needs cgo; it is enabled whenever cgo is available
# (always in CI on Linux) and skipped with a warning otherwise.
set -euo pipefail

min="${COVERAGE_MIN:-85}"
race=()
if [ "$(go env CGO_ENABLED)" = "1" ]; then
  race=(-race)
else
  echo "warning: cgo disabled, running without -race" >&2
fi

out="$(mktemp)"
trap 'rm -f "$out"' EXIT

go test "${race[@]}" -cover ./... | tee "$out"

awk -v min="$min" '
  # A package without tests prints "[no test files]" (Go < 1.22) or a bare
  # coverage line without "ok" (Go >= 1.22). Contract-test helper packages
  # (names ending in "test") are exercised by other packages and are exempt.
  ($2 ~ /\/internal\// && /no test files/) || ($1 ~ /\/internal\// && /coverage:/) {
    pkg = ($1 ~ /\/internal\//) ? $1 : $2
    if (pkg ~ /test$/) next
    printf "FAIL %s has no tests\n", pkg; bad = 1; next
  }
  $1 == "ok" && $2 ~ /\/internal\// {
    pct = ""
    for (i = 1; i <= NF; i++) if ($i == "coverage:") pct = $(i + 1)
    sub("%", "", pct)
    if (pct == "" || pct + 0 < min) {
      printf "FAIL %s coverage %s%% is below %s%%\n", $2, pct, min; bad = 1
    }
  }
  END {
    if (!bad) printf "coverage OK: every internal package is at %s%% or more\n", min
    exit bad
  }
' "$out"
