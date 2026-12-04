package indra

import (
	"os"
	"path/filepath"
	"slices"

	"github.com/tevfik/gleann-plugin-docs/internal/docparser"
)

// ModelDirEnv overrides the Indra model directory.
const ModelDirEnv = "GLEANN_INDRA_MODELS"

// License is shown before the models are downloaded: the code is Apache-2.0
// but the weights carry a modified OpenRAIL-M license with commercial limits.
const License = "Indra OCR weights (datalab-to/indra-ocr) are under a modified OpenRAIL-M license: " +
	"free for research, personal use and organisations under USD 5M in revenue and funding; " +
	"larger organisations need a commercial license from Datalab, and the weights may not be used " +
	"to compete with Datalab's API. Read it before you use them: " +
	"https://huggingface.co/datalab-to/indra-ocr/blob/" + indraRev + "/LICENSE"

// indraRev pins the Hugging Face revision the checksums below belong to: revision a04fa100e778 of
// datalab-to/indra-ocr (the "Indra OCR 1.2.0 models" commit; tag v1.2.0 carries the same files), the weights the
// indra-ocr 1.2.0 package reads. Moving it means re-checking every checksum and size.
const indraRev = "a04fa100e778192aa54d040a983983c6d3ee4ce5"

func spec(name, file, sha string, size int64) docparser.ModelSpec {
	return docparser.ModelSpec{
		Name:   name,
		File:   file,
		URL:    "https://huggingface.co/datalab-to/indra-ocr/resolve/" + indraRev + "/" + file,
		SHA256: sha,
		Size:   size,
	}
}

// Models are the files the Go port reads (Latin-script path: detector,
// recogniser, reading order and the vocabulary), about 9 MB.
func Models() []docparser.ModelSpec {
	return []docparser.ModelSpec{
		spec("det", "det.onnx", "f2bd4cba23e9c328cf7ec824634e423e191a2c6aacbbf35c62bd79dd70f62f59", 389948),
		spec("rec", "rec.onnx", "f70335cbbe4162130a414d6c360857f05b6380d4f9af5d8980685508be7bb0f7", 5040846),
		spec("order", "order.onnx", "39e88629bca761896834379e33e65ffbf5a4b92bb937d60a73797cf8d23a7fc0", 3025760),
		spec("meta", "meta.json", "8c28c6f0aeb81fa23b39ba4e5a89279a19755719fde5b948e0c8dacd71700115", 212035),
	}
}

// ModelDir returns $GLEANN_INDRA_MODELS, else ~/.gleann/models/indra.
func ModelDir() string {
	if d := os.Getenv(ModelDirEnv); d != "" {
		return d
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return filepath.Join(".gleann", "models", "indra")
	}
	return filepath.Join(home, ".gleann", "models", "indra")
}

// Installed reports whether every model file is present with the right checksum.
func Installed(dir string) bool {
	for _, m := range Models() {
		if docparser.VerifyModel(dir, m) != nil {
			return false
		}
	}
	return true
}

// ModelsFor lists the files needed when the given Indra stages run on an inference server: the vocabulary
// (meta.json) and the order model always (the local order model orders pages the server does not take), the
// detector and the recogniser unless they are remote.
func ModelsFor(remote []string) []docparser.ModelSpec {
	var specs []docparser.ModelSpec
	for _, m := range Models() {
		if (m.Name == "det" && slices.Contains(remote, docparser.StageIndraDet)) ||
			(m.Name == "rec" && slices.Contains(remote, docparser.StageIndraRec)) {
			continue
		}
		specs = append(specs, m)
	}
	return specs
}

// NeedsONNXRuntimeFor reports whether a local session may run: not when all three stages are remote. A page the
// server does not order then fails unless the runtime and order.onnx are installed (see ModelsFor).
func NeedsONNXRuntimeFor(remote []string) bool {
	for _, st := range docparser.IndraStages {
		if !slices.Contains(remote, st) {
			return true
		}
	}
	return false
}

// FallbackSpecs lists the model files an outage of the given remote Indra stages would need on this machine: the
// detector, recogniser and order model of every stage that runs on the server.
func FallbackSpecs(remote []string) []docparser.ModelSpec {
	var specs []docparser.ModelSpec
	for _, m := range Models() {
		if (m.Name == "det" && slices.Contains(remote, docparser.StageIndraDet)) ||
			(m.Name == "rec" && slices.Contains(remote, docparser.StageIndraRec)) ||
			(m.Name == "order" && slices.Contains(remote, docparser.StageIndraOrder)) {
			specs = append(specs, m)
		}
	}
	return specs
}
