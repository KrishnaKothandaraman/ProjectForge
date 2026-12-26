#!/bin/sh
# Runs the tests with race detection and requires 90% coverage.
set -eu
cd "$(dirname "$0")"
profile=$(mktemp)
trap 'rm -f "$profile"' EXIT
go test -race -coverpkg=./store,./server -coverprofile="$profile" ./...
go tool cover -func="$profile" | awk '/^total:/ { print; if ($3 + 0 < 90) { print "coverage is below 90%"; exit 1 } }'
