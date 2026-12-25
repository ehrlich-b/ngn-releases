/*
Copyright (c) 2013-2018 Ronald de Man
Copyright (c) 2015 basil00
Modifications Copyright (c) 2016-2024 by Jon Dart

Permission is hereby granted, free of charge, to any person obtaining a copy
of this software and associated documentation files (the "Software"), to deal
in the Software without restriction, including without limitation the rights
to use, copy, modify, merge, publish, distribute, sublicense, and/or sell
copies of the Software, and to permit persons to whom the Software is
furnished to do so, subject to the following conditions:

The above copyright notice and this permission notice shall be included in all
copies or substantial portions of the Software.

THE SOFTWARE IS PROVIDED "AS IS", WITHOUT WARRANTY OF ANY KIND, EXPRESS OR
IMPLIED, INCLUDING BUT NOT LIMITED TO THE WARRANTIES OF MERCHANTABILITY,
FITNESS FOR A PARTICULAR PURPOSE AND NONINFRINGEMENT. IN NO EVENT SHALL THE
AUTHORS OR COPYRIGHT HOLDERS BE LIABLE FOR ANY CLAIM, DAMAGES OR OTHER
LIABILITY, WHETHER IN AN ACTION OF CONTRACT, TORT OR OTHERWISE, ARISING FROM,
OUT OF OR IN CONNECTION WITH THE SOFTWARE OR THE USE OR OTHER DEALINGS IN THE
SOFTWARE.
*/

package syzygy

import (
	"encoding/binary"
	"math/bits"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

type materialKey [16]uint8

func (k materialKey) flip() (other materialKey) {
	copy(other[:8], k[8:])
	copy(other[8:], k[:8])
	return other
}

func materialFromName(name string) (materialKey, int, bool) {
	var key materialKey
	white, black, ok := strings.Cut(name, "v")
	if !ok || len(name) < 4 || len(name) > maxPieces+1 || !strings.HasPrefix(white, "K") || !strings.HasPrefix(black, "K") {
		return key, 0, false
	}
	for side, pieces := range [...]string{white, black} {
		for i := 0; i < len(pieces); i++ {
			kind := strings.IndexByte(" PNBRQK", pieces[i])
			if kind <= 0 || (kind == King && i != 0) {
				return key, 0, false
			}
			key[8*side+kind]++
		}
	}
	return key, len(name) - 1, true
}

type tableFile struct {
	path  string
	once  sync.Once
	table *table
}

type entry struct {
	key       materialKey
	count     int
	kingsOnly bool
	pawns     [2]int
	wdl, dtz  tableFile
}

// Tables holds an index of the available material signatures. Files are
// opened lazily, and initialized tables can be shared by search workers.
type Tables struct {
	entries map[materialKey]*entry
	largest int
}

// Open scans the platform's path list. The first directory with a valid WDL
// or DTZ file for a signature supplies that file.
func Open(path string) *Tables {
	t := &Tables{entries: make(map[materialKey]*entry)}
	for _, dir := range filepath.SplitList(path) {
		if dir == "" {
			continue
		}
		files, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, f := range files {
			name := f.Name()
			ext := filepath.Ext(name)
			if (ext != ".rtbw" && ext != ".rtbz") || f.IsDir() {
				continue
			}
			key, count, ok := materialFromName(strings.TrimSuffix(name, ext))
			if !ok {
				continue
			}
			info, err := os.Stat(filepath.Join(dir, name))
			if err != nil || !info.Mode().IsRegular() || info.Size()%64 != 16 {
				continue
			}
			e := t.entries[key]
			if e == nil {
				e = &entry{key: key, count: count}
				e.pawns = [2]int{int(key[Pawn]), int(key[Pawn+8])}
				if e.pawns[1] != 0 && (e.pawns[0] == 0 || e.pawns[1] < e.pawns[0]) {
					e.pawns[0], e.pawns[1] = e.pawns[1], e.pawns[0]
				}
				singletons := 0
				for _, n := range key {
					if n == 1 {
						singletons++
					}
				}
				e.kingsOnly = singletons == 2
				t.entries[key] = e
				t.entries[key.flip()] = e
			}
			if ext == ".rtbw" && e.wdl.path == "" {
				e.wdl.path = filepath.Join(dir, name)
				t.largest = max(t.largest, e.count)
			}
			if ext == ".rtbz" && e.dtz.path == "" && key == e.key {
				e.dtz.path = filepath.Join(dir, name)
			}
		}
	}
	return t
}

// Largest returns the largest WDL material count on the configured path.
func (t *Tables) Largest() int {
	if t == nil {
		return 0
	}
	return t.largest
}

// Close releases opened files. Call after the last concurrent probe.
func (t *Tables) Close() {
	if t == nil {
		return
	}
	for key, e := range t.entries {
		if key != e.key {
			continue
		}
		for _, f := range [...]*tableFile{&e.wdl, &e.dtz} {
			if f.table != nil {
				f.table.file.Close()
			}
		}
	}
}

type distances struct {
	start int64
	count int
}

type pairs struct {
	flags                               byte
	blockBits, indexBits, minLen        int
	constant                            int
	offsets                             []int
	bases                               []uint64
	symbols                             []uint16 // left child or leaf value
	right                               []uint16
	lengths                             []int // number of literals expanded by each symbol
	indexSize, sizeSize, dataSize       int64
	indexOffset, sizeOffset, dataOffset int64
	distance                            [4]distances
}

type table struct {
	file  *os.File
	size  int64
	enc   [4][2]encoding
	split bool
}

type headerReader struct {
	table *table
	at    int64
	ok    bool
}

func (t *table) read(dst []byte, offset int64) bool {
	if offset < 0 || offset > t.size-int64(len(dst)) {
		return false
	}
	_, err := t.file.ReadAt(dst, offset)
	return err == nil
}

func (r *headerReader) read(n int) []byte {
	b := make([]byte, n)
	r.ok = r.ok && r.table.read(b, r.at)
	r.at += int64(n)
	return b
}

func (r *headerReader) align(alignment int64) {
	r.at = (r.at + alignment - 1) &^ (alignment - 1)
}

func (r *headerReader) readPairs(p *pairs, count int64, dtz bool) bool {
	prefix := r.read(2)
	p.flags = prefix[0]
	if p.flags&128 != 0 {
		if !dtz {
			p.constant = int(prefix[1])
		}
		return r.ok
	}
	h := r.read(8)
	p.blockBits, p.indexBits, p.minLen = int(prefix[1]), int(h[0]), int(h[7])
	maxLen := int(h[6])
	if !r.ok || p.blockBits < 3 || p.blockBits > 16 || p.indexBits < 1 || p.indexBits > 62 ||
		p.minLen < 1 || maxLen < p.minLen || maxLen > 63 {
		return false
	}
	blocks := int64(binary.LittleEndian.Uint32(h[2:6]))
	span := maxLen - p.minLen + 1
	data := r.read(2*span + 2)
	nSymbols := int(binary.LittleEndian.Uint16(data[2*span:]))
	if !r.ok || nSymbols == 0 || nSymbols >= 4096 || blocks == 0 {
		return false
	}
	stride := int64(1) << p.indexBits
	p.indexSize = ((count-1)/stride + 1) * 6
	p.sizeSize = (blocks + int64(h[1])) * 2
	p.dataSize = blocks << p.blockBits
	p.offsets = make([]int, span)
	p.bases = make([]uint64, span)
	for i := range p.offsets {
		p.offsets[i] = int(binary.LittleEndian.Uint16(data[2*i:]))
	}
	for i := span - 2; i >= 0; i-- {
		base := int64(p.bases[i+1]) + int64(p.offsets[i]-p.offsets[i+1])
		if base < 0 {
			return false
		}
		p.bases[i] = uint64(base / 2)
	}
	for i := range p.bases {
		p.bases[i] <<= 64 - (p.minLen + i)
	}
	patterns := r.read(3*nSymbols + nSymbols%2)
	p.symbols = make([]uint16, nSymbols)
	p.right = make([]uint16, nSymbols)
	p.lengths = make([]int, nSymbols)
	for i := range p.symbols {
		b := patterns[3*i:]
		p.symbols[i] = uint16(b[1]&15)<<8 | uint16(b[0])
		p.right[i] = uint16(b[2])<<4 | uint16(b[1]>>4)
	}
	for i := range p.symbols {
		if p.expandLength(int(i)) < 1 {
			return false
		}
	}
	return r.ok
}

func (p *pairs) expandLength(symbol int) int {
	if symbol >= len(p.symbols) {
		return -1
	}
	if n := p.lengths[symbol]; n != 0 {
		return n
	}
	p.lengths[symbol] = -1 // Detect a cycle in malformed data.
	n := 1
	if p.right[symbol] != 4095 {
		left, right := p.expandLength(int(p.symbols[symbol])), p.expandLength(int(p.right[symbol]))
		if left < 1 || right < 1 || left+right > 256 {
			return -1
		}
		n = left + right
	}
	p.lengths[symbol] = n
	return n
}

func loadTable(path string, e *entry, dtz bool) *table {
	file, err := os.Open(path)
	if err != nil {
		return nil
	}
	info, err := file.Stat()
	if err != nil {
		file.Close()
		return nil
	}
	t := &table{file: file, size: info.Size()}
	if !t.readHeader(e, dtz) {
		file.Close()
		return nil
	}
	return t
}

func (t *table) readHeader(e *entry, dtz bool) bool {
	r := headerReader{table: t, ok: true}
	head := r.read(5)
	magic := uint32(0x5d23e871)
	if dtz {
		magic = 0xa50c66d7
	}
	if !r.ok || binary.LittleEndian.Uint32(head) != magic {
		return false
	}
	t.split = !dtz && head[4]&1 != 0
	sides, files, width := 1, 1, e.count+1
	if t.split {
		sides = 2
	}
	if e.pawns[0] != 0 {
		files = 4
	}
	if e.pawns[1] != 0 {
		width++
	}
	for file := 0; file < files; file++ {
		header := r.read(width)
		for side := 0; side < sides; side++ {
			enc, ok := e.encoding(header, side*4, file)
			if !ok {
				return false
			}
			t.enc[file][side] = enc
		}
	}
	r.align(2)
	for file := 0; file < files; file++ {
		for side := 0; side < sides; side++ {
			enc := &t.enc[file][side]
			if !r.readPairs(&enc.pairs, enc.count, dtz) {
				return false
			}
		}
	}
	if dtz {
		for file := 0; file < files; file++ {
			p := &t.enc[file][0].pairs
			if p.flags&2 == 0 {
				continue
			}
			width := 1
			if p.flags&16 != 0 {
				width = 2
				r.align(2)
			}
			for i := range p.distance {
				b := r.read(width)
				n := int(b[0])
				if width == 2 {
					n = int(binary.LittleEndian.Uint16(b))
				}
				p.distance[i] = distances{r.at, n}
				r.at += int64(n * width)
			}
		}
		r.align(2)
	}
	for file := 0; file < files; file++ {
		for side := 0; side < sides; side++ {
			p := &t.enc[file][side].pairs
			p.indexOffset = r.at
			r.at += p.indexSize
		}
	}
	for file := 0; file < files; file++ {
		for side := 0; side < sides; side++ {
			p := &t.enc[file][side].pairs
			p.sizeOffset = r.at
			r.at += p.sizeSize
		}
	}
	if !r.ok || r.at > t.size {
		return false
	}
	for file := 0; file < files; file++ {
		for side := 0; side < sides; side++ {
			p := &t.enc[file][side].pairs
			if p.dataSize == 0 {
				continue
			}
			r.align(64)
			p.dataOffset = r.at
			r.at += p.dataSize
		}
	}
	return r.ok && r.at <= t.size
}

func (t *table) sizeAt(p *pairs, block int64) (int, bool) {
	var b [2]byte
	ok := block >= 0 && block < p.sizeSize/2 && t.read(b[:], p.sizeOffset+2*block)
	return int(binary.LittleEndian.Uint16(b[:])), ok
}

// literal decodes the Huffman-coded pair block containing index.
func (t *table) literal(enc *encoding, index int64) (int, bool) {
	p := &enc.pairs
	if index < 0 || index >= enc.count {
		return 0, false
	}
	if p.indexBits == 0 {
		return p.constant, true
	}
	var entry [6]byte
	if !t.read(entry[:], p.indexOffset+6*(index>>p.indexBits)) {
		return 0, false
	}
	block := int64(binary.LittleEndian.Uint32(entry[:4]))
	mask := uint64(1)<<p.indexBits - 1
	literal := int(int64(uint64(index)&mask)-(int64(1)<<(p.indexBits-1))) + int(binary.LittleEndian.Uint16(entry[4:]))
	for {
		size, ok := t.sizeAt(p, block)
		if !ok {
			return 0, false
		}
		if literal > size {
			literal -= size + 1
			block++
		} else if literal < 0 {
			block--
			prev, ok := t.sizeAt(p, block)
			if !ok {
				return 0, false
			}
			literal += prev + 1
		} else {
			break
		}
	}
	if block >= p.dataSize>>p.blockBits {
		return 0, false
	}
	length := 1 << p.blockBits
	var small [1024 + 8]byte
	buf := small[:]
	if length+8 > len(buf) {
		buf = make([]byte, length+8)
	}
	if !t.read(buf[:length], p.dataOffset+(block<<p.blockBits)) {
		return 0, false
	}
	var symbol int
	for bitIndex := 0; ; {
		if bitIndex >= length*8 {
			return 0, false
		}
		at, shift := bitIndex/8, bitIndex%8
		code := binary.BigEndian.Uint64(buf[at:])<<shift | uint64(buf[at+8])>>uint(8-shift)
		i := 0
		for code < p.bases[i] {
			i++
		}
		n := p.minLen + i
		symbol = p.offsets[i] + int((code-p.bases[i])>>(64-n))
		if symbol < 0 || symbol >= len(p.symbols) || bitIndex+n > length*8 {
			return 0, false
		}
		if literal < p.lengths[symbol] {
			break
		}
		literal -= p.lengths[symbol]
		bitIndex += n
	}
	for p.right[symbol] != 4095 {
		left := int(p.symbols[symbol])
		if literal < p.lengths[left] {
			symbol = left
		} else {
			literal -= p.lengths[left]
			symbol = int(p.right[symbol])
		}
	}
	return int(p.symbols[symbol]), true
}

func fillSquares(p *Position, code, flip, mirror int, dst []int) int {
	n := 0
	for bb := p.Pieces[code^flip]; bb != 0; {
		dst[n] = takeSquare(&bb) ^ mirror
		n++
	}
	return n
}

func (t *Tables) probeTable(p *Position, wdl int, dtz bool) (int, int) {
	var key materialKey
	for i, bb := range p.Pieces {
		key[i] = uint8(bits.OnesCount64(bb))
	}
	if !dtz && key == (materialKey{King: 1, King + 8: 1}) {
		return 0, 1
	}
	e := t.entries[key]
	if e == nil || e.wdl.path == "" {
		return 0, 0
	}
	f := &e.wdl
	if dtz {
		f = &e.dtz
	}
	if f.path == "" {
		return 0, 0
	}
	f.once.Do(func() { f.table = loadTable(f.path, e, dtz) })
	tb := f.table
	if tb == nil {
		return 0, 0
	}
	symmetric := e.key == e.key.flip()
	reversed := key != e.key
	second := p.BlackToMove != reversed
	if symmetric {
		reversed, second = p.BlackToMove, false
	}
	var squares [maxPieces]int
	flip, mirror, file, n := 0, 0, 0, 0
	if reversed {
		flip = 8
	}
	if e.pawns[0] != 0 {
		if reversed {
			mirror = 56
		}
		n = fillSquares(p, tb.enc[0][0].pieces[0], flip, mirror, squares[:])
		file = e.leadingPawn(squares[:n])
	}
	side := 0
	if second && tb.split {
		side = 1
	}
	enc := &tb.enc[file][side]
	flags := enc.pairs.flags
	if dtz && !symmetric && (flags&1 != 0) != second {
		return 0, -1
	}
	for n < e.count {
		count := fillSquares(p, enc.pieces[n], flip, mirror, squares[n:])
		if count == 0 {
			return 0, 0
		}
		n += count
	}
	value, ok := tb.literal(enc, e.index(squares[:e.count], enc))
	if !ok {
		return 0, 0
	}
	if !dtz {
		if value > 4 {
			return 0, 0
		}
		return value - 2, 1
	}
	if flags&2 != 0 {
		m := enc.pairs.distance[wdlToMap[wdl+2]]
		width := 1
		if flags&16 != 0 {
			width = 2
		}
		var b [2]byte
		if value >= m.count || !tb.read(b[:width], m.start+int64(width*value)) {
			return 0, 0
		}
		value = int(binary.LittleEndian.Uint16(b[:]))
	}
	if flags&paFlags[wdl+2] == 0 || wdl&1 != 0 {
		value *= 2
	}
	return value, 1
}
