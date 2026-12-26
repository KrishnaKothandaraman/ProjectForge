#!/bin/sh
# Runs the tests with race detection and requires 90% coverage of handwritten
# code. Generated code and the test-only fake are not counted.
set -eu
cd "$(dirname "$0")"
profile=$(mktemp)
trap 'rm -f "$profile" "$profile.own"' EXIT
go test -race -coverpkg=./... -coverprofile="$profile" ./...
grep -vE '/gen/|/fakeclaude/' "$profile" >"$profile.own"
go tool cover -func="$profile.own" | awk '/^total:/ { print; if ($3 + 0 < 90) { print "coverage is below 90%"; exit 1 } }'
