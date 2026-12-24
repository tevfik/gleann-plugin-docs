package engine

import (
	"archive/zip"
	"bytes"
	"context"
	"image"
	"image/color"
	"image/png"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/image/bmp"
	"golang.org/x/image/tiff"
)

func solid(w, h int) image.Image {
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.Set(x, y, color.RGBA{uint8(x), uint8(y), 7, 255})
		}
	}
	return img
}

func TestExtraImageFormatsDecodeToPNG(t *testing.T) {
	dir := t.TempDir()
	for ext, enc := range map[string]func(io.Writer, image.Image) error{
		".tiff": func(w io.Writer, i image.Image) error { return tiff.Encode(w, i, nil) },
		".bmp":  bmp.Encode,
	} {
		p := filepath.Join(dir, "x"+ext)
		var buf bytes.Buffer
		if err := enc(&buf, solid(64, 48)); err != nil {
			t.Fatal(err)
		}
		os.WriteFile(p, buf.Bytes(), 0o644)
		out, cleanup, err := rasterToPNG(t, p)
		if err != nil {
			t.Fatalf("%s: %v", ext, err)
		}
		f, _ := os.Open(out)
		img, err := png.Decode(f)
		f.Close()
		cleanup()
		if err != nil || img.Bounds().Dx() != 64 || img.Bounds().Dy() != 48 {
			t.Errorf("%s: bad PNG (%v)", ext, err)
		}
	}
	// the routing table must know the extensions
	for _, e := range []string{".tif", ".tiff", ".bmp", ".webp"} {
		if !extraImageExts[e] {
			t.Errorf("%s not routed", e)
		}
	}
}

func TestConvertTiffWithoutReaderSaysSo(t *testing.T) {
	p := filepath.Join(t.TempDir(), "x.tif")
	var buf bytes.Buffer
	tiff.Encode(&buf, solid(300, 300), nil)
	os.WriteFile(p, buf.Bytes(), 0o644)
	_, _, err := (&EIFDoclingEngine{}).Convert(context.Background(), p)
	if err == nil || strings.Contains(err.Error(), "unsupported file extension") {
		t.Fatalf("want the 'needs OCR or the VLM' error, got %v", err)
	}
}

func TestListEmbeddedImagesSkipsSmallAndUndecodable(t *testing.T) {
	p := filepath.Join(t.TempDir(), "x.docx")
	f, _ := os.Create(p)
	zw := zip.NewWriter(f)
	add := func(name string, b []byte) { w, _ := zw.Create(name); w.Write(b) }
	enc := func(i image.Image) []byte { var b bytes.Buffer; png.Encode(&b, i); return b.Bytes() }
	add("word/media/image1.png", enc(solid(400, 300)))
	add("word/media/icon.png", enc(solid(32, 32)))
	add("word/media/image2.emf", []byte("not an image"))
	add("word/other/image3.png", enc(solid(400, 300)))
	zw.Close()
	f.Close()
	got, err := collectEmbedded(p, "word/media")
	if err != nil || len(got) != 1 || got[0].Name != "image1.png" {
		t.Fatalf("got %v err %v", got, err)
	}
}

// With the ONNX reader available, text inside a picture embedded in a DOCX must
// end up in the output (it was dropped before).
func TestEmbeddedImageTextIsRead(t *testing.T) {
	scan := filepath.Join("..", "..", "testdata", "documents", "scanned_table.png")
	src := filepath.Join("..", "..", "testdata", "documents", "technical_report.docx")
	if _, err := os.Stat(scan); err != nil {
		t.Skip("testdata missing")
	}
	eng := &EIFDoclingEngine{}
	eng.initHybrid()
	if eng.hybrid == nil {
		t.Skip("ONNX reader not available (set GLEANN_ORT_LIB)")
	}
	defer eng.Close()
	dst := filepath.Join(t.TempDir(), "with_image.docx")
	in, _ := zip.OpenReader(src)
	defer in.Close()
	out, _ := os.Create(dst)
	zw := zip.NewWriter(out)
	for _, f := range in.File {
		w, _ := zw.Create(f.Name)
		rc, _ := f.Open()
		io.Copy(w, rc)
		rc.Close()
	}
	w, _ := zw.Create("word/media/scan.png")
	b, _ := os.ReadFile(scan)
	w.Write(b)
	zw.Close()
	out.Close()
	md, _, err := eng.Convert(context.Background(), dst)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(md, "Embedded image: scan.png") || !strings.Contains(md, "Document Extraction Benchmark") {
		t.Errorf("embedded image text missing:\n%s", md[max(0, len(md)-600):])
	}
}

func TestPlaceImageTexts(t *testing.T) {
	md := "Intro\n\nChart: parcels per month.\n\n" + imageMarker("image1.png") + "\n\nMiddle\n\n" +
		imageMarker("image2.png") + "\n\n" + imageMarker("image1.png") + "\n\nEnd"
	got := placeImageTexts(md, map[string]string{"image1.png": "## Parcels\n\n Jan 12", "image3.png": "Header logo"},
		[]string{"image1.png", "image3.png"})
	want := "Intro\n\nChart: parcels per month.\n\n> Picture text: Parcels\n> Jan 12\n\nMiddle\n\nEnd" +
		"\n\n## Embedded image: image3.png\n\nHeader logo\n"
	if got != want {
		t.Errorf("got\n%q\nwant\n%q", got, want)
	}
	if got := placeImageTexts(imageMarker("a.png")+"\n\nText", nil, nil); got != "Text" {
		t.Errorf("markers without text must go: %q", got)
	}
}

// A DOCX picture leaves its marker where it stands: after its caption, and after a table that holds one.
func TestExtractDocxMarksPictures(t *testing.T) {
	const ns = `xmlns:w="w" xmlns:a="a" xmlns:r="r" xmlns:v="v"`
	doc := `<w:document ` + ns + `><w:body>` +
		`<w:p><w:r><w:t>Chart: parcels per month.</w:t></w:r></w:p>` +
		`<w:p><w:r><w:drawing><a:graphic><a:blip r:embed="rId5"/></a:graphic></w:drawing></w:r></w:p>` +
		`<w:p><w:r><w:t>Between.</w:t></w:r></w:p>` +
		`<w:tbl><w:tr><w:tc><w:p><w:r><w:t>Cell</w:t></w:r><w:r><w:pict><v:imagedata r:id="rId6"/></w:pict></w:r></w:p></w:tc></w:tr></w:tbl>` +
		`<w:p><w:r><w:t>After.</w:t></w:r><w:r><w:drawing><a:blip r:embed="rId9"/></w:drawing></w:r></w:p>` +
		`</w:body></w:document>`
	rels := `<Relationships><Relationship Id="rId5" Target="media/image1.png"/>` +
		`<Relationship Id="rId6" Target="media/image2.jpeg"/><Relationship Id="rId7" Target="styles.xml"/></Relationships>`
	p := writeZip(t, "x.docx", map[string]string{"word/document.xml": doc, "word/_rels/document.xml.rels": rels})
	got, err := ExtractDocx(p)
	if err != nil {
		t.Fatal(err)
	}
	want := "Chart: parcels per month.\n\n" + imageMarker("image1.png") + "\n\nBetween.\n\n| Cell |\n| --- |\n\n" +
		imageMarker("image2.jpeg") + "\n\nAfter."
	if got != want {
		t.Errorf("got\n%q\nwant\n%q", got, want)
	}
}

// A PPTX slide's pictures leave their markers under the slide's text.
func TestExtractPPTXMarksPictures(t *testing.T) {
	slide := `<p:sld xmlns:p="p" xmlns:a="a" xmlns:r="r"><p:cSld><p:spTree>` +
		`<p:sp><p:txBody><a:p><a:r><a:t>Fleet by type</a:t></a:r></a:p></p:txBody></p:sp>` +
		`<p:pic><p:blipFill><a:blip r:embed="rId2"/></p:blipFill></p:pic>` +
		`<p:pic><p:blipFill><a:blip r:embed="rId2"/></p:blipFill></p:pic>` +
		`</p:spTree></p:cSld></p:sld>`
	rels := `<Relationships><Relationship Id="rId1" Target="../slideLayouts/slideLayout1.xml"/>` +
		`<Relationship Id="rId2" Target="../media/image3.png"/></Relationships>`
	p := writeZip(t, "x.pptx", map[string]string{"ppt/slides/slide1.xml": slide, "ppt/slides/_rels/slide1.xml.rels": rels})
	got, _, err := ExtractPPTX(p)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(got, "Fleet by type") || strings.Count(got, imageMarker("image3.png")) != 1 ||
		strings.Index(got, "Fleet by type") > strings.Index(got, imageMarker("image3.png")) {
		t.Errorf("got %q", got)
	}
}

func rasterToPNG(t *testing.T, path string) (string, func(), error) {
	t.Helper()
	img, err := decodeImage(path)
	if err != nil {
		return "", nil, err
	}
	return writeTempPNG(img)
}
