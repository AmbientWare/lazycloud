#!/bin/sh
# The format, lint and generated-code checks of each part of the repo. CI runs
# these same commands, one part per workflow.
#
# Usage: ./check.sh [--fix] [go|python|web|deploy]...
#   Every part by default. --fix regenerates and formats before checking.
#
# Tests are separate: go test -race ./... here and in go/, uv run --group dev
# pytest -x, and bun run test in web/. deploy/local/test-vm.sh runs the ones
# that need a host.
set -eu
cd "$(dirname "$0")"
GOTOOLCHAIN=$(sed -n 's/^toolchain //p' go.mod)
export GOTOOLCHAIN
uv="${UV:-$(command -v uv || echo "$HOME/.local/bin/uv")}"
bun="${BUN:-$(command -v bun || echo "$HOME/.bun/bin/bun")}"

fix=
if [ "${1:-}" = --fix ]; then
  fix=1
  shift
fi
[ $# -gt 0 ] || set -- go python web deploy

# generate runs a command that writes generated code, which has to be current
# already: it stays as the command wrote it, for the next commit.
generate() {
  before=$(git status --porcelain && git diff)
  "$@"
  if [ -z "$fix" ] && [ "$before" != "$(git status --porcelain && git diff)" ]; then
    git --no-pager diff --stat
    echo "stale generated code, now rewritten by: $*" >&2
    exit 1
  fi
}

check_go() {
  generate go generate ./...
  if [ -n "$fix" ]; then
    go mod tidy
    go tool buf format -w
    go tool golangci-lint fmt ./...
    (cd conformance/go && go mod tidy && gofmt -w .)
    (cd go && go mod tidy && go tool -modfile=../go.mod golangci-lint fmt ./...)
  fi
  go mod tidy -diff
  go tool buf format -d --exit-code
  go tool buf lint
  go tool golangci-lint run ./...
  (cd conformance/go && go mod tidy -diff && go vet ./...)
  (cd go && go mod tidy -diff && go tool -modfile=../go.mod golangci-lint run ./...)
}

in_python() { "$uv" run --locked --group dev "$@"; }

check_python() {
  if [ -n "$fix" ]; then "$uv" lock; fi
  profiles=$(sed -n 's/^\[tool\.datamodel-codegen\.profiles\.\(.*\)]$/\1/p' pyproject.toml)
  for profile in $profiles; do
    generate in_python datamodel-codegen --profile "$profile"
  done
  if [ -n "$fix" ]; then
    in_python ruff format python conformance examples
    in_python ruff check --fix python conformance examples
  fi
  in_python ruff format --check python conformance examples
  in_python ruff check python conformance examples
  in_python basedpyright python conformance examples
  # The SDK and runner against the oldest Python they support.
  in_python basedpyright -p pyrightconfig.oldest.json
}

in_web() { (cd web && "$bun" "$@"); }

check_web() {
  in_web install --frozen-lockfile
  generate in_web run apigen
  if [ -n "$fix" ]; then in_web run format; fi
  in_web run format:check
  in_web run lint
  generate in_web run typecheck
}

check_deploy() { deploy/check.sh; }

for part in "$@"; do
  case $part in
    go | python | web | deploy) ;;
    *) echo "usage: $0 [--fix] [go|python|web|deploy]..." >&2; exit 2 ;;
  esac
  echo "== $part"
  "check_$part"
done
echo "all checks passed"
