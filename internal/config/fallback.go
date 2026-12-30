package config

import (
	"os"

	"github.com/tevfik/gleann-plugin-docs/internal/docparser"
	"github.com/tevfik/gleann-plugin-docs/internal/indra"
)

// EffectiveFallback is the infer_fallback mode that applies: the environment first, then this config ("local" or
// "error"; an unreadable value counts as the default).
func (c *Config) EffectiveFallback() string {
	v := c.InferFallback
	if e, ok := os.LookupEnv(docparser.InferFallbackEnv); ok {
		v = e
	}
	m, err := docparser.ParseFallback(v)
	if err != nil {
		return docparser.FallbackLocal
	}
	return m
}

// LocalFallback lists the local model files an outage of the inference server would need for the stages that run
// on it, and which of them are not installed. It is the setup screens' and `models list`'s answer to "is the
// fallback ready"; nothing is downloaded or read.
type LocalFallback struct {
	Name    string                // what the files are, for a menu line
	Dir     string                // where they are looked up
	Specs   []docparser.ModelSpec // the files the remote stages would need (not those the local stages already need)
	Missing []string              // file names, and "onnxruntime", that are not installed
	// Indra tells the Indra engine's files from the PP-OCR parser's.
	Indra bool
}

// Ready reports whether nothing is missing.
func (f *LocalFallback) Ready() bool { return f != nil && len(f.Missing) == 0 }

// LocalFallback returns the fallback of the selected page parser, or nil when infer_fallback is error, no stage
// runs on the server, or the parser is not an ONNX one.
func (c *Config) LocalFallback() *LocalFallback {
	if c.EffectiveFallback() != docparser.FallbackLocal {
		return nil
	}
	var f *LocalFallback
	switch c.Engine {
	case EngineOff, EngineTesseract:
		return nil
	case EngineIndra:
		remote := c.RemoteIndraStages()
		if len(remote) == 0 {
			return nil
		}
		f = &LocalFallback{Name: "Indra OCR (local fallback)", Dir: c.IndraModelDir(), Specs: indra.FallbackSpecs(remote), Indra: true}
	default:
		remote := c.RemoteStages()
		if len(remote) == 0 {
			return nil
		}
		p, err := docparser.ProfileByName(c.Profile)
		if err != nil {
			return nil
		}
		f = &LocalFallback{Name: "Layout + PP-OCR (local fallback)", Dir: c.ParserModelDir(), Specs: docparser.FallbackSpecs(p, remote)}
	}
	f.Missing = docparser.FallbackMissing(f.Dir, f.Specs, false)
	if _, err := c.FindORTLibrary(); err != nil {
		f.Missing = append(f.Missing, "onnxruntime")
	}
	return f
}
