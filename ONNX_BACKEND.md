# ONNX page-parser backend

An opt-in, CPU-only path for pages that have no text layer (scans, photos, image PDFs). A layout
model finds the blocks of a page, a light OCR (PaddleOCR via ONNX Runtime) reads them, and the
result is stitched into Markdown in reading order. It is an alternative to sending every such page to
the Granite-Docling VLM, which costs 10–17 s per page on CPU.

This document covers how to use it, how well it works (measured), what it cannot do, and what has
**not** been evaluated.

## Status

| Part | State |
| --- | --- |
| Layout detection (PicoDet / PubLayNet), OCR (PP-OCRv5 latin, PP-OCRv4 chinese), reading order, text/list/title/table assembly | Implemented and measured on x86-64 |
| OTSL → Markdown/HTML table state machine (`lcel`, `ucel`, `xcel`, `ched`, `rhed`, `srow`, `ecel`, `fcel`, `nl`) | Implemented, unit-tested |
| Model download with SHA-256 check, `make download-doc-models` | Implemented, tested against the real hosts |
| Models linked into the binary (`-tags embedmodels`) | Implemented, verified with an empty model directory |
| Deep path: tables sent to Granite-Docling through eif-runtime | **Wired but not evaluated** (see below) |
| ARM64 | **Not tested** (only x86-64 was available) |

The backend is **off by default**. Nothing changes for existing users until `GLEANN_DOCLING_ONNX=1` is set.

## Using it

Requirements: `libonnxruntime` (tested with 1.26.0 and 1.31.0; looked up in `$GLEANN_ORT_LIB`, next to the
executable, `~/.gleann/lib`, then the system library directories) and poppler (`pdftoppm`, already
required by the plugin). `gleann-plugin-docs models download` installs the runtime too when it is
missing: the official Microsoft 1.31.0 NuGet package (`microsoft.ml.onnxruntime`, the GitHub release
URLs return 404) for linux arm64/amd64 or macOS arm64, SHA-256 pinned (about 160 MB download),
written to `~/.gleann/lib` (`models download --ort` fetches only the runtime; the setup screen's
"Download models" does the same). `gleann plugin install docs` runs this step for you. Behind a firewall,
set `GLEANN_ORT_URL` to an internal mirror or a local path of the same `.nupkg` (the pin still applies).

```bash
make download-doc-models            # ~20 MB into ~/.gleann/models/docparser (PROFILE=latin|chinese|all)
GLEANN_DOCLING_ONNX=1 ./bin/gleann-plugin-docs convert scan.pdf
```

| Variable | Default | Meaning |
| --- | --- | --- |
| `GLEANN_DOCLING_ONNX` | off | Enable the ONNX page parser for scanned pages and images |
| `GLEANN_DOCLING_OCR_PROFILE` | `latin` | `latin` (PP-OCRv5, Turkish and 30 other Latin-script languages) or `chinese` (PP-OCRv4, Chinese + English) |
| `GLEANN_DOCLING_DPI` | `150` | Resolution PDF pages are rasterised at |
| `GLEANN_DOCLING_ONNX_DEEP` | off | Send table blocks to the VLM (needs `GLEANN_DOCLING_VLM=1`) |
| `GLEANN_DOCLING_FIGURE_TEXT` | on | On digital PDF pages, read the layout regions that hold no text-layer word (charts, screenshots, pictures of tables) with the page parser and add their text under the page as `> Picture text:` blocks; `0` switches it off. Not with the Tesseract engine (no layout blocks) |
| `GLEANN_DOCLING_LAYOUT_ALL_PAGES` | off | Run the page parser on every digital PDF page. By default only digital pages with a picture (`pdfimages -list`: images of at least 64 px a side that are not repeated on most pages) or table-like text (at least 10 short lines with a digit, a third of the page or more) are rendered for tables and picture text; the others keep their text layer without a render |
| `GLEANN_DOCPARSER_MODELS` | `~/.gleann/models/docparser` | Model directory |
| `GLEANN_DOCPARSER_OFFLINE` | off | Never download missing models (by default they are fetched on first use) |
| `GLEANN_DOCLING_ONNX_ENGINE` | `auto` | `auto` (default), `indra` (Datalab Indra 1.2.0 ONNX models), or `tesseract` |
| `GLEANN_DOCLING_PREFER_INDRA` | off | In `auto` mode, prefer installed Indra models before Layout + PP-OCR |
| `GLEANN_ORT_LIB` | auto | Path of the ONNX Runtime library |

`make build-embedded` produces `bin/gleann-plugin-docs-embedded` with the models linked in (about
+20 MB, 12 MB → 32 MB); it needs no download, only `libonnxruntime`. The default binary stays small.

`gleann-plugin-docs models list|verify|download [--profile latin|chinese|all] [--dir DIR]` manages the files.

## Setup screen and config file

`gleann-plugin-docs tui` is an interactive setup in the style of `gleann-plugin-sound tui`: choose the page
parser, the PP-OCR profile, the Granite VLM and the PDF DPI, see which models are installed, download them
(SHA-256 checked) and register the plugin in `~/.gleann/plugins.json`. It writes the rows you changed to
`~/.gleann/docs.json`; `GLEANN_DOCS_CONFIG` points elsewhere. The menu's Settings screen has every setting. Without a terminal use `gleann-plugin-docs config show` and
`config set <engine|prefer_indra|ocr_profile|tesseract_langs|tesseract|dpi|vlm|deep_tables|indra_license_accepted> <value>`.

A variable that is set always wins over the file. Engines: `auto` (layout + PP-OCR when installed, the
default; or Indra first when `prefer_indra` is enabled and Indra weights are installed), `paddle` (same, downloads what is missing), `indra`, `tesseract` (external command, see below), `off`. `indra` without its models falls
back to layout + PP-OCR when that is installed, so scanned pages are never silently dropped.

### Choosing an OCR engine (measured CPU comparison)

| Engine | Weight size | 150-DPI CPU latency | Turkish & Latin diacritics (`ı/i`, `ş/s`, `ğ/g`) | Tables & layout | License |
| --- | --- | --- | --- | --- | --- |
| `layout-latin` (`PP-OCRv5`, default) | ~20 MB | ~0.99 s / page | Good: `ı`, `İ` and `ş` are corrected in Turkish text | Layout blocks + Markdown/HTML tables | Apache-2.0 |
| `indra` (Indra OCR 1.2.0) | 8.3 MB | **~0.41 s / page (~2.5× faster)** | **High accuracy** (deskew + 347/1698-class recogniser) | Reading-order model + clean HTML/Markdown tables | Datalab modified OpenRAIL-M (free under USD 5M revenue/funding & non-competing use) |
| `tesseract` (`tur+eng`) | external pkg | ~0.8–1.5 s / page | High with `tesseract-ocr-tur` installed | Plain reading order (no layout/figure blocks) | Apache-2.0 |

To prefer Indra automatically whenever its weights are installed while keeping automatic fallback to Layout + PP-OCR:

```bash
gleann-plugin-docs config set indra_license_accepted true
gleann-plugin-docs models download --indra
gleann-plugin-docs config set prefer_indra true
```

`gleann-plugin-docs --install` registers the plugin with a 900 s request timeout (gleann's default of 120 s
cut off scanned PDFs of roughly 70 pages at about 1.7 s per page on a 20-core ARM box).

## Remote inference (optional)

Instead of running the layout, detection and recognition models on local ONNX Runtime sessions, the plugin can
call a server that speaks the Open Inference Protocol; see "Remote inference server" in the README for the
settings, the model contract and the failure behaviour. In the code, `internal/oip` is the client (pure Go, no
dependency on this package), `docparser` holds one runner interface per stage with a local ONNX Runtime
implementation and a remote one (`runner.go`, `remote.go`), and a remote stage never initialises ONNX Runtime.
`TestRemoteMatchesLocalONNX` serves the same model files from an in-process server backed by ONNX Runtime and
requires the page's Markdown to be byte for byte the one the local parser produces (it needs the models and the
library, like the other integration tests). The JSON/FP32 wire format proves parity, not speed.

The Indra engine's three stages (`indra_det`, `indra_rec`, `indra_order`) can run remotely as well (`internal/indra/remote.go`;
README, "Indra OCR on the server"). They are served grey, NCHW, one line or page per request, with the reading-order
model packed into one input row per line. The local order model stays the fallback for pages over the line limit,
so `order.onnx` is kept in the Indra model list. `TestEndToEndSubsetAndFullVocabulary` and the order tests in
`internal/indra/remote_test.go` run the whole engine against a fake server, with the order of the result asserted.

**Outage and the local fallback** (`infer_fallback`, README "When the server is unavailable"). A call that fails with
`oip.ErrInferUnavailable` (down, unreachable, not ready, key refused, model gone or mismatching, after the client's
retries) is the only trigger; `oip.ErrBadResponse` and a `StatusError` of one call keep their per-item handling. In the
PP-OCR parser the three runner interfaces (`runner.go`) are wrapped in `fbLayout`, `fbDet` and `fbRec` (`fallback.go`):
on an outage the wrapper opens the local ONNX runner once (never downloading: `loadModel` and `initORT` only read), after
`FallbackMissingError` has checked the file and ONNX Runtime so that the 503 names the missing file. In `internal/indra`
the same switch sits in `detectAt`, `Recognize` (the whole page is re-read locally) and `orderLogits`; `ensureLocalDet`,
`ensureLocalRec` and `ensureLocalOrder` open the sessions on demand, and a failed open is not remembered. `Remote.NoteStage(stage, err)` keeps the last
state of each stage and logs only a change (to fallback, a new kind, back to the remote); the same state is silent. A
local model that opens but fails to run is wrapped by `FallbackRunFailed`, which stays an `ErrInferUnavailable` (503). In
the engine `pageFailure` ends the conversion for any other error of a page that needed OCR (`ErrPageUnreadable`, 422);
`/health` derives `status` and `stage_state` from the circuit and the fallback status (`InferenceStatus`). `Remote.Fallback()` of a
remote built without a mode is `error` (the behaviour before the setting); the settings layer defaults to `local`. The
tests use the real PP-OCR models and ONNX Runtime where installed (`GLEANN_DOCPARSER_MODELS`; they skip otherwise), stand-in
local stages built from the fake models for Indra (`localStages` in `internal/indra/fallback_test.go`), and
`TestOutageFallbackMatchesAllLocalRealModels`, which needs the 1.2.0 Indra models in `GLEANN_INDRA_MODELS` and skips
without them.

## Tesseract engine (optional)

Select `engine: "tesseract"` (or `GLEANN_DOCLING_ONNX_ENGINE=tesseract`) to read scanned documents with the
external [Tesseract](https://github.com/tesseract-ocr/tesseract) command instead of the ONNX models. It is meant
for scanned documents in Turkish and other languages whose letters the Latin PP-OCR model drops or confuses
(for example the dotless `ı`): with `tur+eng` Tesseract reads them correctly. Nothing is linked: the plugin runs
the `tesseract` executable, so no ONNX Runtime or model download is needed.

| Setting (config file / env) | Meaning |
|---|---|
| `tesseract_langs` / `GLEANN_TESSERACT_LANGS` | languages joined by `+`, default `eng`; only `A-Z a-z 0-9 _` and `+` are accepted (so `script/Latin`-style names are not). Each needs its language package (`tesseract-ocr-tur`, `tesseract-lang`, ...). `eng` is the default because it ships with every Tesseract package, so the plugin works without extra installs. |
| `tesseract` / `GLEANN_TESSERACT_BIN` | path of the executable (not editable over HTTP: `config set`, the config file or the variable); empty = `tesseract` (`tesseract.exe` on Windows) on PATH |

**Where it applies.** Tesseract takes the place of the ONNX page parser (the Granite VLM, when enabled with
`GLEANN_DOCLING_VLM=1`, still reads images and the first `GLEANN_DOCLING_VLM_MAX_PAGES` scanned pages first; keep it
off to use Tesseract for everything): scanned PDF pages (those without a text
layer), standalone images (`.png .jpg .tif .bmp .webp`) and pictures inside `.docx`/`.pptx`. Pages with a
text layer still use the exact `pdftotext` text. Tesseract finds no tables, so the layout-model table
rebuild on digital pages is not run. It returns plain text; there are no layout blocks.

**How it runs.** Per page, the plugin writes the rendered page (at the configured DPI, passed as `--dpi`) to a
temporary PNG and runs `tesseract <png> stdout -l <langs> --dpi <n>` without a shell. A run is limited to 2
minutes and the request's own deadline, its output to the conversion's Markdown size limit (a page that exceeds it
is dropped from a PDF, and an oversize image answers 413), and a cancelled request kills the process. Each run gets
`OMP_THREAD_LIMIT=1` unless that variable is already set.

**When it is missing.** The plugin still starts. Conversions that need OCR fail with 503 and a message naming
the executable and how to install it (`apt install tesseract-ocr tesseract-ocr-tur`, `brew install tesseract
tesseract-lang`, `winget install UB-Mannheim.TesseractOCR`, `choco install tesseract`); `/health` reports
`"tesseract": false` and lists the scanned-PDF and image formats under `missing`. A missing language package
fails the same way. Text-layer PDFs and Office files are unaffected, and the default engine is unchanged.

## Indra OCR engine (optional)

[`datalab-to/indra-ocr`](https://huggingface.co/datalab-to/indra-ocr) 1.2.0 runs as three ONNX models (line
detector, CTC recogniser, reading order; 9 MB) straight from Go, with no Python. Select it with
`engine=indra` in the setup screen or `GLEANN_DOCLING_ONNX_ENGINE=indra`; fetch the models with
`gleann-plugin-docs models download --indra` (Hugging Face revision a04fa100e778, the "Indra OCR 1.2.0 models" commit; tag v1.2.0 carries the same files; pinned by revision, SHA-256 and size).
Models downloaded for an earlier plugin version are the pre-1.2.0 weights: the plugin does not load them, and
`models download --indra` fetches the 1.2.0 files over them.

What the 1.2.0 port does:

- **Recogniser.** The 1.2.0 recogniser returns logits; the line is the greedy CTC decode and a line's
  confidence is the mean softmax peak of its characters. Lines under 0.5 keep their box and get no text.
- **Reading order.** The 1.2.0 order model also looks at a 12 x 48 thumbnail of each line (box plus a quarter
  line height above and below, bilinear, ink = 1), built from the page.
- **Deskew.** Before detection the page's tilt is estimated: every 2 degrees over +-45 on a small thumbnail,
  then 0.5 and 0.1 degree steps around the best angles on an 800 pixel one, each angle scored by how sharply the
  row-by-row ink profile changes. The angles of a pass are scored in parallel (at most 8 goroutines). A tilt of
  0.3 degrees or more is corrected with a bilinear warp that equals OpenCV 4.x `warpAffine` byte for byte; table
  boxes are mapped back onto the page as it was given. `GLEANN_INDRA_DESKEW=0` switches the correction off.
- **Turned pages.** A page scanned at 90, 180 or 270 degrees reads as noise or nothing. When the five most
  line-like lines of a page have a mean confidence under 0.8, five lines are read in each other orientation, and
  the page is read again in the one that reads best, if that is a clear step (the rule of the default OCR). That
  reading is taken when it has more well-read characters than the first one. A page that reads well is questioned
  too when it has under 200 characters and its lines hold less than 30 % of its ink: on a sideways page the detector
  may find only a stamp along the edge. The sideways turns are tried then, and the new reading needs twice the
  characters. Any other upright page that reads well is read once. Only whole pages read by OCR are turned, not the
  regions of a page with a text layer. `GLEANN_INDRA_DESKEW=0` switches this off too.
- **Timings.** `GLEANN_INDRA_TIMINGS=1` logs, per page, the time of grey conversion plus deskew, detection,
  and recognition plus reading order.

**License.** The code is Apache-2.0, the weights are under a modified OpenRAIL-M license: free for research,
personal use and organisations under USD 5M revenue and funding, not for use that competes with Datalab's
API. That is why the models are never downloaded silently: the setup screen and the command print the notice,
and the screen asks for a `y`.

Measured on this ARM64 box with the pre-1.2.0 weights and no deskew (3 pages, so a hint, not a benchmark; not
repeated for 1.2.0): the Go port matched the Python
reference (box error <= 0.04 px, identical text and Markdown with the n-gram LM and script routing off).
Word recall against the PDF text layer, 0.4-0.6 s per page including model load:

| Page | Indra (Go) | layout + PP-OCR |
| --- | --- | --- |
| scanned report | 0.989 | 0.989 |
| Turkish paper, p1 | 0.846 | 0.757 |
| Turkish paper, p2 | 0.721 | 0.576 |

A check of the deskew on synthetic pages (10 A4 pages at 200 dpi, text set in DejaVu Serif, tilted 0.9 to 2.3
degrees, blurred, noisy, JPEG; 6 Turkish and 4 English): without deskew the 1.2.0 models read the Turkish pages at
37.5 % and the English ones at 22.4 % character error against the text that was set, with deskew at 0.04 % and
0.00 %; a page took about 0.3 s with deskew on 8 cores. Real scans are less tilted than these, so read it as proof
that the correction works, not as the error rate to expect.

Not ported: script routing and the CJK/RTL/world recognisers, the n-gram LM beam search, page orientation
(90-degree turns), and the math and table heads. The model card names Turkish and Czech diacritics as a weak
spot. Run it on your own pages before making it the default.

## How it works

```
page image ─► layout model ─► blocks: text · title · list · table · figure
                  │
                  ├─ text / title / list ─► DB text detector ─► line crops ─► CTC recogniser ─► Markdown
                  ├─ table ───────────────► OCR lines rebuilt into a grid ─► Markdown table
                  │                         (or the VLM when the deep path is on)
                  ├─ figure ──────────────► skipped
                  └─ text the layout model missed ─► page-wide detection ─► read as extra blocks
blocks ─► XY-cut reading order ─► Markdown
```

Three behaviours exist because measurements showed the layout model alone loses text:

- **Coverage safety net.** The layout model was trained on PubLayNet, which has no reference lists,
  running headers or side notes. The first test page lost its entire reference list (word recall 19 %).
  The parser now also detects text lines on the whole page and reads those no block covers. A page-sized
  "figure" (a brochure's background photo) does not count as covering the text on it.
- **Headers and footers are dropped.** Recovered lines in the top and bottom 8 % of the page (running
  titles, page numbers, download notices) are index noise and are removed.
- **Column-aware reading order.** A recursive XY-cut reads a two-column page column by column, with
  full-width titles and tables separating bands. Sorting by Y alone interleaved the columns.

## Which PDF pages are read as scans

A character count cannot tell a scan from a text page: a scanned page with a stamped title, a header or a footer
block has a short or partial text layer, and so does a real cover page or a short last page. Two measures separate
them: a scan is a raster image (or a few strips of one) that covers the page, and its text layer covers only a small
part of it. A PDF page goes to the page reader when

- it has no text layer at all, or
- raster images cover at least 50% of the page **and** the text blocks of its layer cover less than 10% of the page
  (`GLEANN_DOCS_SCAN_TEXT_COVERAGE`, config key `scan_text_coverage`, a number between 0 and 1; a bad value warns
  once and the default stands), **or** that block coverage is unknown (see below): the page is read rather than
  trusted.

A page with no page-sized picture is never read, however short its text: a cover page, a short last page, a page
number page.

Why 10%: measured on pages with a picture over half of them (the tools below), stamps, headers, footers, page numbers
and filled forms over a scanned background cover at most 3.6% of the page; real text pages over a background and
searchable scans start at 0.7% and run on continuously (a 500-page templated report measures 27% on every page, and
reading it with local OCR at about 5 s a page would take 41 minutes). 10% is about three times the largest stamp-class
value and reads none of the 500 templated pages. About 6% of real thin pages (a title, a divider, an index page) fall
below it and are read too, which is safe: the page keeps every line of its text layer (see below).

Known limit: a page whose earlier OCR layer covers only part of it (a partial OCR pass) measures up to 40%, the same as
real pages, so no cutoff separates the two; such a page keeps its layer, as before.
Known limit: a scan that covers under half of its page (a receipt or an ID card placed on an A4 sheet) with a short
typed caption is taken for a text page, as before.

The numbers come from three poppler-utils tools (next to `pdftotext`), run in the C locale with a 30 s deadline and an
output cap each: `pdfimages -list` (images, 1-bit stencils as CCITT and JBIG2 scanners write them, and inline images;
pixels over the resolution they are drawn at; 4 MB cap), `pdfinfo` (page size) and `pdftotext -bbox-layout` (text
blocks; asked only for the pages that passed the picture test, in runs of at most 50 pages, 32 MB cap per run). When
the picture figure is unknown (a tool failed, timed out or was cut) the document logs it once and the old rule applies:
fewer than 20 non-space characters mean a scan. When only a run of block listings fails, its pages are read as scans.

What a page read as a scan returns:

- OCR text first, then the lines of the text layer that the OCR text does not already contain (compared with spaces
  collapsed and case folded). A layer line is never replaced by OCR text and never dropped, only not duplicated.
- OCR reads nothing: the text layer.
- OCR fails: the conversion fails, whatever the length of the layer (422 for a document fault, 503 for a service or
  server fault, 500 for an internal one). A layer is never returned in place of a page that could not be read; earlier
  versions returned a thin layer (a slide with a short title over a photo) in that case.
- Nothing can read pages (no OCR, no VLM): the text layer.

The rule is in `internal/engine/pdfscan.go`.

## Models

All files are downloaded with `gleann-plugin-docs models download` (pinned revision, SHA-256 checked,
Apache-2.0) into `~/.gleann/models/docparser`, or built into the binary with `-tags embedmodels`.

| Role | File | Size | Source |
| --- | --- | --- | --- |
| Layout (text, title, list, table, figure) | `layout_publaynet.onnx` (PicoDet, PubLayNet) | 7.4 MB | Desperado-JT/RapidLayout-PP-Structure |
| Text detection, default | `ppocrv5_mobile_det.onnx` (PP-OCRv5 mobile DB) | 4.8 MB | PaddlePaddle/PP-OCRv5_mobile_det_onnx |
| Text recognition, default (`latin`, Turkish included) | `ppocrv5_latin_rec.onnx` + `ppocrv5_latin_dict.txt` | 7.9 MB + 1.6 KB | monkt/paddleocr-onnx |
| Text detection, `chinese` profile | `ch_PP-OCRv4_det_infer.onnx` | 4.7 MB | SWHL/RapidOCR |
| Text recognition, `chinese` profile (no `ç ğ ı İ ö ş`) | `ch_PP-OCRv4_rec_infer.onnx` | 10.9 MB | SWHL/RapidOCR |

The default set is about 20 MB. The deep path additionally needs a Granite-Docling model for
eif-runtime, which is not part of this download (see the last section).

## Measured results

Hardware: Intel Core i9-13900H (14 cores / 20 threads), 62 GB RAM, ONNX Runtime 1.26.0 CPU, `latin`
profile, 150 dpi, default settings (4 workers). The reference is each PDF's own text layer, so the page
image is the only input the parser sees (`make bench-docparser PDF=... PAGES=...`).

*Word recall* = share of reference words found (order-insensitive); *precision* = share of output words
that are correct; *CER* = character error rate (order-sensitive, so it is inflated by reading-order and
formula differences); *recall\** = recall after folding Turkish letters to ASCII.

| Document | Pages | Latency / page | Recall | Precision | CER | Recall\* |
| --- | --- | --- | --- | --- | --- | --- |
| English journal article, two columns | 4 | 0.9 s | 94.6 % | 96.5 % | 8.0 % | 94.6 % |
| English business report | 3 | 0.85 s | 95.9 % | 96.0 % | 1.8 % | 95.9 % |
| CV (mixed Turkish/English) | 2 | 0.8 s | 91.4 % | 94.8 % | 6.0 % | 91.8 % |
| Turkish forms with tables | 3 | 0.55 s | 79.5 % | 82.9 % | 32.1 % | 88.1 % |
| Turkish paper with equations | 4 | 1.1 s | 70.7 % | 73.8 % | 26.7 % | 78.6 % |
| Product brochure (coloured backgrounds) | 2 | 0.5 s | 60.9 % | 65.0 % | 33.3 % | 67.4 % |
| Sparse document (about 46 words on page 1) | 3 | 0.5 s | 54.0 % | 62.2 % | 50.5 % | 65.0 % |

Peak memory is 520–630 MB. Loading the models takes about 0.3 s once per process, so the first page of
a `convert` call costs that much extra; the `--serve` daemon pays it at start-up. Text-heavy pages are
read well; the weak rows are pages whose content is mostly not running text (equations, diagrams,
decorative layouts). Everything here was measured on x86-64.

### Speed

The first version took about 2 s for a dense page and was judged too slow. Profiling showed where the
time went; one change helped a lot, one backfired:

| Change | Effect on a dense page (124 lines) |
| --- | --- |
| Turn off ONNX Runtime thread spinning (`session.intra_op.allow_spinning=0`) | 2.07 s → 1.78 s wall and **31 s → 15 s of CPU**. The default spin-waiting burned twice the CPU on a busy machine. |
| Detect text once per page instead of once per block, and run it alongside layout analysis | removes about 1.1 s of CPU per page of repeated block-level detection; recall changed by −0.6 to +1.6 points per document |
| Recognise every line of the page in one worker pool | no nested parallelism, workers stay busy |
| Batch the recognition (8 lines per call) | **slower**: 2.0 s → 3.4 s. The recogniser's attention layers make padding expensive. The batch size is fixed at 1 (`recBatch`, measurements in its comment). |
| int8 recogniser (onnxruntime quantisation, tried offline, not shipped) | Dynamic quantisation (MatMul only, or all ops): no speed-up, the model is Conv-dominated and CPU ConvInteger is slow. Static QDQ int8 (per-channel, 234 calibration crops): recognition CPU 3.5 s → 2.8-3.1 s (about 15 %) but word recall on the CV 92.9 % → 89.9 %. Not worth the accuracy; there is also no verified hosted int8 Latin model. |

Together the first three changes made pages 30–45 % faster (mean 1.49 → 0.90 s on the article pages,
1.82 → 1.09 s on the Turkish paper).

Dense page, wall time by CPU budget: 1 core, 1 thread **6.7 s**; 4 cores (2 workers × 2 threads) **3.4 s**;
all 20 threads (4 workers × 5 threads, the default) **1.36 s**. About 52 ms of CPU per line, almost all of
it in the recogniser, so cost scales with the amount of text; a sparse page takes 0.5 s. More workers than
the default do not help (8 workers: 1.7 s, 20 workers: 2.4 s, with twice the CPU time).

**Where it is still slow.** On a machine with a few weak cores (an embedded board, a container with one
CPU) a text-dense page takes several seconds, because the recogniser is compute-bound. Options that were
not done: an int8-quantised recogniser (no verified artifact to download, and the accuracy cost is
unknown), or a lower detector resolution (not measured).

**OCR profile.** `latin` beat `chinese` on every document (measured before the speed work, at 200 dpi):

| Document | `chinese` recall | `latin` recall |
| --- | --- | --- |
| English article | 89.6 % | 95.2 % |
| English report | 94.8 % | 96.2 % |
| CV | 82.5 % | 90.8 % |
| Turkish paper | 54.5 % | 70.9 % |

The PP-OCRv4 dictionary has no `ç ğ ı İ ö ş` (only `ü`), so the `chinese` profile cannot spell Turkish;
`latin` is the default for that reason. Keep `chinese` only for Chinese text.

**Resolution.** With the `latin` profile the render resolution hardly matters, so the default is 150 dpi
(the same the VLM path uses). English article pages: 150 dpi recall 95.2 %, 200 dpi 95.2 %, 300 dpi 95.3 %
(1.5 s, 1.7 s, 1.9 s per page before the speed work); Turkish paper: 70.8 %, 70.9 %, 70.0 %. Only these two
documents were measured at several resolutions. (The older `chinese` recogniser did gain from resolution,
86.7 % → 92.0 % from 150 to 300 dpi, one more reason to prefer `latin`.)

## Known limitations

- **Turkish letters.** The recogniser is shy of `ı`, `İ` and `ş` (`yaşıyoruz` → `yaşiyoruz`,
  `İstanbul` → `Istanbul`, `düşük` → `düük`). The plugin puts a `ş` or `ı` back that lost
  narrowly to a blank, and on Turkish pages chooses `ı`/`i` and `İ`/`I` again from the probabilities of the
  recogniser and vowel harmony (`turkish.go`). Words read exactly right, on made-up
  scans of 12 pages in six typefaces that were not used for tuning: 79 % → 97 % at 200 dpi, 76 % → 94 % at
  130 dpi with blur and noise. What is left: `Ğ` → `G` in capitals, `İ` → `i` at the start of a word, and
  a few borrowed words that break vowel harmony (`Afrika` → `Afrıka`). The figures for Turkish documents
  above are from before this correction.
- **Equations are not read.** There is no formula class in the layout model; equations come out as
  scrambled text or nothing.
- **Tables are rebuilt from OCR boxes**, which works for regular ruled tables (a synthetic table was
  reproduced exactly) but has no notion of merged cells, and only runs on tables the layout model
  detects. A wide specification table in the brochure came out as flowing text, not as a table. The OTSL parser
  handles merged cells, but only the VLM produces OTSL.
- **The layout model is trained on PubLayNet** (scientific articles). Magazine and brochure layouts
  fall back mostly on the coverage safety net.
- **Figures are skipped**, so text inside charts and diagrams is lost unless the deep path handles it.
- **Low-contrast and coloured text** (light-blue hyperlinks) is read less reliably; vertical and
  rotated text is not handled; there is no handwriting support.
- **Reading order** is validated on single- and two-column documents only.
- **Not CGo-free.** `onnxruntime_go` loads the runtime with `dlopen` through CGo. The plugin already
  needs CGo for eif-runtime, but "single static binary" holds only if `libonnxruntime` is shipped beside it.

## Not evaluated: Granite-Docling through eif-runtime

As requested, this backend was judged without the Granite-Docling path. What exists:

- With `GLEANN_DOCLING_ONNX_DEEP=1` and `GLEANN_DOCLING_VLM=1`, table blocks are sent to the loaded
  Granite model with the box-guided prompt `Convert table at <loc_x1><loc_y1><loc_x2><loc_y2> to OTSL.`
  (coordinates on the 0..500 grid), and the OTSL reply is rendered by the new state machine. If the model
  fails or answers nothing, the OCR grid is used.
- **Nothing measured:** no latency, no accuracy, and it is **unknown whether the BitNet `.eifm` model
  understands box-guided prompts** (the plugin has only ever used "Convert this page to docling."). Only
  the prompt construction is unit-tested.
- The spec's idea of downloading a Granite-Docling INT8 ONNX/GGUF on first run was **not** done: the
  engine loads an `.eifm` file produced by the eif-runtime tooling, and no verified download URL and
  checksum exist for it. Downloading an unverified artifact would defeat the SHA-256 check.
- A formula class is also routed to the deep path in code, but the layout model never produces one.

### Preliminary trial of three Granite-Docling variants

A single run on one page (Turkish form with a table, 150 dpi, x86-64, 14 threads, greedy decoding), to
see whether a smaller quantisation is usable. One page, one run: an impression, not a benchmark.
Wall times include model loading and cover different numbers of generated tokens.

| Variant | Size | Wall time | Result |
| --- | --- | --- | --- |
| BitNet 1.58-bit `.eifm` (`tevfikk/granite-docling-258M-bitnet`, eif-runtime) | 518 MB | 18.5 s | Garbled labels and broken structure |
| Q4_K_M GGUF (`infil00p/granite-docling-258M-GGUF`, llama.cpp) | 139 MB + 190 MB `mmproj` | 19.3 s | Labels read, the value column missing, repeated logo blocks, ends in a repetition loop |
| Q8_0 GGUF (same repo, llama.cpp) | 178 MB + 190 MB `mmproj` | 28.0 s | Labels and values correct, clean OTSL; ends in a repetition loop |

- The vision encoder dominates the BitNet run: 15 s of 18.5 s for 13 image tiles. Quantising the language
  model does not change that; fewer tiles (a cropped table region) would.
- The repetition loops are a decoding setting (no repetition penalty, 1024-token limit), not a quantisation result.
- These GGUF files cannot be loaded by eif-runtime's vision path (it loads `.eifm`); llama.cpp's
  `llama-mtmd-cli` with `--chat-template` from the repo was used.

## Deviations from the original brief

| Brief | What was built | Why |
| --- | --- | --- |
| `pkg/docparser` in gleann | `internal/docparser` in this plugin | The plugin is where document parsing lives |
| RapidLayout `PP-DocLayout` | `layout_publaynet.onnx` (PicoDet, 7.4 MB) | A small ONNX layout model with a stable licence that exports without extra tooling; classes are text/title/list/table/figure |
| PP-OCRv5/v6 mobile | PP-OCRv5 latin (+ v5 mobile detector); PP-OCRv4 chinese as an option | The Chinese/English dictionary cannot spell Turkish |
| Recognition model only | Detector **and** recogniser | A layout block holds several lines; the recogniser reads one |
| `go:embed` of the light models | `go:embed` behind `-tags embedmodels` | Keeps 20 MB of models out of git and the default binary |
| `go-fitz` / `pdfcpu` page rendering | `pdftoppm` (already a dependency) | No new dependency |
| Pure Go Markdown from OTSL | New state machine in `internal/parser/otsl.go` | The existing converter dropped merged cells, shifting columns |

Image handling uses only the standard library and `golang.org/x/image/draw`. No Python, no OpenCV. All
models run in float32.

## Verification performed

- `go test ./...` passes (95 tests, 1 skipped: the live Granite inference test, no model on this machine);
  `go test -race ./internal/docparser` passes.
- Unit tests, no models needed: tensor preprocessing, PicoDet decoding and NMS, DB post-processing, CTC
  decoding, reading order, coverage/recovery, de-duplication, list/table assembly, metrics, OTSL spans, the
  downloader (mock server: success, skip when valid, replace corrupt, checksum mismatch installs nothing,
  HTTP error, cancellation).
- Integration tests (skipped when models or `libonnxruntime` are missing): a synthetic page with a title,
  paragraphs, Turkish text, a list and a ruled table; cancellation; identical output across concurrent
  runs; a blank page; a scanned PDF built in the test; the engine path for images and scanned PDFs; the
  error message when OCR is not enabled.
- Real downloads from the pinned model URLs, checksum-verified; an embedded-models binary run with an empty
  model directory.

## Next steps, in order of value

1. Run the benchmark on **ARM64** (the models are architecture-independent, but `libonnxruntime` for
   aarch64 and the `dlopen` path were not exercised).
2. Decide whether the backend should be on by default once ARM64 numbers exist.
3. Evaluate the Granite deep path separately, starting with whether the `.eifm` model accepts box-guided prompts.
4. Replace the OCR-grid table fallback with a table-structure model, and add a layout model that knows
   references, headers and formulas (PP-DocLayout-S/L ONNX).
