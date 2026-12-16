.PHONY: build test cover lint vuln check

VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)

build:
	go build -trimpath -ldflags "-s -w -X main.version=$(VERSION)" -o bin/jolang ./cmd/jolang

test:
	go test ./...

cover:
	bash scripts/cover.sh

lint:
	golangci-lint run ./...

vuln:
	GOTOOLCHAIN="$$(go env GOVERSION)" go run golang.org/x/vuln/cmd/govulncheck@v1.11.0 ./...

check: lint cover vuln
