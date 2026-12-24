package config

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"github.com/tevfik/gleann-plugin-docs/internal/docparser"
	"github.com/tevfik/gleann-plugin-docs/internal/indra"
	"github.com/tevfik/gleann-plugin-docs/internal/oip"
	"github.com/tevfik/gleann-plugin-docs/internal/tesseract"
	"github.com/tevfik/gleann/modules/settings"
)

// Settings lists every user-editable setting once. The web form (GET/PUT
// /settings), the TUI and `config set` all edit through it, so they offer the
// same values and refuse the same mistakes.
func Settings() *settings.Registry[Config] {
	return &settings.Registry[Config]{
		Title:      "gleann-plugin-docs",
		ModelsPath: "/models",
		Note:       "Saved to ~/.gleann/docs.json. Restart the plugin (or gleann) to apply.",
		Load:       func() (*Config, error) { return Load(), nil },
		Save:       Save,
		// completed is set by every save.
		Internal: []string{"completed"},
		Validate: func(c *Config) error {
			if c.Deep && !c.VLM {
				return errors.New("deep tables need the Granite VLM")
			}
			// Validate the config as it will be saved: a key that does not
			// follow the address to another server is dropped on save.
			cp := *c
			dropKeyOnMove(Load(), &cp)
			return cp.Validate()
		},
		// Apply ignores a config that was never completed.
		BeforeSave: func(c *Config) { c.Completed = true },
		Fields: []settings.Field[Config]{
			{Key: "engine", Label: "Page parser", Type: settings.Select, Group: "Scanned pages", Default: EngineAuto,
				Help: "How scanned pages and images are read. Layout + PP-OCR is the Apache-2.0 default; Indra is ~2.5x faster on CPU with higher Turkish diacritic accuracy under Datalab's OpenRAIL-M license.",
				Options: settings.Opts(
					EngineAuto, "auto — layout + PP-OCR when installed (or Indra first when prefer_indra is on)",
					EnginePaddle, "paddle — layout model + PP-OCR (~20 MB, Apache-2.0), downloaded when missing",
					EngineIndra, "indra — Datalab Indra OCR (8.3 MB, ~2.5x faster on CPU, strong Turkish & tables; OpenRAIL-M)",
					EngineTesseract, "tesseract — the external tesseract command (needs it installed)",
					EngineOff, "off — no ONNX page parser"),
				Bind: func(c *Config) any { return &c.Engine }},
			{Key: "prefer_indra", Label: "Prefer Indra in auto mode", Type: settings.Bool, Group: "Scanned pages",
				Help:      "When Page parser is auto and licensed Indra weights are installed, try Indra OCR first (~0.4 s/page CPU, sharper Turkish diacritics and table structure) and fall back to Layout + PP-OCR otherwise.",
				VisibleIf: &settings.Cond{Key: "engine", Equals: EngineAuto},
				Bind:      func(c *Config) any { return &c.PreferIndra }},
			{Key: "ocr_profile", Label: "PP-OCR profile", Type: settings.Select, Group: "Scanned pages", Default: "latin",
				Help:    "Script of the documents: latin covers Turkish and other European languages.",
				Options: settings.Opts("latin", "latin", "chinese", "chinese"),
				Bind:    func(c *Config) any { return &c.Profile }},
			{Key: "tesseract_langs", Label: "Tesseract languages", Type: settings.Text, Group: "Scanned pages", Default: tesseract.DefaultLangs,
				Help: "Languages the tesseract engine reads, joined by '+', for example tur+eng. " +
					"Each needs its tesseract language package; letters, digits and _ only.",
				Options:   settings.Opts("eng", "eng", "tur+eng", "tur+eng"),
				VisibleIf: &settings.Cond{Key: "engine", Equals: EngineTesseract},
				Bind:      func(c *Config) any { return &c.TesseractLangs },
				Check: func(_ *Config, v any) (any, error) {
					s := strings.TrimSpace(v.(string))
					if s == "" || s == tesseract.DefaultLangs {
						return "", nil // the default is stored as empty
					}
					if err := tesseract.ValidLangs(s); err != nil {
						return nil, err
					}
					return s, nil
				}},
			{Key: "dpi", Label: "DPI", Type: settings.Number, Group: "Scanned pages", Default: 150,
				Help: "Resolution PDF pages are rendered at for OCR. Higher reads small print better and is slower.",
				Min:  settings.F(72), Max: settings.F(600),
				Options: settings.Opts("150", "150", "200", "200", "300", "300"),
				Bind:    func(c *Config) any { return &c.DPI }},
			{Key: "vlm", Label: "Granite VLM", Type: settings.Bool, Group: "Vision model",
				Help: "Read scanned pages with the Granite-Docling vision model (slower, better layout).",
				Bind: func(c *Config) any { return &c.VLM },
				Check: func(c *Config, v any) (any, error) {
					if v == false {
						c.Deep = false // deep tables need the VLM
					}
					return v, nil
				}},
			{Key: "deep_tables", Label: "Deep tables", Type: settings.Bool, Group: "Vision model",
				Help:      "Send tables to the VLM as well.",
				VisibleIf: &settings.Cond{Key: "vlm", Equals: true},
				Bind:      func(c *Config) any { return &c.Deep }},
			{Key: "vlm_max_pages", Label: "VLM page budget", Type: settings.Number, Group: "Vision model",
				Help: "Scanned pages per document the VLM reads before the faster ONNX parser takes the rest. " +
					"0 = the VLM reads none while the ONNX parser is installed.",
				Min: settings.F(0), Max: settings.F(10000), Step: settings.F(1),
				VisibleIf: &settings.Cond{Key: "vlm", Equals: true},
				Bind:      func(c *Config) any { return &c.VLMMaxPages }},
			{Key: "force_vlm", Label: "VLM for every page", Type: settings.Bool, Group: "Vision model",
				Help:      "Render every PDF page and read it with the VLM, even pages with a text layer. Slow.",
				VisibleIf: &settings.Cond{Key: "vlm", Equals: true},
				Bind:      func(c *Config) any { return &c.ForceVLM }},
			{Key: "threads", Label: "CPU threads", Type: settings.Number, Group: "Performance",
				Help:    "Threads the VLM uses (at least 4). 0 = half the cores; using all cores is slower on a busy machine.",
				Default: 0, Min: settings.F(4), Max: settings.F(256), Step: settings.F(1), Apply: settings.Restart,
				Bind: func(c *Config) any { return &c.Threads }},
			{Key: "scan_text_coverage", Label: "Scan text coverage (0 = default, 0.10)", Type: settings.Number, Group: "Scanned pages", Default: 0,
				Help: "A PDF page under a page-sized picture is read as a scan when its text blocks cover less than this share " +
					"of it (a number between 0 and 1; 0 = the default, 0.10). Raise it to read more pages, lower it to read fewer.",
				Min: settings.F(0), Max: settings.F(0.99), Step: settings.F(0.01), Apply: settings.Restart,
				Bind: func(c *Config) any { return &c.ScanTextCoverage }},
			{Key: "offline", Label: "Offline", Type: settings.Bool, Group: "Performance",
				Help: "Never download missing models; pages that need them are skipped.",
				Bind: func(c *Config) any { return &c.Offline }},
			{Key: "indra_license_accepted", Label: "Accept the Indra model license", Type: settings.Bool, Group: "Scanned pages",
				Help: "The Indra weights are under a modified OpenRAIL-M license: free for research, personal use and " +
					"organisations under USD 20M in revenue and funding. Read it before accepting: " +
					"https://huggingface.co/datalab-to/indra-ocr/blob/main/LICENSE",
				VisibleIf: &settings.Cond{Key: "engine", Equals: EngineIndra},
				Bind:      func(c *Config) any { return &c.IndraLicenseAccepted }},
			inferURLField(), inferStagesField(), inferTokenField(),
			{Key: "infer_token_file", Label: "Key file", Type: settings.Path, Group: "Remote inference",
				Help: "File holding the key (a systemd credential or a mounted secret), instead of storing it in the settings file.",
				Bind: func(c *Config) any { return &c.InferTokenFile },
				Check: func(_ *Config, v any) (any, error) {
					p := v.(string)
					if strings.ContainsAny(p, "\r\n\x00") {
						return nil, errors.New("not a file name")
					}
					return p, nil
				}},
			{Key: "infer_auth_header", Label: "Key header", Type: settings.Text, Group: "Remote inference",
				Help: "Header that carries the key. Empty = Authorization: Bearer <key>.",
				Bind: func(c *Config) any { return &c.InferAuthHeader },
				Check: func(_ *Config, v any) (any, error) {
					h := v.(string)
					if err := oip.ValidAuthHeader(h); err != nil {
						return nil, err
					}
					if strings.EqualFold(h, "Authorization") {
						return "", nil
					}
					return h, nil
				}},
			{Key: "infer_allow_plaintext", Label: "Allow plain http://", Type: settings.Bool, Group: "Remote inference",
				Help: "Send the key and the page images over http:// to a server that is not this machine. Leave off unless the network is trusted.",
				Bind: func(c *Config) any { return &c.InferAllowPlaintext }},
			{Key: "infer_binary", Label: "Binary tensors", Type: settings.Bool, Group: "Remote inference",
				Help: "Exchange tensors with the server as raw bytes instead of numbers as text: much faster for whole pages. Only for a server with the binary tensor data extension, such as NVIDIA Triton.",
				Bind: func(c *Config) any { return &c.InferBinary }},
			inferModelField("infer_model_layout", "Layout model name", docparser.StageLayout, func(c *Config) any { return &c.InferModelLayout }),
			inferModelField("infer_model_det", "Detection model name", docparser.StageDet, func(c *Config) any { return &c.InferModelDet }),
			inferModelField("infer_model_rec", "Recognition model name", docparser.StageRec, func(c *Config) any { return &c.InferModelRec }),
			inferModelField("infer_model_indra_det", "Indra detection model name", docparser.StageIndraDet, func(c *Config) any { return &c.InferModelIndraDet }),
			inferModelField("infer_model_indra_rec", "Indra recognition model name", docparser.StageIndraRec, func(c *Config) any { return &c.InferModelIndraRec }),
			inferModelField("infer_model_indra_order", "Indra reading-order model name", docparser.StageIndraOrder, func(c *Config) any { return &c.InferModelIndraOrder }),
			{Key: "infer_indra_classes", Label: "Indra character set", Type: settings.Text, Group: "Remote inference",
				Help: "Characters the remote Indra recogniser reads: auto (by the class count the server declares), full (all 1698 classes) " +
					"or tr-en (the 347-class Turkish + English subset). Empty = auto.",
				Options: settings.Opts("auto", "by the class count the server declares", "full", "the full vocabulary", "tr-en", "Turkish + English subset"),
				Bind:    func(c *Config) any { return &c.InferIndraClasses },
				Check: func(_ *Config, v any) (any, error) {
					switch s := v.(string); s {
					case "", "auto":
						return "", nil
					case "full", "tr-en":
						return s, nil
					}
					return nil, errors.New("want auto, full or tr-en")
				}},
			{Key: "infer_indra_order_lines", Label: "Indra order lines per request", Type: settings.Number, Group: "Remote inference", Default: docparser.DefaultIndraOrderLines,
				Help: "Most lines one remote reading-order request carries; a page with more lines, or one the server refuses, is ordered whole by the local order model.",
				Min:  settings.F(2), Max: settings.F(100000), Step: settings.F(16), Bind: func(c *Config) any { return &c.InferIndraOrderLines }},
			{Key: "infer_fallback", Label: "When the server is unavailable", Type: settings.Select, Group: "Remote inference", Default: docparser.FallbackLocal,
				Help: "What a remote stage does when the server is down, unreachable, not ready or no longer serves the model, after its retries. " +
					"local: run that stage on the local model for the page, if the model files and ONNX Runtime are already installed " +
					"(nothing is ever downloaded; `models list` shows whether they are); otherwise the conversion fails with a 503 that names the missing file. " +
					"error: fail the conversion with a 503. Neither sends a page anywhere else, so this can be changed over HTTP without the access token.",
				Options: settings.Opts(docparser.FallbackLocal, "local: read the page on this machine when its models are installed",
					docparser.FallbackError, "error: fail the conversion (503) and let the caller retry"),
				Bind: func(c *Config) any { return &c.InferFallback },
				Check: func(_ *Config, v any) (any, error) {
					m, err := docparser.ParseFallback(v.(string))
					if err != nil {
						return nil, err
					}
					if m == docparser.FallbackLocal {
						return "", nil // the default is stored as empty
					}
					return m, nil
				}},
			{Key: "infer_fallback_idle", Label: "Unload an idle local model after", Type: settings.Text, Group: "Remote inference",
				Help: "How long a local fallback model stays loaded without a page, as a duration such as 30s or 10m. " +
					"Empty = " + docparser.DefaultFallbackIdle.String() + "; 0 keeps it loaded until the plugin stops. The model is opened again by the next outage. " +
					"Applies after a restart.",
				Bind: func(c *Config) any { return &c.InferFallbackIdle },
				Check: func(_ *Config, v any) (any, error) {
					s := strings.TrimSpace(v.(string))
					if _, err := docparser.ParseFallbackIdle(s); err != nil {
						return nil, err
					}
					if s == docparser.DefaultFallbackIdle.String() {
						return "", nil
					}
					return s, nil
				}},
			{Key: "infer_timeout", Label: "Inference timeout (s)", Type: settings.Number, Group: "Remote inference", Default: docparser.DefaultInferTimeout,
				Help: "Seconds one model call may take, retries included.",
				Min:  settings.F(1), Max: settings.F(900), Step: settings.F(5), Bind: func(c *Config) any { return &c.InferTimeout }},
			{Key: "infer_max_inflight", Label: "Concurrent inference calls", Type: settings.Number, Group: "Remote inference", Default: docparser.DefaultInferInflight,
				Help: "How many model calls may be in flight at once.",
				Min:  settings.F(1), Max: settings.F(64), Step: settings.F(1), Bind: func(c *Config) any { return &c.InferMaxInflight }},
			{Key: "infer_max_response_mb", Label: "Largest response (MB)", Type: settings.Number, Group: "Remote inference", Default: docparser.DefaultInferMaxMB,
				Help: "Upper limit on one response, on top of the size the request implies.",
				Min:  settings.F(1), Max: settings.F(4096), Step: settings.F(16), Bind: func(c *Config) any { return &c.InferMaxResponseMB }},
			// Leave these empty: each is found automatically, and the empty
			// field shows what was found. Set one only to override it.
			pathField("ort_lib", "ONNX Runtime library", "libonnxruntime to load (1.24 or newer). Empty = ~/.gleann/lib, then the system.",
				func(c *Config) any { return &c.ORTLib }, foundORT),
			pathField("soffice", "LibreOffice (soffice)", "Converts .doc, .ppt and .xls. Empty = found on PATH.",
				func(c *Config) any { return &c.SOffice }, foundSoffice),
			pathField("tesseract", "Tesseract", "The tesseract executable for the tesseract engine. Empty = found on PATH.",
				func(c *Config) any { return &c.Tesseract }, foundTesseract),
			pathField("parser_models", "Layout + OCR models", "Directory of the layout and PP-OCR models.",
				func(c *Config) any { return &c.ParserModels }, func(*Config) string { return docparser.ModelDir() }),
			pathField("vlm_models", "VLM models", "Directory of the Granite-Docling VLM.",
				func(c *Config) any { return &c.VLMModels }, func(*Config) string { return docparser.VLMModelDir() }),
			pathField("indra_models", "Indra models", "Directory of the Indra OCR models.",
				func(c *Config) any { return &c.IndraModels }, func(*Config) string { return indra.ModelDir() }),
		},
	}
}

// foundORT is the libonnxruntime the automatic lookup picks.
func foundORT(*Config) string {
	if p, err := docparser.FindORTLibrary(); err == nil {
		return p
	}
	return "not found (Setup -> Download Models installs it)"
}

// foundSoffice is the LibreOffice binary on PATH.
func foundSoffice(*Config) string {
	for _, n := range []string{"soffice", "libreoffice"} {
		if p, err := exec.LookPath(n); err == nil {
			return p
		}
	}
	return "not found (needed only for .doc, .ppt and .xls)"
}

// foundTesseract is the tesseract executable the lookup finds (setting, GLEANN_TESSERACT_BIN, then PATH).
func foundTesseract(c *Config) string {
	if p, err := tesseract.Locate(c.Tesseract); err == nil {
		return p
	}
	return "not found (needed only for the tesseract engine; " + tesseract.InstallHint + ")"
}

// pathField is an optional path in the Paths group that must exist when set;
// found describes what an empty value resolves to.
func pathField(key, label, help string, bind func(*Config) any, found func(*Config) string) settings.Field[Config] {
	if env, ok := LocalOnly[key]; ok {
		help += fmt.Sprintf(localOnlyHelp, key, env)
	}
	return settings.Field[Config]{Key: key, Label: label, Type: settings.Path, Group: "Paths", Help: help, Bind: bind, Placeholder: found,
		Check: func(_ *Config, v any) (any, error) {
			p := v.(string)
			if p == "" {
				return "", nil
			}
			if strings.HasPrefix(p, "~/") {
				if home, err := os.UserHomeDir(); err == nil {
					p = filepath.Join(home, p[2:])
				}
			}
			if _, err := os.Stat(p); err != nil {
				return nil, fmt.Errorf("%s does not exist", p)
			}
			return p, nil
		}}
}

// Remote inference. The address, the key and what widens where document images
// go need the plugin's access token to change over HTTP (see NeedsToken).

func inferURLField() settings.Field[Config] {
	return settings.Field[Config]{Key: "infer_url", Label: "Inference server", Type: settings.Text, Group: "Remote inference",
		Help: "Address of a server that speaks the Open Inference Protocol (KServe V2), for example Triton, OpenVINO Model Server, " +
			"KServe or MLServer. Empty = the layout and OCR models run on this machine. Scanned pages and images are sent to it. " +
			"Changing it to another server removes the saved key. Changing it over HTTP needs the access token.",
		Placeholder: func(*Config) string { return "this machine" },
		Bind:        func(c *Config) any { return &c.InferURL },
		Check: func(_ *Config, v any) (any, error) {
			s := v.(string)
			if s == "" {
				return "", nil
			}
			if _, err := oip.ParseBaseURL(s); err != nil {
				return nil, err
			}
			return s, nil
		}}
}

func inferStagesField() settings.Field[Config] {
	return settings.Field[Config]{Key: "infer_stages", Label: "Remote stages", Type: settings.Text, Group: "Remote inference",
		Help: "Which models run on the server: layout, det (text detection), rec (text recognition) for the PP-OCR parser, " +
			"indra_det, indra_rec, indra_order for the indra engine, comma separated. Empty = layout, det and rec. " +
			"The others run locally. Changing it over HTTP needs the access token.",
		Options: settings.Opts("det,rec", "OCR only (page layout stays local)", "layout,det,rec", "all three PP-OCR stages",
			"indra_det,indra_rec,indra_order", "all three Indra stages"),
		Bind: func(c *Config) any { return &c.InferStages },
		Check: func(_ *Config, v any) (any, error) {
			s := v.(string)
			if s == "" {
				return "", nil
			}
			stages, err := docparser.ParseStages(s)
			if err != nil {
				return nil, err
			}
			if slices.Equal(stages, docparser.Stages) {
				return "", nil // the default is stored as empty
			}
			return strings.Join(stages, ","), nil
		}}
}

func inferTokenField() settings.Field[Config] {
	return settings.Field[Config]{Key: "infer_token", Label: "Inference key", Type: settings.Secret, Group: "Remote inference",
		Help: "Credential for the server, sent as Authorization: Bearer <key>. Stored in the settings file (mode 0600), never shown again. " +
			"Prefer the key file for production. Changing it over HTTP needs the access token.",
		Bind: func(c *Config) any { return &c.InferToken },
		Check: func(c *Config, v any) (any, error) {
			s := v.(string)
			if strings.ContainsAny(s, "\r\n\x00") {
				return nil, errors.New("must be one line")
			}
			c.keyTouched = true // an explicit key stays when the address changes in the same edit
			return s, nil
		}}
}

func inferModelField(key, label, stage string, bind func(*Config) any) settings.Field[Config] {
	return settings.Field[Config]{Key: key, Label: label, Type: settings.Text, Group: "Remote inference",
		Help: "Name of the " + stage + " model on the server, optionally name@version. Empty = the default.",
		Placeholder: func(c *Config) string {
			p, _ := docparser.ProfileByName(c.Profile)
			return docparser.ModelStem(stage, p)
		},
		Bind: bind,
		Check: func(c *Config, v any) (any, error) {
			s := v.(string)
			if s == "" {
				return "", nil
			}
			if _, err := oip.ParseModelRef(s); err != nil {
				return nil, err
			}
			if p, _ := docparser.ProfileByName(c.Profile); s == docparser.ModelStem(stage, p) {
				return "", nil // the default is stored as empty
			}
			return s, nil
		}}
}
