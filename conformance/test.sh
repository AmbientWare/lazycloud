#!/bin/bash
# Checks that every SDK gives the results in cases.json.
#
# Usage: conformance/test.sh [--platform] [LANGUAGE] [CASE]
#   LANGUAGE    one directory here, as languages.json names it, or `all`
#   CASE        the cases whose name matches this pattern, spaces included; each
#               one that ran is listed
#   --platform  the cases that need containers instead, on the whole platform
#               in the test VM (deploy/local/test-vm.sh up)
set -euo pipefail
cd "$(dirname "$0")/.."
platform=
if [ "${1:-}" = --platform ]; then platform=1; shift; fi
language=${1:-all}
if [ "$language" = all ]; then language=; fi
pattern="/${language:+^$language\$}${2:+/(${2// /_})}"

if [ -n "$platform" ]; then
  exec deploy/local/test-vm.sh acceptance -run "^TestEveryLanguageGivesTheSameResultsOnThePlatform\$$pattern"
fi
docker compose -f compose.test.yaml up -d --wait
go test -count=1 ${2:+-v} ./conformance/ -run "^TestEveryRunnerGivesTheSameResults\$$pattern"
if [ -z "${2:-}" ]; then uv run --group dev pytest -q conformance ${language:+-k "$language or option_of"}; fi
