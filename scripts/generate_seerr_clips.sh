#!/usr/bin/env sh
set -eu
# Optional helper to generate ffmpeg-encoded H.264/AAC faststart status clips.
# FinRelay ships with pure-Go H.264 Baseline I_PCM clips in src/seerr/clips.go by default.
OUT_DIR="${1:-src/seerr/assets}"
mkdir -p "$OUT_DIR"

make_clip() {
  name="$1"
  bg="$2"
  label="$3"
  ffmpeg -y -f lavfi -i "color=c=${bg}:s=640x360:d=3:r=24" \
    -f lavfi -i "anullsrc=r=48000:cl=stereo" -t 3 \
    -vf "drawtext=text='${label}':fontcolor=white:fontsize=36:x=(w-text_w)/2:y=(h-text_h)/2" \
    -c:v libx264 -pix_fmt yuv420p -profile:v baseline -movflags +faststart \
    -c:a aac -b:a 64k -shortest \
    "${OUT_DIR}/${name}.mp4"
}

make_clip requested "0x123328" "Requested on Seerr"
make_clip already_requested "0x182b47" "Already Requested"
make_clip failed "0x3d1820" "Request Failed"
echo "Generated clips in ${OUT_DIR}"
