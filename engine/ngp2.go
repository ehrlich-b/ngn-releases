package engine

import (
	"encoding/binary"
	"fmt"
	"hash/crc32"
	"io"
	"math"
	"slices"
)

const (
	ngp2Magic          = "NGP2"
	ngp2Version        = 2
	ngp2PP3WideVersion = 3
	ngp2T50416Version  = 4
	ngp2HeaderSize     = 96
	ngp2MaxKingBuckets = 32
	ngp2Affine         = 1
	ngp2Stack          = 2
	ngp2Buckets        = 8 // Material buckets for both the head and PSQT.
	ngp2L1             = 16
	ngp2L2             = 32
	ngp2SkipShift      = 12
	ngp2SquareShift    = 19
	ngp2DualMax        = (pairedHiddenClip << pairedHiddenShift) * (pairedHiddenClip << pairedHiddenShift) >> ngp2SquareShift
)

type ngp2Head struct {
	affine       []int16
	l1Weight     []int8 // [H/4][16][4], shared by the scalar and SIMD kernels.
	l1Bias       [ngp2L1]int32
	l2Weight     [ngp2L2 * ngp2L2]int8 // [8][32][4].
	l2Bias       [ngp2L2]int32
	outputWeight [ngp2L2]int8
	outputBias   int32
	skipWeight   int32
}

type ngp2Network struct {
	fileThreats   *pp3wideThreatWeights
	proof         *ngp2ThreatProof
	compactMargin int32
	heads         [ngp2Buckets]ngp2Head
	psqt          [][ngp2Buckets]int32
	pp3wide       []int16
}

// ngp2EvalState is the unweighted positional score in cp and the linear L1
// activations of a stack head. Affine heads have no L1, and kind 0 means non-NGP2.
type ngp2EvalState struct {
	positional int32
	l1         [ngp2L1 - 1]byte
	kind       uint8
}

// Recognize a damaged NGP2 magic if the rest of its header is intact.
func ngp2HeaderWithoutMagic(header []byte) bool {
	if len(header) < 32 {
		return false
	}
	le := binary.LittleEndian
	width, kings := le.Uint32(header[8:]), le.Uint32(header[12:])
	kind, psqt, flags := le.Uint32(header[16:]), le.Uint32(header[20:]), le.Uint32(header[24:])
	version := le.Uint32(header[4:])
	return (version >= ngp2Version && version <= ngp2T50416Version) && width >= 64 && width <= ngnn1MaxHidden && width%64 == 0 &&
		kings >= 1 && kings <= ngp2MaxKingBuckets && (psqt == 0 || psqt == ngp2Buckets) &&
		((kind == ngp2Affine && flags == 0) || (kind == ngp2Stack && flags == 7)) &&
		le.Uint32(header[28:]) == 0
}

func ngp2UpdatePSQT(acc, row *[ngp2Buckets]int32, sign int32) {
	for b, w := range row {
		acc[b] += sign * w
	}
}

var ngp2ZeroPSQT [ngp2Buckets]int32

// ngp2MovePSQTGo is a move's whole change. Missing second rows are zero.
func ngp2MovePSQTGo(dst, src, remove0, remove1, add0, add1 *[ngp2Buckets]int32) {
	for b := range dst {
		dst[b] = src[b] - remove0[b] - remove1[b] + add0[b] + add1[b]
	}
}

func readNGP2(r io.Reader, prefix []byte) (*NGNN1Network, error) {
	var header [ngp2HeaderSize]byte
	copy(header[:], prefix)
	if _, err := io.ReadFull(r, header[len(prefix):]); err != nil {
		return nil, fmt.Errorf("NGP2 header: %w", err)
	}
	le := binary.LittleEndian
	version := le.Uint32(header[4:])
	if string(header[:4]) != ngp2Magic || (version < ngp2Version || version > ngp2T50416Version) {
		return nil, fmt.Errorf("NGP2: unsupported magic or version")
	}
	width, kings := int(le.Uint32(header[8:])), int(le.Uint32(header[12:]))
	kind, psqt, flags := le.Uint32(header[16:]), int(le.Uint32(header[20:])), le.Uint32(header[24:])
	if width < 64 || width > ngnn1MaxHidden || width%64 != 0 {
		return nil, fmt.Errorf("NGP2: invalid hidden width %d", width)
	}
	if kings < 1 || kings > ngp2MaxKingBuckets {
		return nil, fmt.Errorf("NGP2: invalid king bucket count %d", kings)
	}
	// The reference permits unused buckets but every map entry must be in range.
	for _, bucket := range header[32:] {
		if int(bucket) >= kings {
			return nil, fmt.Errorf("NGP2: invalid king bucket map")
		}
	}
	if (psqt != 0 && psqt != ngp2Buckets) || le.Uint32(header[28:]) != 0 {
		return nil, fmt.Errorf("NGP2: invalid PSQT count or reserved field")
	}
	var headSize int
	switch {
	case kind == ngp2Affine && flags == 0:
		headSize = 4 + 2*width
	case kind == ngp2Stack && flags == 7:
		headSize = ngp2L1*(4+width) + ngp2L2*(4+ngp2L2) + 8 + ngp2L2
	default:
		return nil, fmt.Errorf("NGP2: invalid head kind or flags")
	}
	rows := kings * ngnn1Features
	ftWords := (rows + 1) * width
	ppWords := 0
	if version >= ngp2PP3WideVersion {
		ppWords = pp3wideRows * width
	}
	tBytes := 0
	if version == ngp2T50416Version {
		if kings != 16 || kind != ngp2Stack || psqt != ngp2Buckets || !slices.Equal(header[32:], ngp2KB16[:]) {
			return nil, fmt.Errorf("NGP2: v4 requires KB16, stack, PSQT8")
		}
		tBytes = width * pp3wideThreatFeatures
	}
	size := tBytes + 2*(ftWords+ppWords) + rows*psqt*4 + ngp2Buckets*headSize
	if err := checkNetPayloadSize(r, size+4); err != nil {
		return nil, fmt.Errorf("NGP2 weights: %w", err)
	}
	// Limit allocation to the validated layout and detect even one trailing byte.
	payload := make([]byte, size+4)
	_, err := io.ReadFull(r, payload)
	if err != nil {
		return nil, fmt.Errorf("NGP2 weights: %w", err)
	}
	var extra [1]byte
	if _, err := io.ReadFull(r, extra[:]); err == nil {
		return nil, fmt.Errorf("NGP2: trailing data")
	} else if err != io.EOF {
		return nil, fmt.Errorf("NGP2: checking end of file: %w", err)
	}
	crc := crc32.Update(crc32.ChecksumIEEE(header[:]), crc32.IEEETable, payload[:size])
	if crc != le.Uint32(payload[size:]) {
		return nil, fmt.Errorf("NGP2: CRC mismatch")
	}

	transformer := make([]int16, ftWords+ppWords)
	for i := range transformer {
		transformer[i] = int16(le.Uint16(payload[2*i:]))
	}
	n := &NGNN1Network{hidden: width, buckets: ngp2Buckets, kingBuckets: kings,
		bias: transformer[:width:width], weights: transformer[width:ftWords:ftWords], ngp2: new(ngp2Network)}
	copy(n.kingMap[:], header[32:])
	if ppWords != 0 {
		n.ngp2.pp3wide = transformer[ftWords:]
	}
	payload = payload[2*(ftWords+ppWords):]
	if tBytes > 0 {
		table := newZeroThreatWeights(width)
		for i, b := range payload[:tBytes] {
			value := int8(b)
			if value < -126 || value > 126 {
				return nil, fmt.Errorf("NGP2: invalid T50416 row %d lane %d", i/width, i%width)
			}
			table.weights[i] = value
		}
		n.ngp2.fileThreats = table
		payload = payload[tBytes:]
	}
	word := func() int32 {
		value := int32(le.Uint32(payload))
		payload = payload[4:]
		return value
	}
	if psqt != 0 {
		n.ngp2.psqt = make([][ngp2Buckets]int32, rows)
		for i := range n.ngp2.psqt {
			for j := range n.ngp2.psqt[i] {
				n.ngp2.psqt[i][j] = word()
			}
		}
	}
	limit, err := ngp2PSQTBounds(n.ngp2.psqt)
	if err != nil {
		return nil, err
	}
	readBytes := func(dst []int8) {
		for i := range dst {
			dst[i] = int8(payload[i])
		}
		payload = payload[len(dst):]
	}
	for b := range n.ngp2.heads {
		h := &n.ngp2.heads[b]
		if kind == ngp2Affine {
			h.outputBias = word()
			h.affine = make([]int16, width)
			for i := range h.affine {
				h.affine[i] = int16(le.Uint16(payload[2*i:]))
			}
			payload = payload[2*width:]
		} else {
			for i := range h.l1Bias {
				h.l1Bias[i] = word()
			}
			h.l1Weight = make([]int8, ngp2L1*width)
			readBytes(h.l1Weight)
			for i := range h.l2Bias {
				h.l2Bias[i] = word()
			}
			readBytes(h.l2Weight[:])
			h.outputBias, h.skipWeight = word(), word()
			readBytes(h.outputWeight[:])
		}
		if err := h.checkBounds(limit[b]); err != nil {
			return nil, fmt.Errorf("NGP2 head bucket %d: %w", b, err)
		}
	}
	if len(payload) != 4 {
		return nil, fmt.Errorf("NGP2: payload end mismatch")
	}
	if n.ngp2.fileThreats != nil {
		n.ngp2.proof = n.threatProof()
		n.ngp2.compactMargin = int32(n.ngp2.proof.margin)
	} else {
		n.ngp2.compactMargin = n.compactInputMargin()
	}
	n.compactInput = n.ngp2.compactMargin >= 0
	return n, nil
}

// For each output bucket, bound every perspective by the 32 largest
// positive and negative contributions from distinct squares. A square can
// hold any one of 12 piece types. Take extrema across all king buckets.
func ngp2PSQTBounds(weights [][ngp2Buckets]int32) ([ngp2Buckets]int64, error) {
	var limit [ngp2Buckets]int64
	for b := range limit {
		var low, high int64
		for start := 0; start < len(weights); start += ngnn1Features {
			var lows, highs [64]int32
			for piece := 0; piece < 12; piece++ {
				for square := 0; square < 64; square++ {
					w := weights[start+piece*64+square][b]
					lows[square] = min(lows[square], w)
					highs[square] = max(highs[square], w)
				}
			}
			slices.Sort(lows[:])
			slices.Sort(highs[:])
			var bottom, top int64
			for i := 0; i < 32; i++ {
				bottom += int64(lows[i])
				top += int64(highs[i+32])
			}
			low, high = min(low, bottom), max(high, top)
		}
		if low < math.MinInt32 || high > math.MaxInt32 || high-low > math.MaxInt32 {
			return limit, fmt.Errorf("NGP2: int32 PSQT accumulator or difference overflow")
		}
		limit[b] = (high - low) / 2
	}
	return limit, nil
}

type ngp2Bounds struct{ low, high int64 }

func (b *ngp2Bounds) add(weight, maxInput int) {
	x := int64(weight * maxInput)
	b.low += min(0, x)
	b.high += max(0, x)
}

func (b ngp2Bounds) fits() bool {
	return b.low >= math.MinInt32 && b.high <= math.MaxInt32
}

func (h *ngp2Head) checkBounds(psqtLimit int64) error {
	result := ngp2Bounds{int64(h.outputBias), int64(h.outputBias)}
	if h.affine != nil {
		for _, w := range h.affine {
			result.add(int(w), pairedInputMax)
		}
	} else {
		skip, err := ngp2PackedBounds(h.l1Bias[:], h.l1Weight, false)
		if err != nil {
			return fmt.Errorf("L1: %w", err)
		}
		if _, err := ngp2PackedBounds(h.l2Bias[:], h.l2Weight[:], true); err != nil {
			return fmt.Errorf("L2: %w", err)
		}
		a := skip.low * int64(h.skipWeight) >> ngp2SkipShift
		b := skip.high * int64(h.skipWeight) >> ngp2SkipShift
		skip = ngp2Bounds{min(a, b), max(a, b)}
		if !skip.fits() {
			return fmt.Errorf("int32 skip term overflow")
		}
		for _, w := range h.outputWeight {
			result.add(int(w), pairedHiddenClip)
		}
		if !result.fits() {
			return fmt.Errorf("int32 L3 accumulator overflow")
		}
		result.low += skip.low
		result.high += skip.high
		if !result.fits() {
			return fmt.Errorf("int32 positional output overflow")
		}
	}
	result.low -= psqtLimit
	result.high += psqtLimit
	if !result.fits() {
		return fmt.Errorf("int32 final accumulator overflow")
	}
	return nil
}

func ngp2PackedBounds(bias []int32, weights []int8, dual bool) (last ngp2Bounds, err error) {
	for out, value := range bias {
		last = ngp2Bounds{int64(value), int64(value)}
		stride := 4 * len(bias)
		for start := 0; start < len(weights); start += stride {
			for j := 0; j < 4; j++ {
				maxInput := pairedInputMax
				if dual {
					i := start/stride*4 + j
					switch {
					case i == 15 || i == 31:
						maxInput = 0
					case i < 15:
						maxInput = ngp2DualMax
					default:
						maxInput = pairedHiddenClip
					}
				}
				last.add(int(weights[start+out*4+j]), maxInput)
			}
		}
		if !last.fits() {
			return last, fmt.Errorf("int32 accumulator overflow at lane %d", out)
		}
	}
	return last, nil
}

func ngp2EvaluateGo(h *ngp2Head, us, them []int32, psqtDiff int64) int {
	return ngp2RawScore(ngp2PositionalGo(h, us, them, nil), psqtDiff)
}

func ngp2Evaluate(h *ngp2Head, us, them []int32, psqtDiff int64) int {
	return ngp2RawScore(ngp2Positional(h, us, them, nil), psqtDiff)
}

func ngp2RawScore(positional, psqtDiff int64) int {
	return ngp2StaticScore((positional + psqtDiff/2) / pairedScoreDivisor)
}

func ngp2PositionalGo(h *ngp2Head, us, them []int32, l1Out *[ngp2L1 - 1]byte) int64 {
	var input [ngnn1MaxHidden]byte
	half := len(us) / 2
	pairedActivateGo(input[:half], us[:half], us[half:])
	pairedActivateGo(input[half:2*half], them[:half], them[half:])
	return ngp2HeadGo(h, input[:2*half], l1Out)
}

func ngp2PositionalCompactGo(h *ngp2Head, us, them []int16, l1Out *[ngp2L1 - 1]byte) int64 {
	var input [ngnn1MaxHidden]byte
	half := len(us) / 2
	pairedActivateCompactGo(input[:half], us[:half], us[half:])
	pairedActivateCompactGo(input[half:2*half], them[:half], them[half:])
	return ngp2HeadGo(h, input[:2*half], l1Out)
}

func ngp2HeadGo(h *ngp2Head, input []byte, l1Out *[ngp2L1 - 1]byte) int64 {
	if h.affine != nil {
		sum := h.outputBias
		for i, w := range h.affine {
			sum += int32(input[i]) * int32(w)
		}
		return int64(sum)
	}
	l1 := h.l1Bias
	ngp2PackedDot(l1[:], input, h.l1Weight)
	var dual [ngp2L2]byte
	for i, raw := range l1[:ngp2L1-1] {
		v := min(pairedHiddenClip<<pairedHiddenShift, max(0, raw))
		dual[i] = byte(v * v >> ngp2SquareShift)
		dual[i+ngp2L1] = byte(v >> pairedHiddenShift)
	}
	if l1Out != nil {
		copy(l1Out[:], dual[ngp2L1:2*ngp2L1-1])
	}
	l2 := h.l2Bias
	ngp2PackedDot(l2[:], dual[:], h.l2Weight[:])
	sum := h.outputBias
	for i, raw := range l2 {
		sum += min(pairedHiddenClip, max(0, raw>>pairedHiddenShift)) * int32(h.outputWeight[i])
	}
	return int64(sum) + (int64(l1[ngp2L1-1]) * int64(h.skipWeight) >> ngp2SkipShift)
}

func ngp2PackedDot(sums []int32, input []byte, weights []int8) {
	for i := 0; i < len(input); i += 4 {
		a, b, c, d := int32(input[i]), int32(input[i+1]), int32(input[i+2]), int32(input[i+3])
		if a|b|c|d == 0 {
			continue
		}
		chunk := weights[i*len(sums):][:4*len(sums)]
		for out := range sums {
			w := chunk[4*out:][:4]
			sums[out] += a*int32(w[0]) + b*int32(w[1]) + c*int32(w[2]) + d*int32(w[3])
		}
	}
}
