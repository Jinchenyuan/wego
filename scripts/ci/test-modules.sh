#!/usr/bin/env bash
# Run inside one Go module. Nested modules have their own matrix entries.
set -euo pipefail
export GOWORK=off
go mod tidy -diff
go mod verify
go vet ./...
go test -race -count=1 ./...
