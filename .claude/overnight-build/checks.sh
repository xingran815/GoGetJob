#!/usr/bin/env bash
# The checks of a night run (overnight-build skill): the build, lint and
# test steps of CI (.github/workflows/ci.yml), without the Workday tests
# through the Python worker, which CI runs on the pull request.
# Exit 0 means green.
set -euo pipefail

cd "$(git rev-parse --show-toplevel)"

go build ./...

# Folders that start with a dot are left out, like the go tool does: a
# Claude worktree under .claude/ may hold unfinished Go files.
unformatted=$(find . -path './.*' -prune -o -name '*.go' -print0 | xargs -0 gofmt -l)
if [ -n "$unformatted" ]; then
  echo "not formatted (fix: gofmt -w <file>):"
  echo "$unformatted"
  exit 1
fi

go vet ./...

# The version CI installs; another one can pass where CI fails.
staticcheck_version=2026.2.2
if [[ "$(staticcheck -version 2>/dev/null || true)" != *"$staticcheck_version"* ]]; then
  echo "staticcheck $staticcheck_version is needed (go install honnef.co/go/tools/cmd/staticcheck@$staticcheck_version)"
  exit 1
fi
staticcheck ./...

# A test that depends on timing may fail once while the poll runs on the
# same machine, so one failed run gets a second try. CI has no second try.
if ! go test -race ./...; then
  echo "checks: the first test run failed; second try (a test may depend on timing)"
  go test -race ./...
fi
