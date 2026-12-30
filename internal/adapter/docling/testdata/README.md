# Docling test data

`convert.golden.json` is the response of the real docling-serve to the test
document of `test/docpdf`, recorded on the dev GPU (GTX 1660 SUPER), and
re-indented. Nothing in it but that synthetic document.

- Image: `quay.io/docling-project/docling-serve-cu128:v1.39.0@sha256:16085398144b51996062d664a7a2420da80d08d1bcce12b2dac2f5513db8b797`
- Container: `--network none --gpus all --user 65534:65534 --read-only
  --tmpfs /tmp --cap-drop ALL`, the environment the adapter sets.
- Document: `test/docpdf/table.sh table.png && go run ./test/docpdf -scan
  table.png -o doc.pdf`.
- Request: `POST /v1/convert/file`, multipart, the file as `files`
  (`document.pdf`, `application/pdf`) and the adapter's fixed options
  (`requestOptions` in `request.go`).

What the recording showed, and the adapter relies on:

- `GET /health` answers `{"status":"ok"}` only after the models are loaded
  (about 20 s); about 1.7 GB of VRAM.
- `status` is `success`, `partial_success` (with `errors`, for a damaged
  page or a `document_timeout`, `category: "timeout"`) or `failure`.
- Too many pages (`DOCLING_SERVE_MAX_NUM_PAGES`, the document's total, not
  the range), a too large file, a page range outside the document and
  other failures all answer HTTP 500 `{"detail":"Internal processing
  error."}`; the reason is only in Docling's log.
- `json_content.pages` maps "1".. to `size` in points; item `prov` boxes are
  `BOTTOMLEFT`, table cell boxes `TOPLEFT`; `body.children` is the reading
  order; `md_content` separates pages with `md_page_break_placeholder`.
- Content is sniffed: a PNG sent as `application/pdf` converts as an image.
