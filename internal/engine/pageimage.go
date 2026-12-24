package engine

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"image"
	"io"
	"math"
	"os"
	"path/filepath"

	"github.com/tevfik/gleann-plugin-docs/internal/indra"
)

// maxTIFFPages bounds the walk over the pages of a TIFF file.
const maxTIFFPages = 10000

// tiffDirectory returns the one-value SHORT and LONG tags of the directory at off
// and the offset of the next directory (0: none).
func tiffDirectory(r io.ReaderAt, bo binary.ByteOrder, off int64) (tags map[uint16]uint32, next int64, err error) {
	var n [2]byte
	if _, err := r.ReadAt(n[:], off); err != nil {
		return nil, 0, err
	}
	buf := make([]byte, int(bo.Uint16(n[:]))*12+4)
	if _, err := r.ReadAt(buf, off+2); err != nil {
		return nil, 0, err
	}
	tags = map[uint16]uint32{}
	for ; len(buf) > 4; buf = buf[12:] {
		switch bo.Uint16(buf[2:]) {
		case 3:
			tags[bo.Uint16(buf)] = uint32(bo.Uint16(buf[8:]))
		case 4:
			tags[bo.Uint16(buf)] = bo.Uint32(buf[8:])
		}
	}
	return tags, int64(bo.Uint32(buf)), nil
}

func readTIFFHeader(r io.ReaderAt) (bo binary.ByteOrder, first int64, ok bool) {
	var h [8]byte
	if _, err := r.ReadAt(h[:], 0); err != nil {
		return nil, 0, false
	}
	switch string(h[:4]) {
	case "II*\x00":
		bo = binary.LittleEndian
	case "MM\x00*":
		bo = binary.BigEndian
	default:
		return nil, 0, false
	}
	return bo, int64(bo.Uint32(h[4:])), true
}

// tiffPages returns the directory offsets of the pages of a TIFF file, without
// the reduced copies (previews) some programs store next to them. The decoder
// reads only the first directory.
func tiffPages(r io.ReaderAt) (bo binary.ByteOrder, pages []int64) {
	bo, off, ok := readTIFFHeader(r)
	if !ok {
		return nil, nil
	}
	seen := map[int64]bool{}
	for off != 0 && !seen[off] && len(seen) < maxTIFFPages {
		seen[off] = true
		tags, next, err := tiffDirectory(r, bo, off)
		if err != nil {
			break
		}
		if tags[254]&1 == 0 {
			pages = append(pages, off)
		}
		off = next
	}
	return bo, pages
}

// tiffPage is a TIFF file whose header points at another page.
type tiffPage struct {
	io.ReaderAt
	head [8]byte
}

func newTIFFPage(r io.ReaderAt, bo binary.ByteOrder, off int64) (*tiffPage, error) {
	p := &tiffPage{ReaderAt: r}
	if _, err := r.ReadAt(p.head[:], 0); err != nil {
		return nil, err
	}
	bo.PutUint32(p.head[4:], uint32(off))
	return p, nil
}

func (p *tiffPage) ReadAt(b []byte, off int64) (int, error) {
	n, err := p.ReaderAt.ReadAt(b, off)
	if off < int64(len(p.head)) {
		copy(b[:n], p.head[off:])
	}
	return n, err
}

// eachTIFFPage decodes the pages of a TIFF file one by one.
func eachTIFFPage(path string, fn func(i, pages int, img image.Image) error) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return err
	}
	bo, pages := tiffPages(f)
	if len(pages) < 2 {
		img, err := decodeImage(path)
		if err != nil {
			return err
		}
		return fn(0, 1, img)
	}
	for i, off := range pages {
		p, err := newTIFFPage(f, bo, off)
		if err != nil {
			return err
		}
		img, err := decodeImageFrom(io.NewSectionReader(p, 0, fi.Size()))
		if err != nil {
			return fmt.Errorf("decoding page %d of %s: %w", i+1, filepath.Base(path), err)
		}
		if err := fn(i, len(pages), img); err != nil {
			return err
		}
	}
	return nil
}

// imageOrientation returns the EXIF orientation (1..8) of a JPEG or TIFF file, 1
// when it has none. Cameras and phones store the picture as the sensor saw it
// and note here how it was held.
func imageOrientation(r io.ReaderAt) int {
	src := r
	var h [4]byte
	if _, err := r.ReadAt(h[:], 0); err != nil {
		return 1
	}
	if h[0] == 0xFF && h[1] == 0xD8 {
		src = nil
		for off := int64(2); off < 1<<20; { // the EXIF block is among the first segments
			if _, err := r.ReadAt(h[:], off); err != nil || h[0] != 0xFF || h[1] == 0xDA {
				return 1
			}
			size := int64(binary.BigEndian.Uint16(h[2:]))
			if h[1] == 0xE1 && size > 8 {
				seg := make([]byte, size-2)
				if _, err := r.ReadAt(seg, off+4); err != nil {
					return 1
				}
				if tiff, ok := bytes.CutPrefix(seg, []byte("Exif\x00\x00")); ok {
					src = bytes.NewReader(tiff)
					break
				}
			}
			off += 2 + size
		}
		if src == nil {
			return 1
		}
	}
	bo, off, ok := readTIFFHeader(src)
	if !ok {
		return 1
	}
	tags, _, err := tiffDirectory(src, bo, off)
	if o := tags[274]; err == nil && o >= 1 && o <= 8 {
		return int(o)
	}
	return 1
}

// levelTilt is the smallest tilt, in degrees, that is corrected before the
// layout + PP-OCR parser reads a page. Its line boxes are not turned: at 1
// degree it still reads well, at 2 it loses letters, at 4 whole lines.
const levelTilt = 0.7

// levelPage turns a tilted scan so that its lines are level. The Indra parser
// does this itself.
func levelPage(img image.Image) image.Image {
	g := indra.FromImage(img)
	a := indra.EstimateSkew(g)
	if math.Abs(a) < levelTilt {
		return img
	}
	g = indra.RotatePage(g, a)
	return &image.Gray{Pix: g.Pix, Stride: g.W, Rect: image.Rect(0, 0, g.W, g.H)}
}
