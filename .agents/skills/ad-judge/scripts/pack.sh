#!/bin/sh
set -eu
SPOT="$(cd "$1" && pwd)"
VIDEO="${2:-$SPOT/out.mp4}"
TOOLS="$(cd "$(dirname "$0")/../../../../marketing/.tools" && pwd)"
OUT="$SPOT/work/judge"
rm -rf "$OUT" && mkdir -p "$OUT"
DUR=$(ffprobe -v error -show_entries format=duration -of csv=p=0 "$VIDEO")

{
  echo "file: $VIDEO"
  ffprobe -v error -select_streams v:0 -show_entries stream=width,height,r_frame_rate -of default=nw=1 "$VIDEO"
  echo "duration=$DUR"
  ffprobe -v error -select_streams a:0 -show_entries stream=codec_name -of default=nw=1 "$VIDEO" | sed 's/^/audio_/'
  ffmpeg -hide_banner -i "$VIDEO" -af ebur128=peak=true -f null - 2>&1 | grep -E "^ +(I|LRA|Peak):" | tail -3 | sed 's/^ */loudness /'
  echo "open.png: 4 frames a row, 0.25s apart, one second a row, rows 1 to 5 are seconds 0 to 4"
  echo "full-N.png: 4 frames a row, 0.5s apart, two seconds a row, three rows a sheet; sheet N starts at (N-1)*6 seconds"
} > "$OUT/facts.txt"

ffmpeg -v error -y -t 5 -i "$VIDEO" -vf "fps=4,scale=640:-1,tile=4x5:padding=6:margin=6:color=0x333333" -frames:v 1 "$OUT/open.png"
ffmpeg -v error -y -i "$VIDEO" -vf "fps=2,scale=640:-1,tile=4x3:padding=6:margin=6:color=0x333333" "$OUT/full-%d.png"

ffmpeg -v error -y -i "$VIDEO" -vn -ac 2 -ar 48000 "$OUT/audio.wav"
"$TOOLS/ears.sh" analyze "$OUT/audio.wav" --seg 2 --lang en 2>"$OUT/ears.log" \
  | grep -v "Loading weights" | sed "s#$OUT/##" > "$OUT/ears.txt"
[ -s "$OUT/ears.txt" ] || { echo "ears.sh gave no reading:" >&2; tail -5 "$OUT/ears.log" >&2; exit 1; }
rm "$OUT/ears.log"
ffmpeg -hide_banner -nostats -i "$OUT/audio.wav" -af "ebur128=metadata=1,ametadata=print:key=lavfi.r128.M:file=-" -f null - 2>/dev/null \
  | awk -F'[:= ]+' '/pts_time/ {t=$NF} /lavfi.r128.M/ {b=int(t*2); if (!(b in m) || $NF>m[b]) m[b]=$NF; if (b>n) n=b}
      END {print "time_s  level_LUFS (momentary, loudest in each half second)"; for (i=0;i<=n;i++) printf "%5.1f   %6.1f\n", i/2, m[i]}' > "$OUT/levels.txt"
rm "$OUT/audio.wav"
[ -f "$SPOT/NOTES.md" ] && cp "$SPOT/NOTES.md" "$OUT/notes.md"
ls "$OUT"
