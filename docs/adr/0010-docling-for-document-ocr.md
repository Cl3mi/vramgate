# ADR 0010: Document OCR with Docling behind a Mistral-compatible /v1/ocr

- **Status:** Accepted
- **Date:** 2026-12-30

## Context

OCR was a vision-language model behind `/v1/chat/completions` (design §2: "no dedicated endpoint"). That works for a photo or a single page, but a VL model has no notion of a multi-page PDF, of reading order or of tables. A client that needs a document as structured text has to split, render and reassemble it itself, or send it to a cloud OCR service, which takes the document out of the network.

The documents are mostly German and English, born-digital PDFs as well as scans. A born-digital PDF should keep its embedded text, not be rendered and read back. A scan needs OCR in German, umlauts and ß included.

LiteLLM, which fronts every route for keys, allow-lists, limits and budgets, already serves `/v1/ocr` in Mistral's OCR format: for a model configured as `mistral/<name>` with an `api_base`, it POSTs `{"model", "document": {"type": "document_url" | "image_url", …}}` to `<api_base>/ocr`, turns multipart uploads into inline `data:` URIs, prices requests per page (`model_info.ocr_cost_per_page`) and passes extra response fields through. It also passes a `document_url` that is a plain `http://` URL through unchanged.

## Decision

- **A `/v1/ocr` endpoint in Mistral's OCR format**, routed like every other: Caddy (its own matcher and a 70 MiB body limit), LiteLLM (`mistral/<name>`, `mode: ocr`, priced per page), the orchestrator. A client written for Mistral's OCR API points its base URL at the gateway. The response is Mistral's `pages[]` (`index`, `markdown`, `images: []`, `dimensions` in points at 72 dpi) and `usage_info` (`pages_processed`, `doc_size_bytes`), plus per page `tables` (Markdown and cells) and `blocks` (Docling's layout label, text and a top-left box).
- **Docling as the engine**, through docling-serve `v1.39.0` (CUDA 12.8 build, pinned by digest), a new runtime type `docling` for a new modality `document`. Born-digital pages keep their text; scanned pages are read by EasyOCR with its Latin model (`ocr_lang` de, en); tables by TableFormer in accurate mode. The CUDA 12.8 build runs on sm_75 to sm_120, so the dev GPU (GTX 1660 SUPER) and the prod GPU (Blackwell) use the same image. It needs about 1.7 GB of VRAM with one worker on the dev GPU.
- **The weights are in the image.** Docling needs several model repositories (layout, tables, figure classifier, OCR), which a catalog `source` of one repo cannot pin, and the image ships them. A `docling` entry has no `source`; the image digest is its revision (container label, adoption, learned VRAM). `models pull` and the store have nothing to do for it.
- **vramgate builds every Docling request.** The adapter accepts only an inline `data:` document (PDF or PNG, JPEG, TIFF, BMP, WebP), decodes it, checks its size (`--max-document-mib`, default 50, 413 above), and sends it to `/v1/convert/file` with fixed options. No client option reaches Docling, and no other Docling path is routed: `/v1/convert/source` (which fetches URLs), the async and management endpoints, the UI. Mistral's annotation fields and returned page images are refused (400), not silently dropped.
- **Docling runs locked down.** Offline (`HF_HUB_OFFLINE`), remote services, external plugins, every custom model configuration, the UI, the API docs, the management endpoints and artifact storage off; one worker; the page cap (`--max-document-pages`, default 1000), the size cap and the request timeout set in docling-serve itself, so it stops work rather than vramgate only giving up waiting. Like every runtime: a fixed unprivileged user, a read-only root, no capabilities, no egress.
- **Errors say what happened.** A partial result is an error, not a 200 with pages missing: a timeout is 504, a damaged page 422 with Docling's message. Docling answers a document with too many pages, a damaged file and its own failures alike with a reasonless HTTP 500; vramgate maps it to 422 `document_unprocessable`, naming the page limit.
- **Pages are measured from the start**: `vramgate_document_pages_total{model}` and the span attribute `vramgate.pages`.

This replaces design §2's "no dedicated endpoint". The VL `ocr` modality behind chat stays, for images in a conversation.

## Consequences

- Clients get whole documents as structured text in one call, and Mistral-OCR clients work against the gateway unchanged apart from the base URL, the key and the model name.
- The image is 11.6 GB, the largest runtime image; the image prefetch at startup pulls it like any other.
- The image is the trust anchor for the weights, as it already is for the code: the EasyOCR and TableFormer files are PyTorch pickles, trusted as part of the digest-pinned image, not as store files (`allow_pickle` does not apply).
- A request holds about four times the document in vramgate's memory while it is rewritten (body, decoded file, upload to Docling, answer); the orchestrator's Compose memory limit is 2 GiB, LiteLLM's upload spool 512 MiB.
- Docling's 500 is ambiguous. A true crash of Docling (for example out of GPU memory) also reads as 422; its log has the reason.
- Pages are requested as a contiguous range (Mistral's `pages` list must be contiguous), as Docling takes a range.

## Alternatives considered

- **A VL OCR model on the existing vLLM runtime** (olmOCR, Qwen2.5-VL). No new runtime type and strong on messy scans, but vramgate would need a PDF rasterizer, a second module dependency in a binary that has one; slower per page; no reliable table structure or reading order.
- **PaddleOCR PP-StructureV3.** Strong multilingual OCR, but a heavier stack with uncertain support for the Blackwell GPU, and a new download.
- **Docling's own API as the endpoint.** Its options include URL fetching, remote VLM services and plugins; exposing it would mean filtering an API we do not own. Mistral's format is the one LiteLLM routes and prices.
- **Weights from the store.** Pinning each of Docling's model repositories separately would need a catalog with several sources per entry and a layout docling-serve does not read; the image already pins them.
