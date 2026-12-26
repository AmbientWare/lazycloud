#!/usr/bin/env bash
# Publishes go/ as one release of the Go SDK's own repository, which `go get`
# reads: a commit of the tree on main and the tag v<version> on it. Running a
# version again finds its tag and changes nothing.
#
# Usage: deploy/publish-go-sdk.sh <version> <repository URL>
set -euo pipefail
version=$1 remote=$2
cd "$(dirname "$0")/.."

published=$(git ls-remote "$remote" "refs/tags/v$version")
if [ -n "$published" ]; then
  echo "v$version is published already"
  exit 0
fi

work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
git init --quiet --initial-branch main "$work"
main=$(git ls-remote "$remote" refs/heads/main)
if [ -n "$main" ]; then
  git -C "$work" fetch --quiet --depth 1 "$remote" main
  git -C "$work" reset --quiet --soft FETCH_HEAD
fi
git archive HEAD:go | tar -x -C "$work"
git archive HEAD LICENSE | tar -x -C "$work"

cd "$work"
go build ./...
git add --all
git config user.name "lazycloud-deploy"
git config user.email "deploy@lazycloud.dev"
git commit --quiet --allow-empty -m "Release $version"
git tag -a "v$version" -m "Release $version"
git push --quiet --atomic "$remote" main "v$version"
echo "published v$version"
