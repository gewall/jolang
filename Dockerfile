# syntax=docker/dockerfile:1
FROM golang:1.27.5-alpine@sha256:8a75a689dd0c842764e6df05ff6d8a06fd2c2824f3668352f747bef28e6b39fa AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd ./cmd
COPY internal ./internal
ARG VERSION=dev
RUN CGO_ENABLED=0 go build -trimpath -ldflags "-s -w -X main.version=${VERSION}" -o /jolang ./cmd/jolang

# No shell, no package manager; runs as uid 65532 (nonroot).
FROM gcr.io/distroless/static-debian13:nonroot@sha256:8ce6dd87e9823c5b48dcfb2c8604714ccb351ce59607327bcc4957448da279b5
COPY --from=build /jolang /usr/local/bin/jolang
ENV JOLANG_CONFIG=/etc/jolang/jolang.toml
EXPOSE 3900 3903 3904
ENTRYPOINT ["/usr/local/bin/jolang"]
CMD ["server"]
