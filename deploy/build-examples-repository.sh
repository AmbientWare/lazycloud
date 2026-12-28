#!/usr/bin/env bash
# Builds what lazycloud-examples holds from the `lazycloud` on the path: every
# project as that CLI downloads it, in <example>/<language>, and a README that
# lists them.
#
# Usage: deploy/build-examples-repository.sh <empty folder>
set -euo pipefail
out=$1
examples="$(cd "$(dirname "${BASH_SOURCE[0]}")/../examples" && pwd)"

catalog=$(lazycloud --json example list)
projects=$(jq -r '.[] | .name as $name | .languages[] | "\($name) \(.)"' <<<"$catalog")
while read -r name language; do
  lazycloud example download "$name" --language "$language" --output "$out/$name/$language" >/dev/null
done <<<"$projects"

cp "$examples/LICENSE" "$out/LICENSE"
{
  cat "$examples/README.md"
  printf '\n## Projects\n\n| Project | What it is | Languages |\n| --- | --- | --- |\n'
  jq -r '.[] | "| [\(.name)](\(.name)) | \(.description) | \([.languages[] | {python: "Python", go: "Go"}[.] // .] | join(", ")) |"' <<<"$catalog"
} >"$out/README.md"
