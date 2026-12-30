#!/usr/bin/env bash
# Checks an OCR response to the test document (test/docpdf/request.sh):
# two pages; page 1, born-digital, has its token and figure; page 2, a
# scan, has a table with the values and the umlaut word a model cannot
# guess. Prints what it found; exits 1 on the first miss.
#
#   test/docpdf/verify.sh RESPONSE.json
set -euo pipefail
r=${1:?usage: verify.sh RESPONSE.json}
miss() { echo "OCR response: $*" >&2; jq -c '{pages: [.pages[] | {index, markdown, tables}], usage_info}' "$r" >&2 || cat "$r" >&2; exit 1; }
jq -e '(.pages | length) == 2 and .usage_info.pages_processed == 2' "$r" >/dev/null || miss "not two pages"
p1=$(jq -r '.pages[0].markdown' "$r")
echo "page 1: $p1"
for w in VRAMGATE-DOC-7319 5280 Prüfbericht; do grep -qF "$w" <<<"$p1" || miss "page 1 lacks $w"; done
cells=$(jq -r '[.pages[1].tables[0].rows[][]] | join(" | ")' "$r")
echo "page 2 table: $cells"
for w in 4711 8152 Größe Lagerbuchse; do grep -qF "$w" <<<"$cells" || miss "the table on page 2 lacks $w"; done
