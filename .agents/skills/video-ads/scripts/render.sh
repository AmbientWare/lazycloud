#!/bin/sh
set -eu
AD="$(cd "$1" && pwd)"
TOOLS="$(cd "$(dirname "$0")/../../../../marketing/.tools" && pwd)"
mkdir -p "$AD/work"
if [ -f "$AD/hyperframes.json" ]; then
  (cd "$AD" && "$TOOLS/hf.sh" render -q high -o work/render.mp4)
elif [ -f "$AD/remotion.config.ts" ]; then
  ln -sfn "$TOOLS/remotion/node_modules" "$AD/node_modules"
  (cd "$AD" && npx remotion render src/index.ts Ad work/render.mp4 --color-space=bt709 --image-format=png --log=error)
else
  echo "$AD has neither hyperframes.json nor remotion.config.ts" >&2; exit 1
fi
ffprobe -v error -select_streams a -show_entries stream=index -of csv=p=0 "$AD/work/render.mp4" | grep -q . \
  || { echo "the render has no audio stream" >&2; exit 1; }
LUFS=$(ffmpeg -hide_banner -nostats -i "$AD/work/render.mp4" -vn -af ebur128 -f null - 2>&1 | awk '/^ +I:/ {v=$2} END {print v}')
GAIN=$(echo "-15 - ($LUFS)" | bc -l)
ffmpeg -v error -y -i "$AD/work/render.mp4" -c:v copy \
  -af "volume=${GAIN}dB,alimiter=limit=0.84:attack=2:release=60:level=disabled" \
  -c:a aac -b:a 256k -ar 48000 -movflags +faststart "$AD/out.mp4"
FRAMES=$(ffprobe -v error -count_packets -select_streams v:0 -show_entries stream=nb_read_packets -of csv=p=0 "$AD/out.mp4")
ffmpeg -v error -y -i "$AD/out.mp4" -vf "select='not(mod(n\,$((FRAMES / 12))))',scale=640:-1,tile=4x3" -frames:v 1 -fps_mode vfr "$AD/sheet.png"
