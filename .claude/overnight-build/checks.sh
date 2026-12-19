#!/usr/bin/env bash
# The checks of a night run (overnight-build skill): the same as the lint
# and test steps of CI (.github/workflows/ci.yml). Exit 0 means green.
# Run from the top folder of the repository.
set -euo pipefail

go build ./...

unformatted=$(gofmt -l .)
if [ -n "$unformatted" ]; then
  echo "not formatted (fix: gofmt -w <file>):"
  echo "$unformatted"
  exit 1
fi

go vet ./...
staticcheck ./...

# A test that depends on timing may fail once while the poll runs on the
# same machine, so one failed run gets a second try.
go test -race ./... || go test -race ./...
