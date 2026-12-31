#!/usr/bin/env bash
# Builds the release files into dist/: static Linux binaries, an SBOM and
# SHA-256 checksums. Usage: release.sh VERSION
set -euo pipefail
version="${1:?usage: release.sh VERSION}"
rm -rf dist
mkdir dist
for arch in amd64 arm64; do
  CGO_ENABLED=0 GOOS=linux GOARCH="$arch" go build -trimpath -ldflags "-s -w -X main.version=$version" \
    -o "dist/jolang-$version-linux-$arch" ./cmd/jolang
done
go run github.com/CycloneDX/cyclonedx-gomod/cmd/cyclonedx-gomod@v1.12.0 \
  app -json -licenses -main cmd/jolang -output "dist/jolang-$version.cdx.json" .
(cd dist && sha256sum -- * > SHA256SUMS && cat SHA256SUMS)
