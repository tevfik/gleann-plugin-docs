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
   - *Scanned page (no text layer)*: read by the Granite-Docling VLM (loaded on first use) by the ONNX OCR parser when it is installed; the VLM reads them only when the parser is missing or `GLEANN_DOCLING_VLM_MAX_PAGES` (default 0) allows it. If neither is available the page is skipped with a warning.
3. **Pure Go Office parsers**: DOCX, XLSX, PPTX, HTML, EPUB are read in-process without third-party converters. Legacy `.xls` is read natively; `.doc` and `.ppt` are converted to their OOXML twin by a headless LibreOffice when one is installed. Pictures embedded in DOCX/PPTX are read with the page reader and appended as `## Embedded image: <name>` sections (not at their original position).
4. **Hierarchical Graph Generation**: Emits `Document` and nested `Section` nodes with `HAS_SECTION` and `HAS_SUBSECTION` edges ready for Gleann's KùzuDB knowledge graph.
5. **Table-Aware Extraction**: Tables are cleanly extracted in markdown table syntax, preserving tabular data integrity during chunking. OTSL tables with merged cells (`lcel`, `ucel`, `xcel`) are rendered as HTML tables with `colspan`/`rowspan`.
6. **Optional ONNX page parser (CPU, ~0.5–1 s/page)**: layout detection + PaddleOCR through ONNX Runtime for scanned pages and images (~23 MB total). Starts automatically when its models and `libonnxruntime` are installed (`GLEANN_DOCLING_ONNX=1` forces it on and downloads missing models, `=0` turns it off). See [ONNX_BACKEND.md](ONNX_BACKEND.md) for setup, measured accuracy and limits. `gleann-plugin-docs tui` is an interactive setup for it (engine, models, VLM, plugin registration); an optional Indra OCR engine is described there too.

---

## Supported Formats

| Format | Reader | Needs |
|---|---|---|
| `.pdf` | text layer (`pdftotext`); pages without text go to the page reader | `pdftoppm` for scanned pages |
| `.docx` `.xlsx` `.pptx` `.html` `.htm` `.epub` `.csv` `.txt` `.md` `.json` | native Go parsers | nothing |
| `.odt` `.ods` `.odp` `.rtf` | anydoc (in-process with `-tags anydoc`, otherwise the `anydoc` CLI) | `anydoc` on PATH; otherwise 503 |
| `.xls` | native Go BIFF8 reader (values, cached formula results, ISO dates); LibreOffice only as fallback for files it rejects | nothing |
| `.doc` `.ppt` | LibreOffice converts to OOXML, then as above | `soffice` (or `GLEANN_SOFFICE`); otherwise a clear error |
| `.png` `.jpg` `.jpeg` `.tif` `.tiff` `.bmp` `.webp` | page reader (ONNX OCR, the VLM, or Tesseract) | `libonnxruntime`, `GLEANN_DOCLING_VLM=1` or the `tesseract` engine |
| pictures inside `.docx` / `.pptx` | page reader, images smaller than 200 px skipped, at most 40 per file | same |

**Which page reader?** Scanned pages go to the ONNX parser when it is installed (the Granite VLM only when it is missing or `GLEANN_DOCLING_VLM_MAX_PAGES` > 0); see the
per-page routing above. Measured on a bilingual two-column paper: the ONNX parser reaches ~68 % word recall in ~1 s/page, the VLM 12 % in 12-27 s/page
(it is weak on dense pages and on Turkish body text), while on clean English scans both read the page well. Set `GLEANN_DOCLING_VLM=0` to keep the
ONNX parser as the only reader. For scanned documents in Turkish and other languages, `engine: "tesseract"` (needs the `tesseract` command; languages in `GLEANN_TESSERACT_LANGS`, e.g. `tur+eng`) reads scanned pages, images and embedded pictures instead; see [ONNX_BACKEND.md](ONNX_BACKEND.md#tesseract-engine-optional). Not supported: scanned PDFs inside Office files, EMF/WMF/SVG pictures, password-protected files.

---

## Installation & Build

**Prerequisites:** Go 1.22+ and a standard C compiler (for `bitllm.c`). Optional: `pdftotext` and `pdftoppm` (poppler-utils) for PDFs, LibreOffice for `.doc/.xls/.ppt`, `libonnxruntime` for OCR.

```bash
# 1. Build the standalone binary
make build

# 2. Register with gleann (registers with priority 10 in ~/.gleann/plugins.json)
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

Restart gleann (or `--serve`) afterwards; `update` reports missing OCR files and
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
```

---

## HTTP API

The plugin implements Gleann's standard plugin protocol:

### Authentication and access

Every route, `/health` included, requires a loopback `Host` (`localhost`, `127.0.0.1`, `[::1]`, spelled in lower case; anything else gets 403, which stops DNS rebinding). Every route except `/health` also requires, when a token is configured, `Authorization: Bearer <token>` (401 otherwise). The token is the `GLEANN_PLUGIN_TOKEN` that gleann sets when it starts the plugin, or the one given with `--token` / `GLEANN_DOCS_TOKEN`; either is accepted. Without any token the plugin keeps its old open behaviour and logs a warning at startup. A reverse proxy that forwards a non-loopback `Host` gets 403.

### Limits and status codes

| Limit | Default | Override |
|---|---|---|
| upload size | 256 MB | |
| image size (width x height) | 50 megapixels | `GLEANN_DOCS_MAX_PIXELS` |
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

The class is decided from the file extension and the server's OCR/VLM configuration (the same answer as `IsAvailable`, taken without waiting for a model run) before a slot is taken. There are no per-request options. `/health` reports `max_concurrency` (heavy + light) and `concurrency` with `max_concurrency`, `max_queue`, `running` and `queued` for each class.

- A request takes a ticket of its class as soon as the file part's headers have been read (running + waiting at most `MAX_<class> + <class>_QUEUE`). With no ticket free it gets `429 Too Many Requests` at once, before the file body is read; a full heavy queue never refuses a light request and the other way round.
- It then uploads (bounded by the 256 MB cap) and waits for a run slot of its class in arrival order. The upload is read in full before the wait, so a client that disconnects while queued is noticed and its seat is released; its conversion never starts. A client that stalls is aborted with `408` after the idle timeout and releases its ticket.
- `Retry-After` (seconds, always 1..60) is on every 429 and every 503: the class's queue position / the class's concurrency x the class's recent median conversion time. A 503 written before the class is known (shutdown, no engine) uses the longer of the two estimates.
- On SIGINT/SIGTERM, waiting requests that have not started get `503` with `Retry-After`, and no new conversion starts during the grace period; running ones finish.

Worst-case resources per instance: each upload is written once, straight into the plugin's per-user temp directory (never into the system temp directory), so disk is up to (`MAX_HEAVY + HEAVY_QUEUE + MAX_LIGHT + LIGHT_QUEUE`) x 256 MB. At the defaults on a 16-core host that is (2 + 8 + 8 + 8) x 256 MB = 26 x 256 MB = 6.5 GiB. RAM is only the running conversions: up to (`MAX_HEAVY + MAX_LIGHT`) x (per-conversion caps: 64 MiB Markdown budget plus the builder's copies and the zip data being read, up to 1 GiB of zip data; see the limits above), 10 conversions at the defaults on a 16-core host. Heavy conversions also hold page images and, with the VLM, model state, so lower `GLEANN_DOCS_MAX_HEAVY` first, and `GLEANN_DOCS_MAX_LIGHT` on small machines.

`/convert` answers 413 for an input over a limit, 422 for a damaged file (a truncated or garbage PDF, an encrypted PDF, a bad zip; or a missing `file` field), 503 when the format needs a backend this install lacks (scanned PDF without OCR, `.odt` without `anydoc`, `.doc` without LibreOffice), 504 when the request deadline passes, 400 for an unsupported extension.

A conversion that is cancelled (the client disconnected, or the plugin is shutting down) answers 503 (with `Retry-After`) and an empty body, also when the cancelled child process (pdftotext, pdftoppm, LibreOffice, anydoc) reports a failure; it is never 422 or 500. A timeout answers 504. An image whose decoder panics is 422; an image over the pixel budget is 413.

Temporary files live in `<temp dir>/gleann-plugin-docs-<uid>/<port>/` (the user name replaces the uid on Windows); the plugin empties the port directory at startup and when it shuts down. The per-user root must be a real directory owned by the current user and not writable by group or others; otherwise the plugin logs it, uses the system temp directory and skips the cleanup of leftovers from earlier versions (which only ever removes plain files and directories with this plugin's own names, never symbolic links). On SIGINT/SIGTERM it lets running conversions finish for `GLEANN_PLUGIN_STOP_GRACE` (default 10 s, as gleann uses) minus one second, then cancels them.

### `GET /health`
Returns the plugin status and which backends are really usable, for example `{"status": "ok", "plugin": "gleann-plugin-docs", "backends": {"docling-vlm": false, "onnx-docparser": true, "pdftotext": true, "pdftoppm": true, "libreoffice": false, "anydoc": false}, "missing": [".doc", ".odt", ".ods", ".odp", ".rtf", ".ppt"]}`. `missing` lists the formats that fail for want of a backend. The status stays `ok` while the process runs. `/health` only reports state: it does not wait for a model run in progress (the VLM then counts as usable).

### `GET /info`
Returns plugin capabilities and supported extensions:
```json
{
  "name": "gleann-plugin-docs",
  "version": "2.0.0",
  "extensions": [".pdf", ".docx", ".doc", ".xlsx", ".xls", ".pptx", ".ppt", ".epub", ".html", ".htm", ".png", ".jpg", ".jpeg", ".tif", ".tiff", ".bmp", ".webp", ".odt", ".ods", ".odp", ".rtf", ".csv", ".txt", ".md"],
  "capabilities": ["document_extraction", "table_detection", "ocr"]
}
```

### `POST /convert`
Extracts structured hierarchy from a document.

**Request:** `multipart/form-data` with the document in the `file` field:
```bash
curl -F "file=@/path/to/report.pdf" http://localhost:<port>/convert
```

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

## ONNX page parser

```bash
make download-doc-models                                   # ~20 MB, SHA-256 verified
./bin/gleann-plugin-docs convert scan.pdf   # ONNX parser starts by itself once the models are installed
make bench-docparser PDF=paper.pdf PAGES=1-3               # accuracy/latency against the PDF's text layer
```

Needs `libonnxruntime` (set `GLEANN_ORT_LIB` or place it in `~/.gleann/lib`). Details, results and known
limits: [ONNX_BACKEND.md](ONNX_BACKEND.md).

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

