# Changelog

## [Unreleased]

### Fixed
- **`--idle-unload` gives back the memory that the OCR models used.** The C library kept part of it, and more with every round: after a few conversions, four of them at the same time, the idle plugin still held 220 MB with the Indra engine and 308 MB with the default one. On Linux (glibc) that memory now goes back to the system: 110 and 160 MB in the same test.
- **Per cents in Excel files keep their sign.** A cell that Excel shows as `15%` was written as `0.15`, so a question about 15 % found nothing. `.xlsx` and `.xls` files get this when they are indexed again.

## [1.10.8] — 2026-12-31

### Changed
- **The menus of the document and the sound plugin are alike:** the same order, names, key hints and first-run menu. A setting has the same name in Setup, in Settings and in gleann's web form. "Save & Exit" in Setup goes back to the menu, as before, and now says so.
- **Uninstall asks first**, and offers to stop the background plugin server, which went on running.

### Fixed
- **Pressing Enter twice on the inference key no longer deletes it.** Enter on the empty box keeps the stored key; Del on the row removes it.
- **Setup keeps settings that were changed while it was open.** It wrote the whole file back as it had read it, so a value set meanwhile in the web form or with `config set` was lost.
- **Setup looks for models where the settings say.** `parser_models`, `vlm_models`, `indra_models` and `ort_lib` were ignored: files that were there counted as missing and were downloaded again into the default directory.
- **The menus fit the terminal.** In a window of 80x24 the top of Setup and Settings was cut off, with the row under the cursor, and long texts ended at the edge. The rows now scroll with the cursor and texts are wrapped.
- **"Models" in the menu checks the models in use:** the chosen PP-OCR profile, Indra or the VLM, not always the Latin set.
- **"Convert" in the menu takes paths with spaces**, quotes and a leading `~`.
- **The settings name the right limit of the Indra license:** USD 5M in revenue or funding, not USD 20M. The switch that accepts the license can now also be reached with the page parser on `auto`, where "Prefer Indra" needs it, and an acceptance given in Setup stays when Setup is left without saving.
- **The background server keeps `GLEANN_CONFIG_DIR`.** It read `~/.gleann` although it had been enabled with another directory. Enable it again to correct an existing service.
- **Setup says when the VLM reads nothing:** with the page parser installed, it needs a page budget above 0.
- **A damaged settings file is reported in the menu.**

## [1.10.7] — 2026-12-29

### Changed
- **PDFs with a text layer are converted about twice as fast with Indra.** To find the tables of a page, Indra recognised every line of it, although the text is in the PDF. It now takes the lines from the text layer and recognises only what is drawn, such as the labels of a chart. On 11 articles with 185 pages the conversion took 28 s instead of 58 s. 35 of the 39 tables found before are the same; at least two of the other four were reference lists.

### Fixed
- **Two tables on a page are no longer taken for one** when only the caption of the second stands between them. Their words form no common grid, so both were left as loose words.
- **"classiÞcation" is "classification" again.** Articles typeset on old Macs have fonts that do not name their characters, and every PDF reader takes the ligatures "fi" and "fl" for "Þ" and "ß", quotation marks for "Ò" and "Ó", and dashes for "Ð" and "Ñ". The words could not be found. When a document shows this pattern, the plugin puts the right characters back; Icelandic and formulas are left alone. 8 of 49 articles tried were affected.

## [1.10.6] — 2026-12-29

### Fixed
- **Scanned Turkish text keeps its ı, İ and ş.** The default OCR read "yaratıcı" as "yaratici", "GENELLİKLE" as "GENELLIKLE" and "düşük" as "düük", so more than every fifth word of a scanned Turkish page was wrong. The plugin now puts back a "ş" or "ı" that lost narrowly to a blank, and on Turkish pages looks at how close the other letter came and at vowel harmony. On 12 made-up scans in six typefaces that were not used for tuning, the words read exactly right rose from 79% to 97% (clean) and from 76% to 94% (blurred and noisy). Pages in English, German, French, Spanish, Portuguese, Polish and Czech read as before; in Romanian a lost "ş" comes back too, but a lost "ț" may now read as "ş" (as many words right as before). Documents that are indexed already get it when they are converted again.

## [1.10.5] — 2026-12-28

### Fixed
- **Scanned tables with short cells only are read.** A bill whose table holds nothing but entries like "Due date | 15.11.2026" was still taken for a picture when a box with text stood below the table, and all of its rows were lost. Rows with names in the first column now count as a table. Charts are left out as before, also several side by side.

## [1.10.4] — 2026-12-28

### Fixed
- **Scanned bills and forms are read whole.** The page parser took the boxes and the table of a bill for a picture and did not read them, so only the small print was left. A picture full of lines of text is now read, with its tables as tables, and a title in large letters at the top of a page is no longer taken for a running header. On three scanned bills of our own the share of words read rose from 34–40% to 95–98%; other page layouts read as before.

## [1.10.3] — 2026-12-25

### Fixed
- **Turned scans are read with Indra too:** a page scanned at 90, 180 or 270 degrees gave nothing or noise. A page that reads badly is now tried in the other orientations; an upright page is read once, as before. A stamp along the edge no longer passes for the text of a sideways page. `GLEANN_INDRA_DESKEW=0` switches it off with the levelling.
- **Sideways pages of numbers:** digits read fairly well upside down too, and the default OCR and Indra took the first turn that read well. Both sideways turns are compared now.

## [1.10.2] — 2026-12-25

### Added
- **`page_marks` in the `/convert` answer:** `true` when the plugin wrote the `--- Page N ---` lines itself, so gleann can tell them from a line of the document that looks the same.
- **`/health`** has `ready`, `uploading` for each class, `config_error` when the settings file or a value in it is not used, and `binary_refused` when the inference server does not take binary tensors.

### Changed
- **Settings for a remote inference server** in the settings file also apply when the address comes from `GLEANN_DOCS_INFER_URL`. They were ignored without a word. A key or key file named in the settings file is only used for the address saved with it.
- **No useless download at start-up:** with an inference server configured, models for the stages that stay on this machine are not fetched while ONNX Runtime is missing.

- **Release files** are the `.tar.gz` archives only; the bare programs next to them are gone (gleann up to 1.29.4 took them for an archive and `gleann plugin update docs` failed). A release no longer waits for a Mac: the macOS file is added when a runner was available.

### Fixed
- **`update` refreshes the entry in `plugins.json`**, so gleann sends file types that the new version added. Address, command and token stay as they are.
- **`install --port N`** registers that port; it was ignored in this form and only worked as `--install --port N`.
- **Damaged or half-downloaded model files are refused** (bitllm.c 70424a3) instead of crashing the plugin; the tokenizer handles long texts without spaces quickly.
- **Page numbers of sections:** a section that starts on a new page begins with that page's mark. The mark was at the end of the section before, and a PDF that opens with a heading got an extra section with nothing but a mark.
- **A line `--- Page 7 ---` in a document** is text. It was dropped from the title, the summary and the word count, and in a PDF it changed the page numbers of what followed.
- **Half-open uploads** no longer block a class: a request counts once the first 64 KiB of its file, or all of a smaller one, have arrived.
- **A `docs.json` that is not valid** is reported in the log and `/health`. It was ignored silently, and `config set` or the settings screen then replaced it; it is now kept as `docs.json.bad`.
- **`infer_binary` with a server that only takes JSON** works: refused calls are repeated as JSON, and the plugin then stays with JSON. Every page failed before.
- **Status codes:** a PDF with only blank pages is an empty 200, not 503, on a machine without OCR; a damaged `.xls` is 422, not 503, without LibreOffice; a result over the size limit counts as `failed` in `/health`.
- **Summaries** no longer skip text that follows its heading without a blank line, and `convert --json` names the format `pdf` like the server does, not `.pdf`.
- **Turned and tilted scans** are read with the default OCR: pages scanned sideways or upside down gave nothing or noise, and a tilt of 2 degrees or more lost letters and whole lines.
- **Photos from phones** are turned the way they were taken (EXIF orientation); text in them was not found.
- **TIFF files with several pages** are read to the end, with page marks; only the first page was.
- **Small labels, cut-outs and long receipts:** text is no longer lost because the whole image was taken for a picture, or its first and last lines for a page header and footer.
- **Tables on PDF pages with a rotation entry** are rebuilt correctly; rows and the first column fell out of the table.
- **Word: the heading styles of a template** ("Company Chapter" based on "Heading 1", or a style with an outline level) make headings; they came out as plain text, so the sections of such a document had no titles.
- **Word:** footnotes and endnotes are kept, cells after a merged cell stay in their column, moved text appears once, a tracked style change no longer makes a heading, non-breaking hyphens are kept, and documents saved by Word on the web (`document2.xml`) open.
- **PowerPoint:** slides are no longer skipped when the program that wrote the file does not name its links `rId...`.
- **Excel:** `_x000D_` and similar codes are no longer shown in cells, nor are the reading hints of Japanese text typed into a cell.
- **HTML:** `div`, `section`, `dt` and other blocks start on a new line (their words ran together), merged table cells keep the columns in place, table captions are kept, tables inside tables are readable, a space next to `&nbsp;` is kept, and text such as `&amp;lt;` is not decoded twice.
- **EPUB:** chapters with `<title/>` or `<script .../>` in short form are no longer lost, and the encoding a chapter declares is used. A copy-protected book or a chapter that cannot be read is 422; the first gave noise, the second went missing.
- **A PDF that needs a password** says so; it was only called damaged.

## [1.10.1] — 2026-12-24

### Added
- **Binary tensors for a remote inference server (`infer_binary` / `GLEANN_DOCS_INFER_BINARY`):** page data travels as raw bytes instead of numbers as text, with servers that support the binary tensor data extension, such as NVIDIA Triton. For a 960 by 960 page the request shrinks from 30 to 11 MB and encoding and decoding take a small part of the time. Off by default; `/health` names the form in use as `wire`.

### Fixed
- **Passages from PDFs have page numbers.** gleann asks for them (`X-Gleann-Page-Marks: 1`), but the plugin did not answer, so search results from PDFs named no page. It now marks where each page starts, for text layers and for scans; blank pages are left out and keep their number. Rebuild an index to get the numbers.

## [1.10.0] — 2026-12-23

### Security
- **Dependencies and toolchain:** Go 1.27.5, `golang.org/x/net` v0.65.0 and `golang.org/x/image` v0.49.0. A TIFF whose size the new decoder refuses by itself is still answered with 413.
- **Damaged `.xls` files:** the container of legacy workbooks is read by a bounded reader of our own (`extrame/ole2` is gone). A damaged allocation table ended the whole daemon or read until memory ran out; it is 422 now.
- **Huge PDF pages:** page sizes are checked before `pdftoppm` runs (a 320-byte PDF could write a TIFF over 1 GB); such a page is 413. Documents that are read as images are rendered 8 pages at a time, and every poppler call has a time and an output limit.
- **LibreOffice timeout:** the deadline ends LibreOffice and everything it started; before, the conversion went on until the last child closed its output.
- **VLM model search:** no longer looks in `/tmp/hf_test_model` or in directories relative to the working directory. Use `--model` or `GLEANN_DOCLING_MODEL` for a model elsewhere.
- **Web pages of other sites** can no longer start conversions on a plugin that runs without a token: a `POST` or `PUT` with a foreign `Origin` or `Sec-Fetch-Site: cross-site` is 403. gleann and command-line clients send neither.
- **`update`** refuses a release without a checksum for this platform (before, it installed the binary with a warning) and archives over 256 MB.
- **Damaged GGUF model files** are refused (bitllm.c 3290fe2); a truncated or wrong file could crash the plugin.
- **Model downloads** stop at the published size, and the Granite VLM files come from a fixed revision like the other models.

### Added
- **OpenDocument and RTF files work without extra software.** The release binaries contain anydoc, which reads `.odt`, `.ods`, `.odp` and `.rtf`, and `.doc` and `.ppt` where LibreOffice is not installed. It runs in a child process, so a file that crashes it fails alone. The binary grows by about 14 MB. A build without Rust converts these formats with LibreOffice when no `anydoc` command is found.
- **`gleann-plugin-docs deps`** lists missing external programs with the command that installs them; the setup screen shows the same.
- **License:** the plugin is under the MIT License.
- **Text files that are not UTF-8** (`.txt`, `.md`, `.csv`, `.html`): a byte order mark or, in HTML, the declared charset is followed; other files are read as Windows-1254, which also covers Western European text except Icelandic. `GLEANN_DOCS_TEXT_ENCODING` names another encoding. Before, letters outside ASCII were lost.

### Changed
- **CI:** branches and pull requests run one workflow (tests on amd64 and arm64, the release builds, staticcheck, govulncheck) instead of the same tests twice. The release workflow runs only for a `v*` tag, requires all of those jobs, and only its publishing job may write to the repository.

### Removed
- The unused Python implementation in the repository root (`main.py`, `docling_backend.py`, `section_parser.py`, their tests and requirements). Nothing in the Go plugin or its build used it.

### Fixed
- **`GLEANN_CONFIG_DIR`:** `install` registers the plugin in the `plugins.json` gleann reads, and settings, models and libraries are kept there. Before, the plugin always used `~/.gleann`, so gleann with that variable set did not see it. Files that exist only in `~/.gleann` are still found.
- **`.xlsx` dates** are written as ISO dates like those of `.xls`, no longer as serial numbers; durations (`[h]:mm`) are written as hours in both formats.
- **Damaged Office files** (a broken shared-string table, sheet, slide or document XML) are answered with 422. They were converted without the broken part, or with the numbers of the strings in the cells.
- **EPUB** chapters whose file name is escaped in the manifest (`chapter%202.xhtml`) are read; a chapter that is missing from the file is logged.
- **Word text boxes** and other content stored in two variants (`mc:AlternateContent`) appear once, not twice.
- **`--idle-unload`** also works when the last conversions end at the same moment, and no longer locks up the server on the next conversion with `GLEANN_DOCLING_ONNX_DEEP=1`.
- **`install` and `uninstall`** keep everything else in `~/.gleann/plugins.json`: `install` dropped the tokens and unknown fields of all plugins, and replaced a file it could not parse with a new one. Such a file is now an error. The file is replaced in one step, is readable by the user only (0600), and may be a symbolic link.

## [1.9.0] — 2026-12-14

### Added
- **Opt-in Indra preference in `auto` mode (`prefer_indra` / `GLEANN_DOCLING_PREFER_INDRA`):** When `engine` is `auto`, `indra_license_accepted` is `true`, and Indra OCR 1.2.0 weights are installed, enabling `prefer_indra` automatically selects Indra first (~2.5× faster on CPU at `~0.41 s/page` vs `~0.99 s/page` at 150 DPI, `8.3 MB` weights, sharper Turkish diacritics `ı/i, ş/s, ğ/g` and table extraction) and falls back cleanly to Layout + PP-OCR otherwise. Apache-2.0 Layout + PP-OCR remains the default when `prefer_indra` is off.
- **Richer model catalog & OCR comparison guide:** `/models`, `/settings`, `README.md`, and `ONNX_BACKEND.md` now surface measured CPU speed, weight sizes, Turkish/Latin accuracy characteristics, and license distinctions across `layout-latin` (PP-OCRv5), `indra`, and `tesseract`.
- **Automated `CHANGELOG.md` GitHub Release notes:** `.github/workflows/release.yml` now extracts the matching version section from `CHANGELOG.md` via `scripts/extract_changelog.py` when publishing or updating a tagged release.

## [1.8.3] — 2026-12-13

### Added
- **Idle session unloading (`--idle-unload` / `GLEANN_DOCS_IDLE_UNLOAD`, e.g. `10m`):** Releases loaded ONNX page-parser sessions and VLM weights after the configured idle period (and calls `debug.FreeOSMemory()`) to free resident RSS on memory-constrained hosts; sessions reload automatically on demand on the next `/convert` request.

### Fixed
- **Stable `/convert` JSON schema on empty files:** Removed `omitempty` from `PluginResult.Markdown` so `200` responses for empty files always include `"markdown": ""`.
- **Clearer error for extensionless uploads:** `/convert` now returns `400 "the file name has no extension"` instead of `"Unsupported extension: "` when a filename has no extension.

## [1.8.2] — 2026-12-10

### Added
- **Digital PDF picture text OCR (`GLEANN_DOCLING_FIGURE_TEXT`):** On digital PDF pages, layout regions containing no text-layer words (charts, screenshots, scanned inserts) are now read via the ONNX page parser (`docparser` or `indra`, sharing the cached layout pass) and appended as `> Picture text:` blocks. Set `GLEANN_DOCLING_FIGURE_TEXT=0` to disable.
- **`GET /health` operational counters:** Added `pid`, `busy` (in-flight conversions), `served`, and `failed` counters for long-running service deployments.

### Changed
- **Inline picture text in DOCX and PPTX:** Embedded image OCR text is now placed inline as `> Picture text:` blocks right where each picture stands (after its caption or table) instead of appended at the end of the document; unanchored media (headers/footers) still use trailing sections.
- **Selective digital PDF layout (`GLEANN_DOCLING_LAYOUT_ALL_PAGES`):** Digital PDF pages are now rendered and passed to the layout model only when `pdfimages -list` detects a non-furniture image (≥ 64 px, not repeated on >50% of pages) or the text layer looks tabular (numeric or text-heavy tables). Set `GLEANN_DOCLING_LAYOUT_ALL_PAGES=1` to restore running layout on every digital page.

### Fixed
- **Per-conversion panic isolation:** Panics inside worker goroutines (`docparser` layout/OCR batches, remote Indra line workers) and `/convert` are now recovered into a single-file HTTP 500 error with a stack trace log instead of terminating the plugin process.

## [1.8.1] — 2026-12-10

### Changed
- PDF page rendering (`renderPDFPagesDPI`): render temporary page images with `pdftoppm -tiff` instead of `-png` (avoids zlib compression overhead on CPU; ~14× faster on Cortex-A65 with identical OCR output).
- `indra` grayscale conversion and deskew warp: added byte-identical fast paths for `*image.RGBA` and opaque `*image.NRGBA`, direct interior neighbour reads, and parallel row processing (~34× faster `FromImage` on x86, ~2.5× faster gray+deskew on Cortex-A65).

## [1.8.0] — 2026-12-05

### Added
- `infer_fallback` (`GLEANN_DOCS_INFER_FALLBACK`, `local` or `error`, default `local`): what a remote stage does when
  the Open Inference server is unavailable (down, unreachable, not ready, key refused, model gone). With `local` the
  stage runs on the local ONNX model for that page, but only if its file and ONNX Runtime are already installed:
  nothing is downloaded at run time. Without them, and with `error`, the conversion fails with 503 and `Retry-After`;
  the message names the stage, the missing file and the remote error. It covers the PP-OCR stages and the Indra
  stages. A malformed answer is not an outage and is handled as before.
  The state of each stage is logged on change only (to fallback, another kind, back to the remote), not per page or
  conversion. `error` covers every kind of outage, a refused key, a redirect and a model mismatch included.
  The key is in the config file, the TUI, `/settings` (no access token needed: neither value sends a page anywhere
  new) and `config set`.
- `/health`: the `inference` object gains `status` (`ok` or `degraded`), `remote` (`ready`, `not_probed` or the kind of
  the outage: `unreachable`, `unauthorized`, `redirect`, `model_missing`, `model_mismatch`, `timeout`, `not_ready`),
  `stage_state` (per remote stage: `remote`, `fallback` or `unavailable`, with the `kind`), `fallback` and, in `local`
  mode, `fallback_ready` and `fallback_missing` (file names only). A degraded remote also sets a top-level
  `"degraded": true`. Existing fields are unchanged; the top-level `status` stays `ok` and the HTTP code 200.
- `models list`, the setup screen and `/models` report `fallback: ready` or `fallback: missing <files>` when a stage
  runs remotely and `infer_fallback` is `local`. `models download` (`--indra` for Indra) now also fetches the files of
  the remote stages in that mode; nothing is downloaded by itself.

### Added (idle unload)
- `infer_fallback_idle` (`GLEANN_DOCS_INFER_FALLBACK_IDLE`, a duration such as `30s` or `10m`, default `10m`, `0` =
  never): a local fallback model that no page has used for that long is unloaded, and the next outage opens it again.
  Unloading waits for a page that is running on the model, so it cannot be closed under it; closing at shutdown does
  the same (the earlier `lazyRunner.close` race). Applies to the PP-OCR stages and the Indra stages. An invalid value
  logs one warning and means the default.

### Fixed
- A server whose ready check answers while its calls fail (an overloaded one) costs one immediate probe per
  conversation and no more: later calls follow the 5 s rule, and a stage logs `is back` only when a call of it
  succeeds, so such a server no longer flaps the log (one `unavailable` line per stage, as for a plain outage).
- A model swapped for one with the same tensor names but another shape or class count (for example a recogniser with
  another dictionary) is noticed too: the callers' own shape checks now probe the metadata again, so it is
  `model_mismatch` (local model, or 503 in `error` mode) and not a malformed answer for every page. A recheck that finds
  nothing wrong is not repeated for the same stage within 5 s, so a server that refuses long pages on purpose costs one
  probe per 5 s, not one per page.
- A page that waits for `Parser.Close` of the Indra parser gets a clear error, not one from a closed session.
- `infer_fallback_idle` accepts `0s` and any zero duration as "never unload".
- A server that drops packets no longer costs a probe timeout (5 s) per page while a document runs on the fallback:
  the first call of a conversation probes a down server, and when that fails the rest of the conversation runs on the
  local models without probing again. The next conversation probes once more, so a server that is back is used by the
  next document (the 30 s background probe closes the circuit too). `/health` keeps reporting the circuit.
- A model that the inference server swaps for another while the plugin runs is now noticed. Before, every conversion
  got a 500 while `/health` stayed ready. A failed call (malformed answer, HTTP 4xx/500) now probes the server's model
  metadata again: on a mismatch the remote is `model_mismatch` (one log line per stage, `/health` degraded), pages
  are read on the local models in `local` mode and fail with 503 in `error` mode, and the next probe recovers.
- After an outage of the inference server, the first conversion that finds it back now uses it for every stage, and
  each stage logs `is back` once. Before, the circuit stayed open for 5 s after the last failure, so the first stage
  calls of that conversion still ran on the local models while a later one closed the circuit and the status already
  read remote.
- A scanned PDF page whose text layer is a few words (a stamped title, a header) or a footer block was taken for a text
  page and never read by OCR, so the upload succeeded with most of the page missing. A page is now a scan when it has
  no text, or when raster images (images, 1-bit stencils and inline images count) cover at least half of it and its text
  blocks cover under 10% of it (`GLEANN_DOCS_SCAN_TEXT_COVERAGE`, config key `scan_text_coverage`), or the blocks cannot
  be measured. The cutoff is three times the largest value measured on stamps, headers, footers and forms over a scan
  (3.6%) and reads none of a 500-page templated report. A real cover page, short last page or dense page over a
  background without a page-sized picture keeps its text and is not read. A scan returns the OCR text plus the layer
  lines that OCR does not contain (never replaced, never duplicated), or the layer when OCR reads nothing.
  `pdfinfo`, `pdfimages` and `pdftotext -bbox-layout` run in the C locale with a 30 s deadline and an output cap (the
  block listing in runs of 50 pages); when the picture figure is unknown the old 20-character rule applies to that
  document and the log says so. Known limits: a page whose earlier OCR layer covers only part of it keeps its layer,
  and a scan covering under half of its page is not detected. See ONNX_BACKEND.md.
- A scanned page, or a picture in an Office file, that a stage failed to read no longer disappears from a successful
  conversion. A local fallback that opens and then fails to run is a 503; any other failure fails the conversion with
  the status of its cause (see "Status codes" under Changed), naming the page. The
  VLM-only route no longer returns an empty document when its pages fail.
- The presence check of the local fallback only stats files, also in `-tags embedmodels` builds (it ran on every
  `/health` request).

### Changed
- A scanned page with a thin text layer over a page-covering picture (for example a slide with a short title over a
  photo) now fails when OCR fails, with the class of the failure (422, 503 or 500); earlier versions returned its text
  layer and the upload succeeded without the picture's content.
- Status codes by whose fault a failed read is. 422 stays for "this document cannot be read": a damaged PDF, a stage that answers 400, 413, 415 or 422 for the
  input (this includes a standalone picture, which used to give 500), a picture that does not decode. A failure of the
  service is now 500 (`ErrInternal`): a VLM that cannot load, a full disk (pdftoppm is judged by its message, not only
  its exit code, and a page image that does not decode is the renderer's), a pdftoppm that crashed, a converter killed
  by a signal, a local model that fails to run in an all-local setup, a stage that answers 405 or 409. A failure of
  the inference server is 503, so that a client retries: a 5xx or 408, an answer that is not what the request asks
  for (not JSON, a missing output, the wrong model), an Indra page over the order limit with no local order model.
  They used to answer 422 for any untyped failure.
- Error bodies name files, not directories: every absolute path (models, the ONNX Runtime library, spooled uploads,
  tools; Unix, `~/`, `file://`, Windows drive and UNC paths, with spaces) is cut to its file name in the HTTP error
  body, not only temporary directories. URL paths of the inference server stay. The log keeps the full path.
- With `local`, a refused key, a redirect or a model mismatch is also read on the local models, so such a
  misconfiguration no longer fails conversions: watch `/health` (`degraded`, `stage_state`) and the `[infer]` log lines.
  The fallback uses this machine's CPU and memory, and the local sessions are closed again after `infer_fallback_idle` (default 10 minutes) without a page. Like other
  settings, `infer_fallback` applies after a restart.
- A server that is unavailable no longer always fails the conversion: with the new default `infer_fallback=local` and
  the local models installed, the pages are read on this machine. Set `infer_fallback=error` for the previous
  behaviour.

## [1.7.1] — 2026-12-04

### Changed
- Minimum Go is now 1.27 (`go 1.27.0`, `toolchain go1.27.4`). Darwin binaries need macOS 13 or later. `go install`
  needs Go 1.27; with `GOTOOLCHAIN=auto` (the default) an older Go fetches it by itself.

## [1.7.0] — 2026-12-04

### Added
- Indra OCR engine: skew correction. A scanned page is levelled before its lines are detected: the skew is searched
  over +-45 degrees in three passes (the angles of a pass are scored in parallel) and the page is turned with a
  bilinear warp equal to OpenCV 4.x `warpAffine`. Tilts under 0.3 degrees are left alone. `GLEANN_INDRA_DESKEW=0`
  turns it off, `GLEANN_INDRA_TIMINGS=1` logs the stage times of each page.

- Remote inference for the Indra engine: `indra_det`, `indra_rec` and `indra_order` can be named in `infer_stages`
  (`GLEANN_DOCS_INFER_STAGES`) to run the Indra detector, recogniser and reading-order model on an Open Inference
  server with FP32 grey NCHW tensors; the other stages stay on ONNX Runtime. New settings (config file, TUI, web
  settings, environment): `infer_model_indra_det`, `_rec`, `_order` (default `indra_det`, `indra_rec`,
  `indra_order`), `infer_indra_classes` (`auto`, `full` or `tr-en`: the recogniser's full vocabulary or its
  347-class Turkish + English subset, `auto` by the declared class count) and `infer_indra_order_lines` (256). Model
  metadata is checked at start-up; the reading-order model takes one packed row per line and may answer one
  concatenated output or the local model's three outputs; a page over the line limit, or one the server refuses, is
  ordered whole by the local order model. Errors are handled like the PP-OCR stages. With an address and no Indra
  stage named, nothing changes. See "Indra OCR on the server" in the README.

### Changed
- Indra OCR engine: upgraded to Indra OCR 1.2.0 (Hugging Face revision a04fa100e778, the "Indra OCR 1.2.0 models" commit; tag v1.2.0 carries the same files; pinned by
  SHA-256 and size). The recogniser reads the new logits output (line confidence is the softmax peak) and the
  reading-order model gets 12 x 48 line thumbnails. The 1.2.0 files replace the old ones: run
  `gleann-plugin-docs models download --indra` again; the earlier weights are not loaded any more. The licence
  notice now gives the USD 5M revenue and funding limit of the 1.2.0 licence.

## [1.6.0] — 2026-12-03

### Security
- The settings API (`/settings`) no longer changes the paths of programs and libraries the plugin runs or loads:
  `soffice`, `ort_lib` and the new `tesseract` executable are shown read-only, and a PUT that changes one is refused
  with 403 naming `config set`, the config file and the environment variable. They stay editable through
  `config set`, `~/.gleann/docs.json`, the environment and the local TUI.
- The remote inference settings (`infer_url`, `infer_stages`, `infer_token`, `infer_token_file`, `infer_auth_header`,
  `infer_allow_plaintext`) decide where document images go: a PUT to `/settings` that changes one needs the plugin's
  access token and is refused with 403 when none is configured. The guard reads the same bytes under the same limit as
  the handler and refuses what it cannot parse, and it matches member names case-insensitively. The key is never
  returned, logged, exported to child processes or printed (`config show` prints `******`), and `docs.json` is
  written with mode 0600.

### Added
- Remote inference: with `infer_url` set (`GLEANN_DOCS_INFER_URL`) the layout model and the PP-OCR text detector and
  recogniser run on a server that speaks the Open Inference Protocol (KServe V2 REST), such as Triton, OpenVINO Model
  Server, KServe or MLServer, with FP32 tensors as JSON; each stage can stay local (`infer_stages`). Model names,
  tensor shapes and the recogniser's class count are checked against `GET /v2/models/{name}` at start-up, readiness is
  reported in `/health` (`inference`, `remote-inference`) and probed again every 30 s, an outage fails OCR
  conversions with 503 and `Retry-After` instead of returning a partial document, calls are retried only after
  connection errors and on 429/502/503/504, responses are bounded by what the request implies, and redirects are
  never followed, a model removed from a running server counts as an outage. With every stage remote ONNX Runtime and the
  `.onnx` files are not needed, including in the TUI, `models` and the model catalog. The address, stages,
  key (or key file), header, model names, timeout and limits are in the config file, the TUI and the settings API;
  moving the address to another server removes the saved key and says so. See the README.
- Optional Tesseract OCR engine for scanned pages: `engine: "tesseract"` (or `GLEANN_DOCLING_ONNX_ENGINE=tesseract`)
  reads scanned PDF pages, images and pictures inside Office files with the external `tesseract` command, which
  suits scanned documents in Turkish and other languages that the Latin PP-OCR model misreads. Languages:
  `tesseract_langs` / `GLEANN_TESSERACT_LANGS` (default `eng`, for example `tur+eng`; letters, digits, `_` and `+`
  only); executable: `tesseract` / `GLEANN_TESSERACT_BIN`. Both are in the config file, the TUI and the settings API (the executable is shown there read-only: set it with `config set`, the file or the variable).
  The command runs without a shell with a per-page timeout and an output limit, and a cancelled request kills it.
  With the engine selected and the executable missing, the plugin starts, OCR conversions fail with 503 naming the
  executable and how to install it, and `/health` shows `"tesseract": false`. The default engine is unchanged.

### Fixed
- ONNX Runtime is downloaded from NuGet; the GitHub release URLs stopped working. `GLEANN_ORT_URL` points the download at a mirror or a local nupkg (the SHA-256 pin still applies).

## [1.5.7] — 2026-11-29

### Fixed
- arm64 builds on GCC 11: bitllm.c builds its dotprod/i8mm kernels in separate translation units and selects them at run time (the Linux arm64 build failed on ubuntu-22.04).

- Linux release binaries run on glibc 2.35+ (Ubuntu 22.04/24.04) again; v1.5.6 needed glibc 2.38. The Linux release jobs
  now build on ubuntu-22.04 and fail when any binary or bundled library needs a newer glibc.

## [1.5.6] — 2026-11-26

### Fixed

- HTML nested deeper than the parser's 512 open elements is refused with 422 (corrupt input) instead of an
  untyped 500.
- DOCX heading levels beyond Markdown's sixth clamp to `######`: style ids (`Heading9`, localized `Balk9`),
  style names (`heading 9`) and `outlineLvl` 6..8 no longer emit an invalid `#######` heading or drop the
  heading to plain text. Levels 1..6 are unchanged.
- The per-conversion output budget and the zip read budget are safe for concurrent use (a mutex around the
  remaining bytes and the sticky error); parallel page or fragment producers can share one budget without a
  data race.
- Error responses never reveal temporary file paths: every error message is masked at the single write
  choke point (the instance temp dir and the system temp dir become `<temp>`), and the anydoc errors carry
  only the file's base name. A failing in-process anydoc conversion is 422 (corrupt input), not 500; a
  failing anydoc CLI start is 503 (backend unavailable).
- The temp-path mask matches on a path boundary: `/var/tmp/...` and `/tmpfoo` are no longer rewritten when the
  temp directory is `/tmp`.

- A broken, truncated or garbage PDF (and an encrypted one) answers 422 with a clear message and no internal
  path instead of 500: pdftotext exit codes 1 and 3 are `ErrCorruptInput`. Exit 1 counts only when the spooled
  file exists and is readable (otherwise 500, no path); a copy-restricted PDF (exit 3) is still read through
  OCR/VLM when available and is 422 only without it. A missing binary, a signal, a cancelled or timed-out
  conversion and I/O errors keep their own status and are never 422.

### Added

- Per-class conversion limits (P7): heavy work (`.pdf`, images, `.xls`, LibreOffice/anydoc formats, and docx/pptx/epub while OCR or the VLM is enabled) and light work
  (xlsx, html, text; docx, pptx and epub unless OCR/VLM is on) have separate run slots, queues and `Retry-After` estimates, chosen from the
  extension before a slot is taken. `GLEANN_DOCS_MAX_HEAVY` (default 2), `GLEANN_DOCS_HEAVY_QUEUE` (8),
  `GLEANN_DOCS_MAX_LIGHT` (default NumCPU, capped at 8) and `GLEANN_DOCS_LIGHT_QUEUE` (8) configure them; a full
  heavy queue no longer blocks light requests. `/health` reports both under `concurrency` and keeps
  `max_concurrency` as their sum. Worst-case memory is the per-conversion caps x (heavy + light), disk
  (running + queue of both) x 256 MB; see the README.
- Bounded conversion admission (P7): a request arriving when its class has no free ticket is refused before the
  file body is read with `429 Too Many Requests`. The upload is read in full (within the 256 MB cap) before the wait for a slot, so a
  client that disconnects while queued frees its seat and its conversion never starts (net/http only notices a
  closed connection once the body has been read); the context is checked again once the slot is taken.
  `/health` advertises `max_concurrency` (additive; `status` stays `ok`) and keeps answering while all slots
  are busy. Uploads abort with 408 (ticket and spool file released) after `GLEANN_DOCS_UPLOAD_IDLE_TIMEOUT`
  seconds (default 30) without a byte or `GLEANN_DOCS_UPLOAD_MAX_TIME` seconds (default 600) in total (the
  conversion phase is not limited by it), and the server has a 15 s `ReadHeaderTimeout`, so a stalled client cannot
  hold a ticket. Each upload is spooled once, into the per-user temp root only (the multipart parser no longer
  writes a second copy under the system temp directory).
- Every 503 and the 429 carry `Retry-After`: the class's queue position / concurrency x its recent median
  conversion time, clamped to 1..60 s.
- On shutdown, queued requests that have not started are refused with 503 + `Retry-After` and no new
  conversion starts during the grace period; running conversions drain.
- README documents the settings, the worst-case disk and memory (concurrency + queue tickets x 256 MB of
  spooled uploads, (heavy + light) x per-conversion caps) and the 429/503 semantics.
- CI type-checks the cgo `anydoc` wrapper with `go vet -tags anydoc` (libanydoc itself is not built in CI).

## [1.5.5]

### Security

- Access control: every route requires a loopback `Host` (403 otherwise, DNS rebinding), `/health` included;
  every route except `/health` requires the bearer token when one is configured (`GLEANN_PLUGIN_TOKEN` from
  the gleann host, or `--token` / `GLEANN_DOCS_TOKEN`).
- Zip documents (docx, xlsx, pptx, epub, odt, ods, odp) are checked before they are read: entry count, size per
  member, total size and expansion ratio (413).
- A slide, worksheet or spine item that is referenced several times is read and printed once; xls sheet
  records that point at the same sheet are rendered once. All zip data read during one conversion
  (documents and embedded images) is charged against one budget equal to the zip total cap
  (`GLEANN_DOCS_ZIP_MAX_TOTAL_BYTES`, default 1 GiB).
- Total Markdown output per conversion is capped at `GLEANN_DOCS_MAX_MARKDOWN_BYTES` (default 64 MiB), and
  intermediate output buffers (slides, cells, list items, blockquotes, links, table cells, sheets, embedded
  picture text, PDF page text including OCR/model and table output) share that one budget instead of each
  having its own. A write past it answers 413. A test scans the engine sources and fails when output text is
  built with a bare buffer, builder or join outside the budgeted builder (each exemption is listed with its
  reason). Not covered by that budget: the parsed input (XML/HTML tree, cells read so far, the OLE2 stream of
  an xls), the PDF tools' own stdout and per-page layout work (bounded by page geometry), and brief copies
  of an extractor's result by its caller, so peak memory can reach about twice the cap.
- Tables (docx, xlsx and xls, html and epub, pptx) are written by one shared renderer. Before it renders
  anything it projects the output size (rows x width x the minimum bytes per cell, the separator row and the
  cell text) and answers 413 when that exceeds what is left of the Markdown cap; it writes rows straight into
  the size-capped output and never builds the padded grid. A table wider than 16,384 columns (Excel's XFD) is
  422. A 2 KB docx with a 30,000-cell row is refused instead of exhausting memory.
- xlsx: a cell column past XFD (16,384) or a row past 1,048,576 is 422, and the padding cells of a sparse row
  are charged against the Markdown cap, so a few bytes of XML cannot make the reader pad every row to a
  huge column.
- Embedded pictures of docx and pptx files are decoded, read by OCR or the model and released one at a time
  (memory is one decoded picture, not up to 40), and their reads count against the zip budget.
- The anydoc CLI output is read with a limit at the Markdown cap.
- The pixel budget check is overflow-safe (a TIFF declaring 4294967295x4294967295 is 413, a non-positive size is
  422) and a panic of an image decoder on a hostile file is 422 instead of a dropped connection.
- Temporary files live under a per-user root, `<temp dir>/gleann-plugin-docs-<uid>/<port>`. The root is refused
  (logged, system temp directory used, sweep skipped) when it is a symbolic link, belongs to another user or is
  writable by group or others. The sweep of leftovers from earlier versions never follows or removes symbolic
  links and only removes plain files and directories with this plugin's names that belong to the user.

### Fixed

- A conversion whose child process (pdftotext, pdftoppm, LibreOffice, anydoc) was killed because the request
  was cancelled or the server is shutting down is reported as cancelled (503, empty body), or 504 on a
  timeout, not as 422 or 500.
- The LibreOffice error is wrapped with `%w`: an exit status is 422 and the 180 s timeout reaches the 504
  mapping.
- `/health` no longer waits for a model run in progress.
- Shutdown lets running conversions finish for the stop grace, then cancels them and removes the temporary
  files.

### Added

- `.odt`, `.ods`, `.odp` and `.rtf` are advertised in `/info` and accepted by `/convert`. They are converted by
  anydoc: in process when the plugin is built with `-tags anydoc`, otherwise by the `anydoc` CLI (found on PATH,
  `~/.cargo/bin` or `~/.local/bin`); without it the answer is 503.
- Settings: `--token` flag and `GLEANN_DOCS_TOKEN` (bearer token clients must present; `GLEANN_PLUGIN_TOKEN` is
  set by the gleann host and accepted as well); `GLEANN_DOCS_MAX_PIXELS` (default 50,000,000),
  `GLEANN_DOCS_MAX_MARKDOWN_BYTES` (default 64 MiB), `GLEANN_DOCS_ZIP_MAX_ENTRIES` (10,000),
  `GLEANN_DOCS_ZIP_MAX_ENTRY_BYTES` (256 MiB), `GLEANN_DOCS_ZIP_MAX_TOTAL_BYTES` (1 GiB);
  `GLEANN_PLUGIN_STOP_GRACE` (Go duration, default 10 s) sets how long running conversions may finish after
  SIGINT/SIGTERM (grace minus one second, then they are cancelled). A value that is not a positive integer
  (duration for the grace) is ignored.
- `/health` reports which backends are usable and which formats are missing.
- CI workflow that builds, vets and tests (`go test -race`).
