#!/bin/sh
set -eu
ROOT="$(cd "$(dirname "$0")/../.." && pwd)"
TOOLS="$ROOT/marketing/.tools"
HYPERFRAMES_VERSION=0.9.72
REMOTION_VERSION=4.0.484
mkdir -p "$TOOLS"

mkdir -p "$TOOLS/hyperframes-cli"
(cd "$TOOLS/hyperframes-cli" && { [ -f package.json ] || npm init -y >/dev/null; } && npm install --silent --save-exact "hyperframes@$HYPERFRAMES_VERSION")
cat > "$TOOLS/hf.sh" <<'SH'
#!/bin/sh
D="$(cd "$(dirname "$0")" && pwd)"
export HYPERFRAMES_NO_TELEMETRY=1 DO_NOT_TRACK=1 HYPERFRAMES_NO_UPDATE_CHECK=1 HYPERFRAMES_SKIP_SKILLS=1
export HYPERFRAMES_CONFIG_DIR="$D/.hf-config" HYPERFRAMES_CACHE_DIR="$D/.hf-cache" HYPERFRAMES_FONT_CACHE_DIR="$D/.hf-cache/fonts"
export HYPERFRAMES_MEDIA_HOME="$D/.hf-media"
exec "$D/hyperframes-cli/node_modules/.bin/hyperframes" "$@"
SH
chmod +x "$TOOLS/hf.sh"

mkdir -p "$TOOLS/remotion"
cat > "$TOOLS/remotion/package.json" <<JSON
{
  "name": "lazycloud-ads-remotion",
  "private": true,
  "dependencies": {
    "@remotion/cli": "$REMOTION_VERSION",
    "react": "19.2.7",
    "react-dom": "19.2.7",
    "remotion": "$REMOTION_VERSION"
  },
  "devDependencies": { "@types/react": "19.2.17", "typescript": "6.0.3" }
}
JSON
(cd "$TOOLS/remotion" && npm install --silent)
