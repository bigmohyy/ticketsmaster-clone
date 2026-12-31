# syntax=docker/dockerfile:1
#
# One image holding every program (docs/api-design.md 7.5, H1 A): api,
# worker, fakepay, orgadmin, goose (the migrations) and healthcheck (for
# Docker's health checks). Each service picks its program with `command:`,
# e.g. ["/app/api"]. Built by loadtest/compose.yaml, and by CI's checks job
# (not pushed anywhere).
#
#   docker build -t ticketsmaster:local .

# --- Build ---------------------------------------------------------------
FROM golang:1.27.5-alpine AS build
# git: go build stamps the commit buildinfo.Version reads (H3 A: .git is in
# the build context).
RUN apk add --no-cache git
WORKDIR /src

# The modules first, so a code change doesn't download them again.
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download

# goose at go.mod's version, without the drivers of other databases.
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOBIN=/out go install -trimpath -ldflags="-s -w" \
      -tags "no_clickhouse no_libsql no_mssql no_mysql no_sqlite3 no_vertica no_ydb" \
      github.com/pressly/goose/v3/cmd/goose@v3.29.0

COPY . .
# The working tree comes from Windows with CRLF line endings
# (core.autocrlf=true there): without the same setting, git would see every
# file as changed and stamp the version "-dirty". safe.directory: the files
# belong to another user than the build's.
RUN git config --global --add safe.directory /src && git config --global core.autocrlf true
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/ ./cmd/...

# --- Run -----------------------------------------------------------------
# Distroless static (H2 A): CA certificates, time zones and a non-root user,
# no shell, no package manager.
FROM gcr.io/distroless/static-debian12:nonroot
WORKDIR /app
COPY --from=build /out/ /app/
COPY db/migrations /app/db/migrations
COPY db/fakepay/migrations /app/db/fakepay/migrations
USER nonroot:nonroot
CMD ["/app/api"]
