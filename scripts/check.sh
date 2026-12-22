#!/bin/sh
# All code and dependency checks. dev.sh runs this in the Go container; a CI
# job would run it directly.
set -eu
: "${GOVULNCHECK:=golang.org/x/vuln/cmd/govulncheck@v1.9.0}"
export GOFLAGS=-mod=readonly

step() { printf '== %s\n' "$*"; }

step gofmt
unformatted=$(gofmt -l .)
[ -z "$unformatted" ] || { echo "needs gofmt:"; echo "$unformatted"; exit 1; }
step "go mod tidy -diff"
go mod tidy -diff
step "go mod verify"
go mod verify
step "go vet"
go vet ./...
step "go test"
go test ./...
step govulncheck
go run "$GOVULNCHECK" ./...
step "module allowlist"
scripts/check-deps.sh
