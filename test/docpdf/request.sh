#!/usr/bin/env bash
# Writes the OCR request of the GPU end-to-end tests to DIR/ocr.json: the
# two-page test document (test/docpdf) inline, for model MODEL.
#
#   test/docpdf/request.sh DIR [MODEL]
set -euo pipefail
dir=${1:?usage: request.sh DIR [MODEL]} model=${2:-document}
here=$(dirname "$0")
"$here/table.sh" "$dir/table.png"
go run "./$here" -scan "$dir/table.png" -o "$dir/doc.pdf"
jq -nc --arg m "$model" --rawfile d <(printf 'data:application/pdf;base64,'; base64 -w0 "$dir/doc.pdf") \
  '{model: $m, document: {type: "document_url", document_url: $d}}' >"$dir/ocr.json"
rm -f "$dir/table.png" "$dir/doc.pdf"
