# gleann-plugin-docs

High-performance, self-contained native document extraction plugin for [gleann](https://github.com/tevfik/gleann). Converts PDF, DOCX, XLSX, PPTX, CSV, and image documents into **graph-ready** structured data (`Document`, `Section`, `HAS_SECTION`, `HAS_SUBSECTION`) that gleann ingests directly into KùzuDB + HNSW.

Written in **pure Go** with an embedded **C inference runtime** ([`bitllm.c`](https://github.com/tevfik/bitllm.c), formerly `eif-runtime`). **Zero Python or PyTorch runtime dependencies** — compiles to a single, portable ~9.6MB binary.

## Architecture

The plugin acts as a **document structure expert** — like the AST code indexer understands code symbols and call relationships, `gleann-plugin-docs` understands document hierarchy: titles, sections, subsections, and tables.

```
                 Plugin                                       gleann
   ┌──────────────────────────────────────────┐    ┌───────────────────────────┐
   │  PDF / DOCX / XLSX / PPTX / Images       │    │                           │
   │       │                                  │    │  nodes + edges            │
   │       ├─→ Digital PDF: pdftotext (fast)  │    │       ↓                   │
   │       ├─→ Scanned/Raster: Docling BitNet │    │  KùzuDB (Document Graph)  │
   │       │   (1.58b VLM + OTSL table parser)│    │                           │
   │       └─→ DOCX: native Go XML parser     │    │  section content          │
   │       ↓                                  │    │       ↓                   │
   │  Parser & Hierarchy Builder              │    │  Table-Aware Chunker      │
   │       ↓                                  │    │       ↓                   │
   │  { nodes, edges }                   ─────────→│  HNSW (Vector Index)      │
   └──────────────────────────────────────────┘    └───────────────────────────┘
```

### Key Capabilities

1. **Embedded Granite Docling BitNet 1.58-bit VLM ([`tevfikk/granite-docling-258M-bitnet`](https://huggingface.co/tevfikk/granite-docling-258M-bitnet))**: In-process quantized vision-language model for OCR and OTSL (Open Table Structure Language) table layout parsing. Now compressed from 518 MB down to **264 MB** using BitNet ternary weights and INT8 per-row ViT projections in `bitllm.c`. Download with `gleann-plugin-docs models download --vlm`; it is used automatically when installed (`GLEANN_DOCLING_VLM=1` loads it at startup, `=0` disables it).
2. **Per-page PDF routing (automatic)**: every page is classified on its own.
   - *Digital page (has a text layer)*: text comes from `pdftotext` (**~0.05s**, exact). If the ONNX parser is installed, its layout model also looks for tables; each table is rebuilt as a Markdown table from the positions of the text-layer words (no OCR, so no recognition errors) and spliced into the page. Without the parser, tables stay flat text.
   - *Scanned page (no text layer, or a thin one under a page-sized picture)*: a page counts as a scan when it has no text, or when raster images cover at least half of it and its text blocks cover under 10% of it (`GLEANN_DOCS_SCAN_TEXT_COVERAGE`) or cannot be measured. A cover page or a short last page without such a picture keeps its text. A scan keeps every line of its text layer next to the OCR text, and fails when OCR fails (rule, measurements and limits in [ONNX_BACKEND.md](ONNX_BACKEND.md#which-pdf-pages-are-read-as-scans)). Scans are read by the Granite-Docling VLM (loaded on first use) by the ONNX OCR parser when it is installed; the VLM reads them only when the parser is missing or `GLEANN_DOCLING_VLM_MAX_PAGES` (default 0) allows it. If neither is available the page is skipped with a warning.
3. **Pure Go Office parsers**: DOCX, XLSX, PPTX, HTML, EPUB are read in-process without third-party converters. Legacy `.xls` is read natively; `.doc` and `.ppt` are converted to their OOXML twin by a headless LibreOffice when one is installed. Pictures embedded in DOCX/PPTX are read with the page reader and appended as `## Embedded image: <name>` sections (not at their original position).
4. **Hierarchical Graph Generation**: Emits `Document` and nested `Section` nodes with `HAS_SECTION` and `HAS_SUBSECTION` edges ready for Gleann's KùzuDB knowledge graph.
5. **Table-Aware Extraction**: Tables are cleanly extracted in markdown table syntax, preserving tabular data integrity during chunking. OTSL tables with merged cells (`lcel`, `ucel`, `xcel`) are rendered as HTML tables with `colspan`/`rowspan`.
6. **Optional ONNX page parser (CPU, ~0.5–1 s/page)**: layout detection + PaddleOCR through ONNX Runtime for scanned pages and images (~23 MB total). Starts automatically when its models and `libonnxruntime` are installed (`GLEANN_DOCLING_ONNX=1` forces it on and downloads missing models, `=0` turns it off). See [ONNX_BACKEND.md](ONNX_BACKEND.md) for setup, measured accuracy and limits. `gleann-plugin-docs tui` is an interactive setup for it (engine, models, VLM, plugin registration); an optional Indra OCR 1.2.0 engine (with skew correction) is described there too.

---

## Supported Formats

| Format | Reader | Needs |
|---|---|---|
| `.pdf` | text layer (`pdftotext`); pages without text go to the page reader | `pdftoppm` for scanned pages |
| `.docx` `.xlsx` `.pptx` `.html` `.htm` `.epub` `.csv` `.txt` `.md` `.json` | native Go parsers | nothing |
| `.odt` `.ods` `.odp` `.rtf` | anydoc, part of the release binaries and run as a child process; a build without Rust uses the `anydoc` CLI or LibreOffice (which replaces date fields with today's date) | nothing; a build without anydoc: `anydoc` or `soffice`, otherwise 503 |
| `.xls` | native Go BIFF8 reader (values, cached formula results, ISO dates); LibreOffice only as fallback for files it rejects | nothing |
| `.doc` `.ppt` | LibreOffice converts to OOXML, then as above | `soffice` (or `GLEANN_SOFFICE`); without it anydoc reads the file |
| `.png` `.jpg` `.jpeg` `.tif` `.tiff` `.bmp` `.webp` | page reader (ONNX OCR, the VLM, or Tesseract) | `libonnxruntime`, `GLEANN_DOCLING_VLM=1` or the `tesseract` engine |
| pictures inside `.docx` / `.pptx` | page reader, images smaller than 200 px skipped, at most 40 per file | same |

Text and HTML files that are not UTF-8 are read by their byte order mark or declared charset, otherwise as Windows-1254 (Turkish and Western European); set `GLEANN_DOCS_TEXT_ENCODING` (for example `iso-8859-2`) for another encoding.

**Which page reader?** Scanned pages go to the ONNX parser when it is installed (the Granite VLM only when it is missing or `GLEANN_DOCLING_VLM_MAX_PAGES` > 0); see the
per-page routing above. Measured on a bilingual two-column paper: the ONNX parser reaches ~68 % word recall in ~1 s/page, the VLM 12 % in 12-27 s/page
(it is weak on dense pages and on Turkish body text), while on clean English scans both read the page well. Set `GLEANN_DOCLING_VLM=0` to keep the
ONNX parser as the only reader. For ~2.5× faster CPU OCR (~0.41 s/page vs ~0.99 s/page, 8.3 MB weights) and noticeably sharper Turkish diacritics (`ı/i`, `ş/s`, `ğ/g`) and table extraction, install the optional **Indra OCR** weights (`gleann-plugin-docs models download --indra`, Datalab modified OpenRAIL-M license) and select `engine: "indra"` (or `prefer_indra: true` in `auto` mode); alternatively, `engine: "tesseract"` (with `GLEANN_TESSERACT_LANGS=tur+eng`) uses the external `tesseract` command under Apache-2.0. See [ONNX_BACKEND.md](ONNX_BACKEND.md#choosing-an-ocr-engine-measured-cpu-comparison). Not supported: scanned PDFs inside Office files, EMF/WMF/SVG pictures, password-protected files.

---

## Installation & Build

**Prerequisites:** Go 1.27+ and a standard C compiler (for `bitllm.c`). Optional: Rust (`cargo`) to build in anydoc for `.odt/.ods/.odp/.rtf` as the releases do, `pdftotext` and `pdftoppm` (poppler-utils) for PDFs, LibreOffice for `.doc/.xls/.ppt`, `libonnxruntime` for OCR.

`gleann-plugin-docs deps` lists the external programs this machine lacks with the command that installs each (`--json` for scripts), and `gleann-plugin-docs models download` fetches the OCR models and ONNX Runtime. `gleann plugin install docs` does both for you.

```bash
# 1. Build the standalone binary
make build

# 2. Register with gleann (registers with priority 10 in ~/.gleann/plugins.json, or in $GLEANN_CONFIG_DIR)
make install
```

Done! gleann will automatically detect and manage the plugin whenever document files are encountered.

---

## Updating

```bash
gleann-plugin-docs update --check   # is a newer GitHub release available?
gleann-plugin-docs update           # download, verify against checksums.txt, replace this binary
gleann plugin update docs           # the same, driven from gleann
```

A release that publishes no checksum for this platform is refused. Restart gleann (or `--serve`) afterwards. `gleann-plugin-docs models list` shows missing OCR files and
`gleann-plugin-docs models download` fetches them.

## Usage

### 1. Automatic with Gleann
No manual server management needed. When `gleann index build` encounters a PDF/DOCX/etc., it automatically launches the registered plugin if not already running:

```bash
# Index a directory containing documents with GraphRAG support
gleann index build my_docs --docs ./documents --graph
```

### 2. Standalone CLI Conversion
You can inspect extracted markdown or graph structures directly from the command line:

```bash
# Convert a PDF to markdown
./bin/gleann-plugin-docs convert report.pdf

# Output JSON graph structure (nodes & edges)
./bin/gleann-plugin-docs convert report.pdf --format json
```

### 3. Running as a Daemon
Run the HTTP server manually for testing or microservice deployment:

```bash
./bin/gleann-plugin-docs --serve --port 8765
./bin/gleann-plugin-docs --serve --idle-unload 10m   # give the memory of the OCR and VLM models back when idle
```

`--idle-unload` (or `GLEANN_DOCS_IDLE_UNLOAD`, a duration such as `10m`; `0` or unset: never) releases the loaded models that long after the last conversion; the next one loads them again.

---

## HTTP API

The plugin implements Gleann's standard plugin protocol:

### Authentication and access

Every route, `/health` included, requires a loopback `Host` (`localhost`, `127.0.0.1`, `[::1]`, spelled in lower case; anything else gets 403, which stops DNS rebinding). Every route except `/health` also requires, when a token is configured, `Authorization: Bearer <token>` (401 otherwise). The token is the `GLEANN_PLUGIN_TOKEN` that gleann sets when it starts the plugin, or the one given with `--token` / `GLEANN_DOCS_TOKEN`; either is accepted. Without any token the plugin keeps its old open behaviour and logs a warning at startup, but refuses (403) a `POST` or `PUT` that a web page of another site sends through a browser (a foreign `Origin`, or `Sec-Fetch-Site: cross-site`); clients that send neither header, such as gleann and `curl`, and pages served from this machine are not affected. A reverse proxy that forwards a non-loopback `Host` gets 403.

### Limits and status codes

| Limit | Default | Override |
|---|---|---|
| upload size | 256 MB | |
| image size (width x height), also of a rendered PDF page | 50 megapixels | `GLEANN_DOCS_MAX_PIXELS` |
| zip members (docx, xlsx, pptx, epub, odt, ods, odp) | 10000 entries, 256 MiB per member, 1 GiB total, 200:1 expansion; the total also caps all zip data read during one conversion, so a member that is referenced many times is paid for each read (repeated slide, sheet and spine references are dropped; embedded pictures are read one at a time and count too); xlsx columns past XFD and rows past 1,048,576 are 422; tables wider than 16,384 columns are 422, and a table whose padded size would pass the Markdown cap is 413 before it is rendered | `GLEANN_DOCS_ZIP_MAX_ENTRIES`, `GLEANN_DOCS_ZIP_MAX_ENTRY_BYTES`, `GLEANN_DOCS_ZIP_MAX_TOTAL_BYTES` |
| Markdown result | 64 MiB, enforced while the result is built (413 as soon as it is crossed) | `GLEANN_DOCS_MAX_MARKDOWN_BYTES` |

### Concurrency, queue and load shedding

| Setting | Default | Meaning |
|---|---|---|
| `GLEANN_DOCS_MAX_HEAVY` | 2 | heavy conversions that run at once |
| `GLEANN_DOCS_HEAVY_QUEUE` | 8 | further heavy requests that may wait for a slot (0: no waiting) |
| `GLEANN_DOCS_MAX_LIGHT` | `NumCPU`, minimum 1, at most 8 | light conversions that run at once |
| `GLEANN_DOCS_LIGHT_QUEUE` | 8 | further light requests that may wait for a slot (0: no waiting) |
| `GLEANN_DOCS_UPLOAD_IDLE_TIMEOUT` | 30 | seconds without a single upload byte before the request is aborted with `408` and its ticket and file are released (the server also drops connections that take over 15 s to send their headers) |
| `GLEANN_DOCS_UPLOAD_MAX_TIME` | 600 | seconds the whole upload may take (a slow drip that stays inside the idle limit still gets `408`); the conversion that follows is not covered |

There are no command-line flags for these. Work is split into two classes, each with its own run slots, queue and `Retry-After`, so a backlog of scans never blocks a docx:

- **heavy**: `.pdf`, images (`.png .jpg .jpeg .tif .tiff .bmp .webp`), the formats that go through LibreOffice or anydoc (`.doc .ppt .odt .ods .odp .rtf`) and `.xls` (its native reader can fall back to LibreOffice). Also `.docx`, `.pptx` and `.epub` while OCR or the VLM is enabled on this server (they read every embedded picture then).
- **light**: everything else (`.xlsx .html .htm .csv .txt .md`, and `.docx .pptx .epub` while neither OCR nor the VLM is enabled).

The class is decided from the file extension and the server's OCR/VLM configuration (the same answer as `IsAvailable`, taken without waiting for a model run) before a slot is taken. There are no per-request options. `/health` reports `max_concurrency` (heavy + light) and `concurrency` with `max_concurrency`, `max_queue`, `running`, `queued` and `uploading` (requests that hold a ticket while their file is still arriving) for each class.

- A request takes a ticket of its class when the first 64 KiB of the file (or all of a smaller file) have arrived (uploading + running + waiting at most `MAX_<class> + <class>_QUEUE`), so connections that announce a file and send next to nothing cannot fill a class. With no ticket free it gets `429 Too Many Requests` at once, before the file body is read; a full heavy queue never refuses a light request and the other way round.
- It then uploads (bounded by the 256 MB cap) and waits for a run slot of its class in arrival order. The upload is read in full before the wait, so a client that disconnects while queued is noticed and its seat is released; its conversion never starts. A client that stalls is aborted with `408` after the idle timeout and releases its ticket.
- `Retry-After` (seconds, always 1..60) is on every 429 and every 503: the class's queue position / the class's concurrency x the class's recent median conversion time. A 503 written before the class is known (shutdown, no engine) uses the longer of the two estimates.
- On SIGINT/SIGTERM, waiting requests that have not started get `503` with `Retry-After`, and no new conversion starts during the grace period; running ones finish.

Worst-case resources per instance: each upload is written once, straight into the plugin's per-user temp directory (never into the system temp directory), so disk is up to (`MAX_HEAVY + HEAVY_QUEUE + MAX_LIGHT + LIGHT_QUEUE`) x 256 MB. At the defaults on a 16-core host that is (2 + 8 + 8 + 8) x 256 MB = 26 x 256 MB = 6.5 GiB. RAM is only the running conversions: up to (`MAX_HEAVY + MAX_LIGHT`) x (per-conversion caps: 64 MiB Markdown budget plus the builder's copies and the zip data being read, up to 1 GiB of zip data; see the limits above), 10 conversions at the defaults on a 16-core host. Heavy conversions also hold page images and, with the VLM, model state, so lower `GLEANN_DOCS_MAX_HEAVY` first, and `GLEANN_DOCS_MAX_LIGHT` on small machines.

`/convert` answers 413 for an input over a limit, 422 for a document that cannot be read (a truncated or garbage PDF, an encrypted PDF, a bad zip, a damaged part of an Office file; a page or picture the inference stage refuses (400, 413, 415, 422); or a missing `file` field), 500 for a failure of the service itself (a VLM that cannot load, a full disk, a crashed `pdftoppm`, a local model that fails to run), 503 for an unavailable or failing inference server (a 5xx, an answer that does not match the request) and when the format needs a backend this install lacks (scanned PDF without OCR, `.odt` or `.doc` with neither anydoc nor LibreOffice; an `.xls` that is damaged is 422 there too), 504 when the request deadline passes, 400 for an unsupported extension.

A conversion that is cancelled (the client disconnected, or the plugin is shutting down) answers 503 (with `Retry-After`) and an empty body, also when the cancelled child process (pdftotext, pdftoppm, LibreOffice, anydoc) reports a failure; it is never 422 or 500. A timeout answers 504. An image whose decoder panics is 422; an image over the pixel budget is 413.

Temporary files live in `<temp dir>/gleann-plugin-docs-<uid>/<port>/` (the user name replaces the uid on Windows); the plugin empties the port directory at startup and when it shuts down. The per-user root must be a real directory owned by the current user and not writable by group or others; otherwise the plugin logs it, uses the system temp directory and skips the cleanup of leftovers from earlier versions (which only ever removes plain files and directories with this plugin's own names, never symbolic links). On SIGINT/SIGTERM it lets running conversions finish for `GLEANN_PLUGIN_STOP_GRACE` (default 10 s, as gleann uses) minus one second, then cancels them.

### `GET /health`
Returns the plugin status and which backends are really usable, for example `{"status": "ok", "plugin": "gleann-plugin-docs", "backends": {"docling-vlm": false, "onnx-docparser": true, "pdftotext": true, "pdftoppm": true, "libreoffice": false, "anydoc": true}, "missing": []}`. `missing` lists the formats that fail for want of a backend. `pid`, `busy` (conversions running now), `served` and `failed` (conversions since the start) show a long-running plugin's state. The status stays `ok` while the process runs. `ready` is `false` only when no document can be converted (the plugin is shutting down); a missing backend does not change it. `config_error` is there when the settings file, or a value in it, is not used, and says why (the log has the same text at start-up, with addresses). `/health` only reports state: it does not wait for a model run in progress (the VLM then counts as usable). When a remote inference server is configured (see below) `backends` also has `"remote-inference"` and the answer gains an `inference` object (`ready`, the `stages` and whether each runs `local` or `remote`, `wire` (`json` or `binary`), `binary_refused` when `infer_binary` is on but the server only takes JSON, `reason` while not ready, `checked_s_ago`, `table_failures`, and `status`, `stage_state` and `remote` (`ready`, `not_probed` or the kind of the outage, from the readiness probe), `fallback`: `local` or `error`, and with `local` `fallback_ready` and, while not ready, `fallback_missing` with the file names, see `infer_fallback`); it never shows the address, the key, a directory or anything the server said.

### `GET /info`
Returns the version, the protocol version, the supported extensions and where the settings form is:
```json
{
  "name": "gleann-plugin-docs",
  "version": "1.10.1",
  "schema_version": 2,
  "extensions": [".pdf", ".docx", ".doc", ".xlsx", ".xls", ".pptx", ".ppt", ".epub", ".html", ".htm", ".png", ".jpg", ".jpeg", ".tif", ".tiff", ".bmp", ".webp", ".odt", ".ods", ".odp", ".rtf", ".csv", ".txt", ".md"],
  "capabilities": ["document-extraction"],
  "settings": {"path": "/settings", "schema_version": 2}
}
```

### `POST /convert`
Extracts structured hierarchy from a document.

**Request:** `multipart/form-data` with the document in the `file` field:
```bash
curl -F "file=@/path/to/report.pdf" http://localhost:<port>/convert
```
With the header `X-Gleann-Page-Marks: 1`, which gleann sends, the text of each PDF page starts with a line
`--- Page N ---`, from which gleann takes the page number of every passage. Pages without text get no line. The answer
then has `"page_marks": true` next to `nodes`, `edges` and `markdown`; without that field (every other format, or no
header) such a line is text of the document. In a marked PDF, a line of its own text that reads like a mark is
written with a backslash in front (`\--- Page 7 ---`), which Markdown shows as the same line. In the sections of
`nodes`, the mark right before a heading is at the start of the section that the heading opens; `markdown` keeps the
page order.

**Response:**
```json
{
  "nodes": [
    {"_type": "Document", "path": "report.pdf", "title": "Quarterly Report", "format": "pdf"},
    {"_type": "Section", "id": "doc:report.pdf:s0", "heading": "Executive Summary", "level": 1, "content": "..."},
    {"_type": "Section", "id": "doc:report.pdf:s0.0", "heading": "Key Financials", "level": 2, "content": "..."}
  ],
  "edges": [
    {"_type": "HAS_SECTION", "from": "report.pdf", "to": "doc:report.pdf:s0"},
    {"_type": "HAS_SUBSECTION", "from": "doc:report.pdf:s0", "to": "doc:report.pdf:s0.0"}
  ]
}
```

---

## Granite VLM settings

Environment variables for the vision-language model, next to `GLEANN_DOCLING_VLM` and `GLEANN_DOCLING_VLM_MAX_PAGES` (see above):

| Variable | Default | Meaning |
|---|---|---|
| `GLEANN_DOCLING_MODEL` | empty | path of the `.eifm` model file; `tokenizer.bin` is looked up next to it |
| `GLEANN_DOCLING_MODELS` | `~/.gleann/models/granite-docling` | directory `models download --vlm` writes to; for another directory, point `GLEANN_DOCLING_MODEL` at the file in it as well |
| `GLEANN_DOCLING_THREADS` | half the CPUs, minimum 4 | threads of a model run; `OMP_NUM_THREADS` applies when this is not set |
| `GLEANN_DOCLING_FORCE_VLM` | off | `1` reads every PDF page with the VLM, also pages that have a text layer (slow) |
| `GLEANN_DOCLING_REP_PENALTY` | 1.0 | repetition penalty of the decoder |

---

## ONNX page parser

```bash
make download-doc-models                                   # ~20 MB, SHA-256 verified
./bin/gleann-plugin-docs convert scan.pdf   # ONNX parser starts by itself once the models are installed
make bench-docparser PDF=paper.pdf PAGES=1-3               # accuracy/latency against the PDF's text layer
```

Needs `libonnxruntime` (set `GLEANN_ORT_LIB` or place it in `~/.gleann/lib`; `models download --ort` fetches it from NuGet, `GLEANN_ORT_URL` selects a mirror). Details, results and known
limits: [ONNX_BACKEND.md](ONNX_BACKEND.md).

## Remote inference server (optional)

The layout model and the two PP-OCR models (text detection and text recognition) can run on a server that
speaks the Open Inference Protocol (the KServe V2 REST API) instead of on this machine's ONNX Runtime. Servers
such as NVIDIA Triton Inference Server, OpenVINO Model Server, KServe and MLServer implement that protocol;
they are named as examples only, and this plugin claims compatibility with none in particular. The plugin keeps
everything around the models (resizing, normalisation, box and text decoding, reading order, tables), so the
server only runs the three models on FP32 tensors encoded as JSON.

```bash
gleann-plugin-docs config set infer_url https://inference.example:8443
gleann-plugin-docs config set infer_token -          # reads the key from standard input
```

| Setting (config file / environment) | Default | Meaning |
|---|---|---|
| `infer_url` / `GLEANN_DOCS_INFER_URL` | empty | server address (`http://` or `https://`, an optional path prefix, no user name, query or fragment). Empty: every model runs locally, exactly as before |
| `infer_stages` / `GLEANN_DOCS_INFER_STAGES` | `layout,det,rec` | which stages run remotely: `layout`, `det`, `rec` for the PP-OCR parser, `indra_det`, `indra_rec`, `indra_order` for the Indra engine (see below), comma separated. The others run locally, so `det,rec` keeps page layout on this machine. The Indra stages are never in the default |
| `infer_token` / `GLEANN_DOCS_INFER_TOKEN` | empty | the key, sent as `Authorization: Bearer <key>` |
| `infer_token_file` / `GLEANN_DOCS_INFER_TOKEN_FILE` | empty | a file holding the key (a systemd credential, a mounted secret); preferred over `infer_token`. Saved in the settings file it is used for the saved `infer_url` only |
| `infer_auth_header` / `GLEANN_DOCS_INFER_AUTH_HEADER` | `Authorization` | another header to carry the key as is (not `Host`, `Content-*`, `Inference-*` and the like) |
| `infer_allow_plaintext` / `GLEANN_DOCS_INFER_ALLOW_PLAINTEXT` | off | allow `http://` to a host that is not this machine when a key is set (the key and the page images then cross the network in clear) |
| `infer_binary` / `GLEANN_DOCS_INFER_BINARY` | off | send and receive tensors as raw bytes after the JSON part (the binary tensor data extension of NVIDIA Triton) instead of numbers as text; much faster for whole pages, only for a server that supports it. A call that the server refuses in this form is sent again as JSON; after two such calls in a row the plugin stays with JSON until it restarts and says so in the log and `/health` |
| `infer_model_layout`, `infer_model_det`, `infer_model_rec` / `GLEANN_DOCS_INFER_MODEL_LAYOUT`, `_DET`, `_REC` | `layout_publaynet`, `ppocrv5_mobile_det`, `ppocrv5_latin_rec` | model names on the server, optionally `name@version` |
| `infer_model_indra_det`, `infer_model_indra_rec`, `infer_model_indra_order` / `GLEANN_DOCS_INFER_MODEL_INDRA_DET`, `_REC`, `_ORDER` | `indra_det`, `indra_rec`, `indra_order` | Indra model names on the server, optionally `name@version` |
| `infer_indra_classes` / `GLEANN_DOCS_INFER_INDRA_CLASSES` | `auto` | the remote Indra recogniser's character set: `auto` (by the class count the server declares), `full` or `tr-en` |
| `infer_indra_order_lines` / `GLEANN_DOCS_INFER_INDRA_ORDER_LINES` | 256 | most lines one remote reading-order request carries (2 to 100000) |
| `infer_fallback` / `GLEANN_DOCS_INFER_FALLBACK` | `local` | what a remote stage does when the server is unavailable: `local` runs it on the local model when the files are already installed, `error` fails the conversion (503). See "When the server is unavailable" |
| `infer_timeout` / `GLEANN_DOCS_INFER_TIMEOUT` | 60 | seconds one model call may take, retries included (1 to 900) |
| `infer_max_inflight` / `GLEANN_DOCS_INFER_MAX_INFLIGHT` | 4 | concurrent calls, shared by every conversion (1 to 64); with a remote recogniser this is also the number of line workers |
| `infer_max_response_mb` / `GLEANN_DOCS_INFER_MAX_RESPONSE_MB` | 256 | upper limit on one response (1 to 4096) |

All of them are in the config file, the TUI ("Remote inference") and the settings API. Changes apply after a restart.
The other `infer_*` settings of the file also apply when the address comes from `GLEANN_DOCS_INFER_URL`, a key file
included; only a key saved in the file is not used then unless the file names the same address.

**When the server is unavailable (`infer_fallback`).** A remote stage whose call fails after its retries because the
server is down, unreachable, not ready, refuses the key, no longer serves the model or does not match what the plugin
needs is *unavailable*. What happens then is `infer_fallback`:

- `local` (the default): that stage runs on the local ONNX model for the page, if its `.onnx` file and ONNX Runtime
  are already installed. Nothing is ever downloaded at run time (a device may be offline); the model is opened the
  first time an outage needs it, and a file installed later (`models download`) is picked up by the next page. The
  state change is logged once per stage (`[infer] remote ... is unavailable (<kind>: ...)`, a line when the kind
  changes, and `... is back` when the remote answers again), not once per page or conversion, so a persistent
  misconfiguration does not fill the journal. A server that
  goes away in the middle of a document therefore gives a document whose first pages were read remotely and the rest
  locally, and a server that comes back is used again by the next page. If the file or ONNX Runtime is missing the
  conversion fails with 503 and `Retry-After`, and the message names the stage, the missing file with its path and the
  remote error. For the Indra recogniser a page is re-read whole by the local model, so no page mixes two readings.
- `error`: the conversion fails with 503 and `Retry-After`, and the message says that `infer_fallback=error` is why
  no local model took over. This covers every kind of outage, a refused key (`unauthorized`), a redirect, a model the
  server no longer serves (`model_missing`) and one that does not match (`model_mismatch`) included: for setups that
  must not run silently on the CPU.

With `local`, a refused key, a redirect or a mismatch is read locally too, so a misconfiguration does not fail the
conversions. It is visible in `/health` (below) and in the `[infer]` log lines; watch those. The fallback uses this
machine's CPU and memory, and the local sessions are closed again after `infer_fallback_idle` (default 10 minutes) without a page.

A scanned page, or a picture in an Office file, that a stage failed to read ends the conversion: an outage, or a local
model that opened and failed to run, is a 503, and so is a failure of the inference server (a 5xx or 408, a malformed answer, an Indra page over the order
limit with no local order model): a client may retry; a failure that belongs to the document (a stage that answers
400, 413, 415 or 422 for the input, a PDF that cannot be rendered, a picture that does not decode) is a 422 that names
the page; a failure of this service (a VLM that cannot
load, a full disk, a crashed `pdftoppm`, a local model that fails to run) is a 500. A document is never returned
with such a page missing. A page with a usable text layer keeps its text when only table detection fails.

**/health when the remote path is not in use.** The `inference` object has `status` (`ok` or `degraded`), `remote`
(`ready`, `not_probed`, or the kind of the outage: `unreachable`, `unauthorized`, `redirect`, `model_missing`,
`model_mismatch`, `timeout`, `not_ready`) and `stage_state`: for each remote stage `{"state": "remote"}`, or, while the
remote is unusable, `{"state": "fallback" | "unavailable", "kind": ...}` (`fallback`: it runs on the local model;
`unavailable`: no local model can run, so its conversions fail). While `status` is `degraded` the answer also has
`"degraded": true`. The top-level `status` stays `ok` and the HTTP code stays 200: the plugin is serving, and a host or
monitor that reads `status == "ok"` as running (gleann does) would otherwise flap. Alert on `degraded`.
`/health` reports the circuit as the last probe or call left it and never contacts the server: after the server
comes back it can read degraded until the next conversation's first call probes it (or the 30 s background probe
does), while that conversation then runs remote. It never reads remote for a stage that would run locally. `0s` and `0`
both mean "never unload" for `infer_fallback_idle`.

In both modes an outage never yields a successful conversion whose scanned pages are empty. A malformed answer (wrong
shape or datatype, not JSON) or a refusal of one call (a model error) is not an outage: it keeps its per-item
handling and is not sent to the local model. The fallback applies to the PP-OCR stages (`layout`, `det`, `rec`) and
to the Indra stages (`indra_det`, `indra_rec`, `indra_order`) alike, and to table detection on pages with a text layer.
`infer_fallback` is not among the settings that need the access token over HTTP: neither value sends a page anywhere
it was not already going.

A local fallback model stays loaded for `infer_fallback_idle` (`GLEANN_DOCS_INFER_FALLBACK_IDLE`, default `10m`, `0` =
until the plugin stops) after its last page and is then unloaded; the next outage opens it again. A page that is
running on it is never cut off: the unload waits for the page. While the server is down, the first call of a
conversation probes it (once) and the rest of that conversation runs on the local models without probing again, so a
server that drops packets costs one probe timeout (5 s) per conversation, not per page; the next conversation probes
again, and the 30 s background probe closes the circuit when the server is back. A model that the server swaps for
another while the plugin runs is noticed when a call fails: the metadata is probed again, and a mismatch is an outage
of kind `model_mismatch` (local models in `local` mode, 503 in `error` mode) until a probe finds the model again.

The local files are looked up where they always are: PP-OCR in `$GLEANN_DOCPARSER_MODELS`, else
`~/.gleann/models/docparser` (or embedded in a build with `-tags embedmodels`), Indra in `$GLEANN_INDRA_MODELS`, else
`~/.gleann/models/indra` (the vocabulary `meta.json` is needed anyway), and ONNX Runtime in `$GLEANN_ORT_LIB`, else next
to the executable, `~/.gleann/lib`, `/usr/local/lib`, `/usr/lib` and the multiarch directories. There is no system-wide
model directory: an image that ships the weights, for example under `/usr/share/gleann/models/`, points the plugin at
them with `GLEANN_DOCPARSER_MODELS` and `GLEANN_INDRA_MODELS` in its service environment. `models list` prints
`fallback: ready` or `fallback: missing <files>` when a stage runs remotely and the mode is `local`; the setup screen
shows the same line and `/models` lists the files as a set of their own. `models download` (with `--indra` for Indra)
fetches the files of the remote stages as well in that mode: that is the only way they are downloaded, and it is the
user's call.

**What the server must serve.** The same models the plugin runs locally (the default names are the file names
without `.onnx`), with their ONNX tensor names, FP32 inputs and outputs and the dynamic shapes they have today
(`GET /v2/models/{name}` is read at start-up and compared):

| Stage | Input | Output |
|---|---|---|
| `layout` | `image` `[1,3,800,608]` | eight tensors `transpose_0.tmp_0` to `transpose_7.tmp_0`: `[1,{7600,1900,475,130},5]` class scores and `[1,{7600,1900,475,130},32]` box distributions |
| `det` | the model's one input, `[N,3,H,W]` | its one output, `[N,1,H,W]` |
| `rec` | the model's one input, `[N,3,48,W]` | its one output, `[N,T,504]`: the 504 classes of the Latin dictionary (a different class count is refused) |

A model that does not match is refused with a message naming the stage, the model, the tensor, what the server
declares and what is needed. Models with fixed input sizes (for example a detector compiled for 960 x 960) and the
`chinese` profile (its character list lives inside the model) are not supported as remote stages.

**Behaviour.**
- At start-up the plugin checks `GET /v2/health/ready` and the metadata of each remote model (5 s in all) and
  reports it in `/health`. A server that is not up yet does not stop the plugin; it is probed again every 30 s, and
  also when a page needs it and the last check is older than 5 s.
- While the server is down or does not match and no local model takes over (`infer_fallback=error`, or the files are
  not installed), a conversion that needs OCR fails with 503 and `Retry-After` (at least
  5 s, the shortest time before the server is probed again); it never returns a partial document. A server that stays
  up but stops serving a model (HTTP 404 or "model not found/not ready" on a call, as after an unload or a rollout)
  counts as an outage too: the stage is marked not ready, `/health` shows it, and the next probe after 5 s finds the
  model again. `/health` also lists the OCR formats as missing meanwhile. The 503 text names the kind of failure
  ("connection refused", "model not found"), not the server's address. This includes pictures inside Office files. A PDF page that has a text layer keeps its
  text (only table detection is lost, which is counted in `/health` as `table_failures`). A model error on one page
  (the server answered but could not read it) is handled as before: the page is skipped, or the conversion fails when
  every page failed.
- A call is retried at most twice, and only after a connection error before any response or on HTTP 429, 502, 503 or
  504 (backoff 200 ms then 800 ms, `Retry-After` honoured up to 5 s, never past the call's deadline). Nothing else is
  retried, except a refused binary call, once as JSON (see `infer_binary`). After a call fails every attempt, later
  calls fail at once until a probe succeeds.
- Calls follow the request's own deadline and cancellation. A response is read through a limit computed from the
  request (the values it may carry, at 32 bytes each, plus 64 KiB, and never more than `infer_max_response_mb`).
- Redirects are never followed, because they would resend the page and, with a custom header, the key. TLS 1.2 or
  newer with the system roots. `HTTPS_PROXY` and friends apply, so the page images travel through the proxy too.
- The key is never logged, never put in an error, `/health` or `/settings`, never exported to child processes, and
  `config show` prints `******`. It is stored in `~/.gleann/docs.json` with mode 0600. Prefer `infer_token_file`.

**Changing it over HTTP.** The settings API shows the address and stages and lets a client change them, but a PUT that
changes `infer_url`, `infer_stages`, `infer_token`, `infer_token_file`, `infer_auth_header` or `infer_allow_plaintext`
needs the plugin's access token (`GLEANN_PLUGIN_TOKEN` or `--token`, sent as a bearer token); without a configured
token it is refused with 403, because it decides where document images are sent. The key is shown as set or not set;
a form that sends the empty value back keeps it, and a caller with the token can clear it by sending a blank value
(spaces only). When the address moves to another server the saved key is removed and the answer carries a `notice`
(two spellings of one address, such as a different case or a trailing slash, count as the same server and keep the
key; a key sent together with the new address is kept). A key file (`infer_token_file` or its variable) is not
removed with the address: the notice then says that the file will be sent to the new server. A key in the
`GLEANN_DOCS_INFER_TOKEN` variable stays with the process that was started with it. `config set` and the TUI do the
same and print the notice.

**Without ONNX Runtime.** There is no separate build: `onnxruntime_go` is always linked and loads the library at run
time, and the binary needs cgo for other reasons. What changes is what has to be installed: with all three stages
remote the plugin never loads ONNX Runtime and needs no `.onnx` file, only the 1.6 KB character list (downloaded with
the other models, or embedded with `-tags embedmodels`); a stage left local still needs both. The download at
start-up (off with `offline`) fetches only what the local stages use, and nothing while a local stage has no ONNX
Runtime to run on (unless the engine is `paddle`), and so do `models download|verify|list` (without `--profile all`),
the model catalog (`/models`) and the setup screen: they follow `infer_url` and `infer_stages` from the config file
or the environment, and with all three stages remote they ask for no ONNX Runtime and no `.onnx` file. Selecting the
Indra engine lists the files of its local stages (see below) and `--profile all` still lists everything.

### Indra OCR on the server

With `engine: indra`, the Indra detector, line recogniser and reading-order model can run remotely too: name
`indra_det`, `indra_rec` and `indra_order` (any subset) in `infer_stages`. The engine reads only the Indra stages
of the list (the PP-OCR stages apply to the PP-OCR parser) and runs the other stages on local ONNX Runtime
sessions. With an address and no Indra stage named, the Indra models run locally as before. Everything around the
models (deskew, ink maps, line crops, CTC and order decoding, line splitting, blocks, Markdown) stays in the plugin.
Tensors are FP32, NCHW and grey (one channel); the tensor names are read from the model metadata. A dimension
the server declares as `-1` gets the natural size. A fixed height, width or line count is refused at start-up
(the plugin neither pads nor resizes to a compiled shape).

| Stage | Input | Output |
|---|---|---|
| `indra_det` | `[1,1,-1,-1]`: the page ink map (0 = paper), height and width multiples of 32 | `[1,C,h/2,w/2]`, C from 3 to 16: core logit, distance to the line top, distance to the line bottom |
| `indra_rec` | `[1,1,96,-1]`: one line crop (ink 0 to 1) at its natural width, one request per line | `[1,T,C]`, `[1,1,T,C]` or `[1,C,1,T]` (classes on axis 1, NCHW like the other two stages): logits per step over C classes, class 0 the blank. The axis of the classes must be clear from the declared shape (`[1,-1,-1,-1]` is refused) |
| `indra_order` | `[1,1,-1,722]`: one packed row per line: 16 line features, a line flag (1), an image flag (1), the 12 x 48 line thumbnail, and 4 x 32 sin/cos position features of the box corners | one output `[1,N,2N+10]` (or `[1,N,1,2N+10]`): per line the N order logits, the 10 block-class logits and the N same-block logits side by side on the last axis; or the three outputs `a` `[1,N,N]`, `cls` `[1,N,10]`, `same` `[1,N,N]` as the local model has them |

**Padding and bucket sizes.** A server that pads to a compiled size must pad the page map right and below with 0
(no ink) and the recogniser crop to the right with -1 (the step mask); the plugin sends natural sizes and pads nothing.
It accepts answers at a bucket size larger than the input: the detector map is cut to the page's top-left corner,
the recogniser's first (w+3)/4 steps are read, and an order answer for N lines is cut to the first n rows and columns
(the response caps allow for it, up to `infer_indra_order_lines` lines: set `infer_indra_order_lines` to at least the
server's order bucket size, or every page is a bad answer without the local fallback).

The local reading-order model takes four inputs, one of them a boolean mask; the JSON/FP32 wire cannot carry that,
so a remote order model must take the packed row.

**Recogniser classes.** An accelerator build of the recogniser may serve a reduced vocabulary. The plugin knows two
class sets: the full vocabulary (1698 classes) and the Turkish + English subset (347 classes: the blank and 346
tokens, in vocabulary order: printable ASCII, the Turkish letters and circumflexed vowels, common typographic
symbols and the LaTeX tokens made of those). `infer_indra_classes: auto` picks by the class count the server
declares (a dimension of `-1` is checked on every response); `full` and `tr-en` insist on one. Any other count is
refused. The subset needs the 1.2.0 `meta.json` vocabulary, which holds all of its tokens in order.

**Reading-order limit.** The order model compares every line with every other, so a page's order is global. A page
with more lines than `infer_indra_order_lines`, or one the server refuses (HTTP 400, 413 or 422), is therefore
ordered whole by the local order model rather than cut into chunks (chunks would lose the order between them). That
needs `order.onnx` and ONNX Runtime on this machine: setup always lists `order.onnx` and `meta.json` (the
vocabulary), and the detector and recogniser files only when those stages are local. With all three stages remote,
ONNX Runtime is not requested by setup, and a page over the limit is ordered by the local model when ONNX Runtime and
`order.onnx` are installed (the runtime is loaded the first time it is needed) and fails with a message that says what
is missing otherwise; raise `infer_indra_order_lines` to the server's real limit or install both. A server that is down, not ready, refuses the
credential or no longer serves a model is an outage: the stage falls back to its local model under `infer_fallback=local`
(when `det.onnx`, `rec.onnx`, `order.onnx` and ONNX Runtime are installed) and fails the conversion with 503 otherwise,
as for the PP-OCR stages; a bad answer fails that page only.

**Limits.** JSON with FP32 is the only encoding. It proves that the remote path reads a page exactly as the local one
does, not that it is faster: a dense page moves hundreds of megabytes of decimal text, which can cost more CPU than the
models save, especially on a small device. A down server falls back to the local models only when `infer_fallback` is
`local` and their files are installed; the plugin never downloads them by itself. Tesseract does not use the server.

## Running Tests & Benchmarks

```bash
# Run unit tests (parser, HTTP server, ONNX page parser)
make test

# Benchmark document extraction across the sample corpus (testdata/documents):
make bench

# Standard Go engine microbenchmarks:
make bench-engine

# The ONNX integration tests need the models and libonnxruntime; without them they skip
make download-doc-models

# Run all tests including E2E and VLM integration
make test-all
```

---

## License

The code of this plugin is under the [MIT License](LICENSE). The models, tools and libraries it downloads, links or calls keep their own licences: `bitllm.c`, the default Layout + PP-OCR models and Tesseract are Apache-2.0, ONNX Runtime is MIT, and the optional Indra OCR weights are under Datalab's modified OpenRAIL-M license, which has commercial limits (see [ONNX_BACKEND.md](ONNX_BACKEND.md)).
