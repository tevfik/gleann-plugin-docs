package engine

import (
	"archive/zip"
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"image/png"
	"io"
	"log"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"

	"github.com/tevfik/gleann-plugin-docs/internal/docparser"
	_ "golang.org/x/image/bmp"  // .bmp inputs (.tif/.tiff: limits.go imports the TIFF decoder)
	_ "golang.org/x/image/webp" // .webp inputs
)

// Extra raster formats are decoded in Go and handed to the page readers as PNG,
// because the VLM loader and the OCR path only take PNG/JPEG files.
var extraImageExts = map[string]bool{".tif": true, ".tiff": true, ".bmp": true, ".webp": true}

// Pictures embedded in Office files are read like scanned pages. Tiny images
// (icons, bullets, logos) are skipped, the count is capped.
const (
	minEmbeddedSide   = 200
	maxEmbeddedImages = 40
)

// convertRaster reads a .tif, .bmp or .webp file, a TIFF with all its pages.
func (e *EIFDoclingEngine) convertRaster(ctx context.Context, path string) (string, int, error) {
	_, ob := budgetFrom(ctx)
	var texts []string
	err := eachTIFFPage(path, func(i, pages int, img image.Image) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		tmp, cleanup, err := writeTempPNG(img)
		if err != nil {
			return err
		}
		defer cleanup()
		md, err := e.convertPage(ctx, tmp)
		if err != nil {
			what := "OCR failed on " + filepath.Base(path)
			if pages > 1 {
				what = fmt.Sprintf("OCR failed on page %d of %s", i+1, filepath.Base(path))
			}
			return pageFailure(err, what)
		}
		texts = append(texts, md)
		return chargeText(ob, md)
	})
	if err != nil {
		return "", 0, err
	}
	pages := len(texts)
	if pages > 1 {
		if err := markPages(ctx, ob, texts, func(i int) int { return i + 1 }); err != nil {
			return "", 0, err
		}
		texts = slices.DeleteFunc(texts, func(t string) bool { return strings.TrimSpace(t) == "" })
	}
	md, err := joinBudgeted(ob, texts, "\n\n")
	return md, pages, err
}

func writeTempPNG(img image.Image) (string, func(), error) {
	f, err := os.CreateTemp(TempDir(), "gleann-img-*.png")
	if err != nil {
		return "", nil, err
	}
	cleanup := func() { os.Remove(f.Name()) }
	if err := png.Encode(f, img); err != nil {
		f.Close()
		cleanup()
		return "", nil, err
	}
	if err := f.Close(); err != nil {
		cleanup()
		return "", nil, err
	}
	return f.Name(), cleanup, nil
}

// embeddedImage is one picture found inside an OOXML package.
type embeddedImage struct {
	Name string
	Img  image.Image
}

// forEachEmbeddedImage calls fn with every decodable picture under mediaDir
// ("word/media", "ppt/media") in name order, one at a time: an image is read,
// decoded, handed to fn and released before the next one is touched, so memory
// stays at one decoded picture. EMF/WMF/SVG, tiny icons and anything
// undecodable are skipped. Member reads are charged to the conversion's zip
// budget; when it is exhausted the walk stops with ErrTooLarge. fn returns
// false to stop early.
func forEachEmbeddedImage(zipPath, mediaDir string, fn func(embeddedImage) bool) error {
	r, err := zip.OpenReader(zipPath)
	if err != nil {
		return err
	}
	defer r.Close()
	var names []*zip.File
	for _, f := range r.File {
		if path.Dir(f.Name) == mediaDir {
			names = append(names, f)
		}
	}
	sort.Slice(names, func(i, j int) bool { return names[i].Name < names[j].Name })
	budget := newZipBudget()
	seen := 0
	for _, f := range names {
		if seen >= maxEmbeddedImages {
			log.Printf("[docling-eif] %s: only the first %d embedded images are read", filepath.Base(zipPath), maxEmbeddedImages)
			break
		}
		img, ok, err := readEmbeddedImage(budget, f, zipPath)
		if err != nil {
			return err
		}
		if !ok {
			continue
		}
		seen++
		if !fn(embeddedImage{Name: path.Base(f.Name), Img: img}) {
			break
		}
	}
	return nil
}

// readEmbeddedImage decodes one member. ok is false for a member to skip; err
// is only ErrTooLarge from the zip budget.
func readEmbeddedImage(budget *zipBudget, f *zip.File, zipPath string) (image.Image, bool, error) {
	rc, err := openEntry(budget, f)
	if err != nil {
		return nil, false, nil
	}
	data, err := io.ReadAll(io.LimitReader(rc, 64<<20))
	rc.Close()
	if errors.Is(err, ErrTooLarge) {
		return nil, false, err
	}
	if err != nil {
		return nil, false, nil
	}
	rd := bytes.NewReader(data)
	if err := checkImageConfig(rd, MaxPixels()); err != nil {
		if errors.Is(err, ErrTooLarge) {
			log.Printf("[docling-eif] %s: embedded image %s skipped: %v", filepath.Base(zipPath), path.Base(f.Name), err)
		}
		return nil, false, nil
	}
	img, err := decodeImageSafe(rd)
	if err != nil {
		return nil, false, nil
	}
	if bd := img.Bounds(); bd.Dx() < minEmbeddedSide || bd.Dy() < minEmbeddedSide {
		return nil, false, nil
	}
	return docparser.Upright(img, imageOrientation(rd)), true, nil
}

// imageMarkerRe matches the marker the DOCX/PPTX extractors leave where a
// picture stands, with the block break written before it.
var imageMarkerRe = regexp.MustCompile(`(?:\n\n)?<!-- gleann-image: (\S+) -->`)

// imageMarker is the placeholder for picture name (a base name under the media
// folder) in extracted Office Markdown.
func imageMarker(name string) string { return "<!-- gleann-image: " + name + " -->" }

// pictureTextBlock formats the text read from a picture as a quote block, the
// same "Picture text" form digital PDF pages use: one line per OCR line, empty
// lines and heading marks dropped (a heading inside a picture must not start a
// new section away from its caption).
func pictureTextBlock(text string) string {
	var lines []string
	for _, l := range strings.Split(text, "\n") {
		if l = strings.TrimSpace(strings.TrimLeft(strings.TrimSpace(l), "#")); l != "" {
			lines = append(lines, l)
		}
	}
	return "> Picture text: " + strings.Join(lines, "\n> ")
}

// placeImageTexts puts each picture's text where its marker stands (first
// marker only) and removes the other markers. Pictures with text but no marker
// (headers, footers, other extractors) are appended at the end as before.
func placeImageTexts(md string, texts map[string]string, order []string) string {
	placed := map[string]bool{}
	md = imageMarkerRe.ReplaceAllStringFunc(md, func(m string) string {
		name := imageMarkerRe.FindStringSubmatch(m)[1]
		t, ok := texts[name]
		if !ok || placed[name] {
			return ""
		}
		placed[name] = true
		return "\n\n" + pictureTextBlock(t)
	})
	md = strings.TrimLeft(md, "\n")
	var b strings.Builder
	b.WriteString(md)
	for _, name := range order {
		if !placed[name] {
			fmt.Fprintf(&b, "\n\n## Embedded image: %s\n\n%s\n", name, texts[name])
		}
	}
	return b.String()
}

// appendEmbeddedImageText reads the pictures inside an Office file with the
// page reader (ONNX OCR or the VLM) and puts their text where each picture
// stands in md (see placeImageTexts); a picture without a marker gets an
// extra section. Without a reader, or when nothing is found, md is returned
// without its image markers. md is already charged to the conversion budget;
// the text read from the pictures draws on the same one. When the remote
// inference server is down the error is returned: no partial document.
func (e *EIFDoclingEngine) appendEmbeddedImageText(ctx context.Context, md, zipPath, mediaDir string) (string, error) {
	if !e.canReadScanned() {
		return placeImageTexts(md, nil, nil), nil
	}
	_, ob := budgetFrom(ctx)
	texts := map[string]string{}
	var order []string
	var stageErr error // a picture could not be read: no partial document
	var budgetErr error
	err := forEachEmbeddedImage(zipPath, mediaDir, func(im embeddedImage) bool {
		if ctx.Err() != nil {
			return false
		}
		tmp, cleanup, err := writeTempPNG(im.Img)
		if err != nil {
			// The picture cannot be written for the reader (a full disk): the
			// service failed, and the file must not succeed without its text.
			stageErr = fmt.Errorf("%w: writing the embedded image %s of %s for OCR: %v", ErrInternal, im.Name, filepath.Base(zipPath), err)
			return false
		}
		text, err := e.convertPage(ctx, tmp)
		cleanup()
		if err != nil {
			// A picture that needed OCR and could not be read: the file fails
			// (503 for an outage, 422 otherwise) instead of losing its text.
			stageErr = pageFailure(err, "OCR failed on the embedded image "+im.Name+" of "+filepath.Base(zipPath))
			return false
		}
		text = strings.TrimSpace(text)
		if err != nil || text == "" {
			return true
		}
		if budgetErr = chargeText(ob, text); budgetErr != nil {
			return false
		}
		texts[im.Name] = text
		order = append(order, im.Name)
		return true
	})
	if stageErr != nil {
		return "", stageErr
	}
	if budgetErr != nil {
		return "", budgetErr
	}
	if err != nil {
		log.Printf("[docling-eif] %s: embedded images: %v", filepath.Base(zipPath), err)
	}
	if len(order) > 0 {
		log.Printf("[docling-eif] %s: read text from %d embedded image(s)", filepath.Base(zipPath), len(order))
	}
	return placeImageTexts(md, texts, order), nil
}
