package main

import (
	"bufio"
	"crypto/sha256"
	_ "embed"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"math/bits"
	"os"
	"slices"
	"sort"

	"github.com/ehrlich-b/ngn/engine"
	"github.com/ehrlich-b/ngn/trainer/binpack"
)

// The ngnk4archive calibration knots, in (raw score, NGN score) order.
//
//go:embed score-map.json
var scoreMap []byte

type record = [32]byte

type converter struct {
	knots     [][2]float64
	conflicts map[[32]byte]struct{}
}

func newConverter(conflictPath string) (converter, error) {
	var c converter
	if err := json.Unmarshal(scoreMap, &c.knots); err != nil {
		return c, err
	}
	if conflictPath == "" {
		return c, nil
	}
	f, err := os.Open(conflictPath)
	if err != nil {
		return c, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return c, err
	}
	const conflictBytes = 40
	if info.Size()%conflictBytes != 0 {
		return c, fmt.Errorf("%s: incomplete K4 conflict record", conflictPath)
	}
	c.conflicts = make(map[[32]byte]struct{}, info.Size()/conflictBytes)
	reader := bufio.NewReaderSize(f, 256<<10)
	for {
		var row [conflictBytes]byte
		if _, err := io.ReadFull(reader, row[:]); err != nil {
			if err == io.EOF {
				return c, nil
			}
			return c, err
		}
		c.conflicts[[32]byte(row[:32])] = struct{}{}
	}
}

const valueNone = 32002

func (c converter) score(raw int16, scale float64) (int16, bool) {
	x := float64(raw) * scale
	last := len(c.knots) - 1
	y := c.knots[0][1]
	if x >= c.knots[last][0] {
		y = c.knots[last][1]
	} else if x > c.knots[0][0] {
		i := sort.Search(last, func(i int) bool { return c.knots[i+1][0] > x })
		a, b := c.knots[i], c.knots[i+1]
		// Preserve the Rust operation order and rounding at half-integers.
		y = a[1] + float64(float64((b[1]-a[1])*(x-a[0]))/(b[0]-a[0]))
	}
	y = math.Round(y)
	return int16(y), math.Abs(y) <= 10000
}

func checkProducerScore(entry binpack.Entry) error {
	raw := entry.Score
	if raw != valueNone && (raw < -binpack.ProducerMaxScore || raw > binpack.ProducerMaxScore) {
		return fmt.Errorf("raw score %d exceeds producer range ±%d at chain %s entry %d",
			raw, binpack.ProducerMaxScore, entry.Chain, entry.Index)
	}
	return nil
}

func (c converter) convert(entry binpack.Entry, scale, postFactor float64, januaryQ bool) (record, bool, error) {
	// Check even positions that the legacy label filters would discard.
	if err := checkProducerScore(entry); err != nil {
		return record{}, false, err
	}
	if entry.Score == valueNone {
		return record{}, false, nil
	}
	p := entry.Position
	move := entry.Move
	if entry.Ply < 8 || engine.IsInCheckDirect(p, p.Turn()) ||
		move.IsCapture() || move.IsCastle() || move.PromoType() != engine.NoType ||
		!binpack.IsPseudoLegalQuiet(entry) {
		return record{}, false, nil
	}
	var score int16
	var ok bool
	encode := binpack.ArchiveRecord
	if januaryQ {
		score, ok = binpack.JanuaryTarget(entry.Score)
		encode = binpack.JanuaryArchiveRecord
	} else {
		score, ok = c.score(entry.Score, scale)
	}
	if !ok {
		return record{}, false, nil
	}
	if len(c.conflicts) != 0 {
		if _, exists := c.conflicts[k4Key(p)]; exists {
			return record{}, false, nil
		}
	}
	if postFactor != 1 {
		// Saturate before narrowing, even if the product overflowed to infinity.
		y := math.Round(float64(score) * postFactor)
		score = int16(min(max(y, math.MinInt16), math.MaxInt16))
	}
	row, err := encode(entry, score)
	return row, err == nil, err
}

func legacyTrain(source [32]byte, chain uint64) bool {
	const domain = "ngn-k4-chain-split-v1\x00"
	var input [len(domain) + 8 + 32 + 8]byte
	copy(input[:], domain)
	binary.LittleEndian.PutUint64(input[len(domain):], 26092001)
	copy(input[len(domain)+8:], source[:])
	binary.LittleEndian.PutUint64(input[len(input)-8:], chain)
	sum := sha256.Sum256(input[:])
	return binary.LittleEndian.Uint64(sum[:])%100 <= 96
}

func kingBucket(square int) int {
	switch {
	case square < 8:
		file := square % 8
		if file < 2 || file > 5 {
			return 1
		}
		return 0
	case square < 16:
		return 2
	default:
		return 3
	}
}

// k4Key uses sorted sparse features in STM-first perspective order, just as
// the scatter tool does for its conflict ledger.
func k4Key(p *engine.Position) [32]byte {
	const domain = "ngn-k4-input-v1\x00"
	var input [len(domain) + 2*(2+32*2) + 1]byte
	copy(input[:], domain)
	at := len(domain)
	count := 0
	occupancy := p.Board.WhiteOccupancy() | p.Board.BlackOccupancy()
	for _, perspective := range []engine.Color{p.Turn(), p.Turn().Other()} {
		var features [32]uint16
		king := bits.TrailingZeros64(p.Board.PieceOccupancy(engine.GetPiece(engine.King, perspective)))
		rankFlip := 0
		if perspective == engine.Black {
			rankFlip = 56
		}
		flip := rankFlip
		if king%8 > 3 {
			flip ^= 7
		}
		base := kingBucket(king^rankFlip) * 768
		count = 0
		for squares := occupancy; squares != 0; squares &= squares - 1 {
			square := bits.TrailingZeros64(squares)
			piece := p.Board.PieceAt(engine.Square(square))
			feature := base + int(piece.Type()-1)*64 + (square ^ flip)
			if piece.Color() != perspective {
				feature += 384
			}
			features[count] = uint16(feature)
			count++
		}
		values := features[:count]
		slices.Sort(values)
		binary.LittleEndian.PutUint16(input[at:], uint16(count))
		at += 2
		for _, value := range values {
			binary.LittleEndian.PutUint16(input[at:], value)
			at += 2
		}
	}
	input[at] = byte((count - 2) / 4)
	return sha256.Sum256(input[:at+1])
}
