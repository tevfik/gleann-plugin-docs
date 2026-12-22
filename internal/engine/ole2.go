package engine

import (
	"encoding/binary"
	"fmt"
	"io"
	"unicode/utf16"
)

// Reader for the OLE2 compound file container of legacy Office documents.
//
// The file is untrusted. Every sector number is checked against the file and no
// chain (FAT, DIFAT, stream) may visit more sectors than the file has, so a
// damaged or hostile file ends in ErrCorruptInput after work and memory
// proportional to its size.

const (
	oleFreeSect   = 0xFFFFFFFF
	oleEndOfChain = 0xFFFFFFFE
	oleHeaderFAT  = 109 // FAT sector numbers held by the header
	oleDirEntry   = 128
	oleMiniSector = 64

	oleTypeStream = 2
	oleTypeRoot   = 5
)

var oleMagic = [8]byte{0xD0, 0xCF, 0x11, 0xE0, 0xA1, 0xB1, 0x1A, 0xE1}

type oleEntry struct {
	name  string
	kind  byte
	start uint32
	size  uint64
}

type oleFile struct {
	r          io.ReaderAt
	size       int64
	sectorSize int64
	sectors    int64 // sectors in the file; the last may be cut short
	fat        []uint32
	miniFAT    []uint32
	miniCutoff uint64
	entries    []oleEntry
}

func oleCorrupt(format string, args ...any) error {
	return fmt.Errorf("%w: OLE2 container: %s", ErrCorruptInput, fmt.Sprintf(format, args...))
}

// openOLE reads the header, the allocation tables and the directory. A file
// without the OLE2 signature is an untyped error (it is some other format); a
// container that contradicts itself is ErrCorruptInput.
func openOLE(r io.ReaderAt, size int64) (*oleFile, error) {
	h := make([]byte, 512)
	if _, err := r.ReadAt(h, 0); err != nil || [8]byte(h[:8]) != oleMagic {
		return nil, fmt.Errorf("not an OLE2 file")
	}
	u32 := func(off int) uint32 { return binary.LittleEndian.Uint32(h[off:]) }
	shift := binary.LittleEndian.Uint16(h[30:])
	if shift != 9 && shift != 12 {
		return nil, oleCorrupt("sector size 2^%d", shift)
	}
	o := &oleFile{r: r, size: size, sectorSize: 1 << shift, miniCutoff: uint64(u32(56))}
	o.sectors = (size - 1) / o.sectorSize // the header takes the first sector's place

	// Sector numbers of the FAT: from the header, then from the DIFAT chain.
	var fatSectors []uint32
	addFAT := func(raw []byte) error {
		for i := 0; i+4 <= len(raw); i += 4 {
			sid := binary.LittleEndian.Uint32(raw[i:])
			if sid == oleFreeSect || sid == oleEndOfChain {
				continue
			}
			if int64(len(fatSectors)) >= o.sectors {
				return oleCorrupt("more FAT sectors than the file has sectors")
			}
			fatSectors = append(fatSectors, sid)
		}
		return nil
	}
	if err := addFAT(h[76 : 76+4*oleHeaderFAT]); err != nil {
		return nil, err
	}
	steps := int64(0)
	for sid := u32(68); sid != oleEndOfChain && sid != oleFreeSect; steps++ {
		if steps >= o.sectors {
			return nil, oleCorrupt("the DIFAT chain is a loop")
		}
		b, err := o.sector(sid)
		if err != nil {
			return nil, err
		}
		if err := addFAT(b[:len(b)-4]); err != nil {
			return nil, err
		}
		sid = binary.LittleEndian.Uint32(b[len(b)-4:])
	}
	for _, sid := range fatSectors {
		// Entries past the last sector of the file are never used.
		if int64(len(o.fat)) >= o.sectors {
			break
		}
		b, err := o.sector(sid)
		if err != nil {
			return nil, err
		}
		o.fat = appendUint32s(o.fat, b)
	}

	mini, err := o.chain(u32(60), -1)
	if err != nil {
		return nil, err
	}
	o.miniFAT = appendUint32s(nil, mini)
	dir, err := o.chain(u32(48), -1)
	if err != nil {
		return nil, err
	}
	for ; len(dir) >= oleDirEntry; dir = dir[oleDirEntry:] {
		e := oleEntry{kind: dir[66], start: binary.LittleEndian.Uint32(dir[116:]), size: binary.LittleEndian.Uint64(dir[120:])}
		if shift == 9 {
			e.size &= 0xFFFFFFFF // version 3 files may leave garbage in the high half
		}
		n := min(int(binary.LittleEndian.Uint16(dir[64:])), 64)
		name := make([]uint16, 0, 32)
		for i := 0; i+2 < n; i += 2 { // without the terminating zero
			name = append(name, binary.LittleEndian.Uint16(dir[i:]))
		}
		e.name = string(utf16.Decode(name))
		o.entries = append(o.entries, e)
	}
	return o, nil
}

func appendUint32s(dst []uint32, b []byte) []uint32 {
	for ; len(b) >= 4; b = b[4:] {
		dst = append(dst, binary.LittleEndian.Uint32(b))
	}
	return dst
}

// sector reads one sector; the part of the last one that a file cut short lacks
// is zero.
func (o *oleFile) sector(sid uint32) ([]byte, error) {
	if int64(sid) >= o.sectors {
		return nil, oleCorrupt("sector %d is outside the file", sid)
	}
	b := make([]byte, o.sectorSize)
	if _, err := o.r.ReadAt(b, (int64(sid)+1)*o.sectorSize); err != nil && err != io.EOF {
		return nil, err
	}
	return b, nil
}

// chain reads the sectors linked from start, at most limit bytes (-1: all).
func (o *oleFile) chain(start uint32, limit int64) ([]byte, error) {
	var out []byte
	seen := make([]bool, o.sectors)
	for sid := start; sid != oleEndOfChain && sid != oleFreeSect; {
		if limit >= 0 && int64(len(out)) >= limit {
			break
		}
		b, err := o.sector(sid)
		if err != nil {
			return nil, err
		}
		if seen[sid] {
			return nil, oleCorrupt("a sector chain is a loop")
		}
		seen[sid] = true
		out = append(out, b...)
		if int64(sid) >= int64(len(o.fat)) {
			return nil, oleCorrupt("sector %d is not in the allocation table", sid)
		}
		sid = o.fat[sid]
	}
	if limit >= 0 && int64(len(out)) > limit {
		out = out[:limit]
	}
	return out, nil
}

// find returns the first stream with one of the names, in order of preference.
func (o *oleFile) find(names ...string) *oleEntry {
	for _, n := range names {
		for i := range o.entries {
			if e := &o.entries[i]; e.kind == oleTypeStream && e.name == n {
				return e
			}
		}
	}
	return nil
}

// stream returns the content of a stream. One that ends before its declared
// size is corrupt.
func (o *oleFile) stream(e *oleEntry) ([]byte, error) {
	if e.size > uint64(o.size) {
		return nil, oleCorrupt("stream %q is larger than the file", e.name)
	}
	size := int64(e.size)
	var out []byte
	if e.size >= o.miniCutoff {
		var err error
		if out, err = o.chain(e.start, size); err != nil {
			return nil, err
		}
	} else {
		var err error
		if out, err = o.miniStream(e.start, size); err != nil {
			return nil, err
		}
	}
	if int64(len(out)) < size {
		return nil, oleCorrupt("stream %q ends after %d of %d bytes", e.name, len(out), size)
	}
	return out, nil
}

// miniStream reads a small stream from the container that the root entry holds.
func (o *oleFile) miniStream(start uint32, size int64) ([]byte, error) {
	var root *oleEntry
	for i := range o.entries {
		if o.entries[i].kind == oleTypeRoot {
			root = &o.entries[i]
			break
		}
	}
	if root == nil {
		return nil, oleCorrupt("no root entry")
	}
	mini, err := o.chain(root.start, -1)
	if err != nil {
		return nil, err
	}
	var out []byte
	steps := 0
	for sid := start; sid != oleEndOfChain && sid != oleFreeSect && int64(len(out)) < size; steps++ {
		off := int64(sid) * oleMiniSector
		if steps >= len(o.miniFAT) || int64(sid) >= int64(len(o.miniFAT)) || off+oleMiniSector > int64(len(mini)) {
			return nil, oleCorrupt("a small-stream chain is a loop or leaves its container")
		}
		out = append(out, mini[off:off+oleMiniSector]...)
		sid = o.miniFAT[sid]
	}
	return out[:min(int64(len(out)), size)], nil
}
