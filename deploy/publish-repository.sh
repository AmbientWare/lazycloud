#!/usr/bin/env bash
# Publishes a folder as one release of its own repository: a commit of the
# folder on main and the tag v<version> on it. Running a version again finds
# its tag and changes nothing. A version older than the newest one published
# gets its tag and leaves main alone.
#
# Usage: deploy/publish-repository.sh <version> <folder> <repository URL>
set -euo pipefail
version=$1 folder=$2 remote=$3

tags=$(git ls-remote --refs --tags "$remote" 'v*' | sed 's|.*refs/tags/||')
if grep -qxF "v$version" <<<"$tags"; then
  echo "v$version is published already"
  exit 0
fi
newest=$(printf '%s\n' "$tags" "v$version" | sort -V | tail -1)

work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
git init --quiet --initial-branch main "$work"
main=$(git ls-remote "$remote" refs/heads/main)
if [ -n "$main" ]; then
  git -C "$work" fetch --quiet --depth 1 "$remote" main
  git -C "$work" reset --quiet --soft FETCH_HEAD
fi
cp -a "$folder/." "$work"

cd "$work"
git add --all
git config user.name "lazycloud-deploy"
git config user.email "deploy@lazycloud.dev"
git commit --quiet --allow-empty -m "Release $version"
git tag -a "v$version" -m "Release $version"
refs=("v$version")
if [ "$newest" = "v$version" ]; then
  refs+=(main)
fi
git push --quiet --atomic "$remote" "${refs[@]}"
echo "published v$version"
