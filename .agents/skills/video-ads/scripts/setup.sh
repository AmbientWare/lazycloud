#!/bin/sh
set -eu
ROOT="$(cd "$(dirname "$0")/../../../.." && pwd)"
TOOLS="$ROOT/marketing/.tools"
SHOTCRAFT_COMMIT=075b548c2405a07b77129eb448b0b504fc60dea3
HYPERFRAMES_COMMIT=acdf9e59b2cde84ab11476f6b56db5cb3a5c53b2
AUDIO_UNDERSTAND_COMMIT=222fdc99334d8905de6a45e1ff8ed98229463747
HYPERFRAMES_VERSION=0.9.72
REMOTION_VERSION=4.0.484
mkdir -p "$TOOLS"

fetch() {
  [ "$(git -C "$TOOLS/$1" rev-parse HEAD 2>/dev/null)" = "$3" ] && return
  rm -rf "$TOOLS/$1" && git init --quiet "$TOOLS/$1"
  git -C "$TOOLS/$1" fetch --quiet --depth 1 "$2" "$3"
  # HyperFrames keeps sample media in git-lfs; the skills and docs are plain files, so skip it.
  git -C "$TOOLS/$1" -c filter.lfs.smudge= -c filter.lfs.process= -c filter.lfs.required=false checkout --quiet FETCH_HEAD
}
fetch video-shotcraft https://github.com/Vincentwei1021/video-shotcraft "$SHOTCRAFT_COMMIT"
fetch hyperframes https://github.com/heygen-com/hyperframes "$HYPERFRAMES_COMMIT"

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
fetch audio-understand https://github.com/siha1317-netizen/audio-understand "$AUDIO_UNDERSTAND_COMMIT"
[ -x "$TOOLS/audio-understand/.venv/bin/python" ] || uv venv --quiet --python 3.12 "$TOOLS/audio-understand/.venv"
uv pip install --quiet --python "$TOOLS/audio-understand/.venv/bin/python" -r "$TOOLS/audio-understand/requirements.txt"
cat > "$TOOLS/ears.sh" <<'SH'
#!/bin/sh
D="$(cd "$(dirname "$0")" && pwd)"
export HF_HOME="$D/hf-cache" HF_HUB_DISABLE_TELEMETRY=1
script="$1"; shift
exec "$D/audio-understand/.venv/bin/python" "$D/audio-understand/scripts/$script.py" "$@"
SH
chmod +x "$TOOLS/ears.sh"

ACESTEP_COMMIT=ca1e85fe9430179831e6bc6be790c332190a3866
ACESTEP_HOME="${ACESTEP_HOME:-$HOME/.cache/ace-step-1.5}"
fetch ace-step https://github.com/ACE-Step/ACE-Step-1.5 "$ACESTEP_COMMIT"
UV_PROJECT_ENVIRONMENT="$TOOLS/ace-venv" uv sync --quiet --frozen --python 3.12 --project "$TOOLS/ace-step"
"$TOOLS/ace-venv/bin/python" -I -c "
import sys
from huggingface_hub import snapshot_download
root = sys.argv[1]
snapshot_download('ACE-Step/Ace-Step1.5', local_dir=root)
snapshot_download('ACE-Step/acestep-v15-xl-turbo', local_dir=root + '/acestep-v15-xl-turbo')
" "$ACESTEP_HOME/checkpoints"
[ -x "$TOOLS/demucs-venv/bin/python" ] || uv venv --quiet --python 3.11 "$TOOLS/demucs-venv"
uv pip install --quiet --python "$TOOLS/demucs-venv/bin/python" demucs==4.1.0 soundfile
echo "video toolchains ready in $TOOLS"
