#!/usr/bin/env bash
# Renders the "scanned" page of the test document (test/docpdf): a table
# with values a model cannot guess and an umlaut in the header, at about
# 150 dpi, slightly rotated and noisy like a scan. Needs ImageMagick 7.
#
#   test/docpdf/table.sh table.png
set -euo pipefail
out=${1:?usage: table.sh out.png}
cells=(Artikel Menge Größe Zahnrad 4711 XL Lagerbuchse 8152 M)
lines=() text=()
for r in 0 1 2 3; do lines+=(-draw "line 40,$((40 + r * 90)) 1200,$((40 + r * 90))"); done
for x in 40 520 860 1200; do lines+=(-draw "line $x,40 $x,310"); done
for i in "${!cells[@]}"; do
  col=$((i % 3)) row=$((i / 3))
  x=$((60 + (col == 0 ? 0 : col == 1 ? 480 : 820)))
  text+=(-annotate "+$x+$((100 + row * 90))" "${cells[$i]}")
done
magick -size 1240x360 xc:'#f7f5f0' -stroke black -strokewidth 3 "${lines[@]}" \
  -stroke none -fill black -font DejaVu-Sans -pointsize 44 "${text[@]}" \
  -rotate 0.6 -attenuate 0.4 +noise Gaussian -colorspace Gray -depth 8 \
  -background '#f7f5f0' -gravity center -extent 1240x360 "$out"
