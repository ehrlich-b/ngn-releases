package binpack

import (
	"encoding/binary"
	"fmt"
	"io"
	"math"
	"math/bits"

	"github.com/ehrlich-b/ngn/engine"
)

const ProducerMaxScore = 26624

type JanuaryStats struct {
	DecodedChains    int64 `json:"decoded_chains"`
	SkippedChains    int64 `json:"skipped_chains"`
	TotalChains      int64 `json:"total_chains"`
	SkippedPositions int64 `json:"skipped_positions"`
	TotalPositions   int64 `json:"total_positions"`
	Decoded          int64 `json:"decoded"`
	Retained         int64 `json:"retained"`
	Sentinel         int64 `json:"sentinel"`
	OutOfRange       int64 `json:"out_of_range"`
}

// Cache the inverse of the monotone producer mapping for every valid integer.
var januaryTargets = func() [ProducerMaxScore + 1]int16 {
	var targets [ProducerMaxScore + 1]int16
	for c := 1; c < ProducerMaxScore; c++ {
		lo, hi := 0.0, 1.0
		for iteration := 0; iteration < 45; iteration++ {
			q := (lo + hi) / 2
			q5 := q * q * q * q * q
			if 660.6*q/(1-0.9751875*q5*q5) < float64(c) {
				lo = q
			} else {
				hi = q
			}
		}
		targets[c] = int16(math.Round((lo + hi) * 16000))
	}
	targets[ProducerMaxScore] = 32000
	return targets
}()

// JanuaryTarget inverts a January producer score to a signed Q scaled by 32000.
func JanuaryTarget(raw int16) (int16, bool) {
	score := int(raw)
	if score < -ProducerMaxScore || score > ProducerMaxScore {
		return 0, false
	}
	return int16(sign(score)) * januaryTargets[abs(score)], true
}

// DecodeJanuary applies the filter after decoding each position. Rejected
// labels still participate in both move replay and subsequent score deltas.
func DecodeJanuary(r io.Reader, limit int, keep func(Entry, int16) error) (JanuaryStats, error) {
	var stats JanuaryStats
	// A capped audit counts only its prefix, but still decodes the rest of
	// the chain that crosses the limit.
	err := decode(r, limit, true, func(e Entry) error {
		if e.Index == 0 {
			stats.TotalChains++
			stats.DecodedChains++
		}
		stats.Decoded++
		stats.TotalPositions++
		if target, ok := JanuaryTarget(e.Score); ok {
			if err := keep(e, target); err != nil {
				return err
			}
			stats.Retained++
		} else if e.Score == 32002 || e.Score == -32002 {
			stats.Sentinel++
		} else {
			stats.OutOfRange++
		}
		return nil
	})
	return stats, err
}

// JanuaryArchiveRecord encodes a ChessBoard-layout row, normalized to STM.
// Its score is q*32000 in STM perspective; the BTQ tag marks a linear teacher
// probability of (1+q)/2.
func JanuaryArchiveRecord(e Entry, score int16) ([32]byte, error) {
	row, err := ArchiveRecord(e, score)
	if err == nil {
		copy(row[29:], "BTQ")
	}
	return row, err
}

// ArchiveRecord encodes a zero-padded ChessBoard record relative to STM.
func ArchiveRecord(e Entry, score int16) ([32]byte, error) {
	var row [32]byte
	turn := e.Position.Turn()
	ordinal, kings := 0, 0
	squares := e.Position.Board.WhiteOccupancy() | e.Position.Board.BlackOccupancy()
	if turn == engine.Black {
		squares = bits.ReverseBytes64(squares)
	}
	for remaining := squares; remaining != 0; remaining &= remaining - 1 {
		s := bits.TrailingZeros64(remaining)
		square := s
		if turn == engine.Black {
			square ^= 56
		}
		piece := e.Position.Board.PieceAt(engine.Square(square))
		if ordinal >= 32 {
			return row, fmt.Errorf("too many pieces in %s", FEN(e))
		}
		code := uint8(piece.Type() - 1)
		if piece.Color() != turn {
			code += 8
		}
		row[8+ordinal/2] |= code << (4 * (ordinal % 2))
		ordinal++
		if piece.Type() == engine.King {
			kings++
			if piece.Color() == turn {
				row[27] = byte(s)
			} else {
				row[28] = byte(s ^ 56)
			}
		}
	}
	if kings != 2 {
		return row, fmt.Errorf("wrong king count in %s", FEN(e))
	}
	binary.LittleEndian.PutUint64(row[:8], squares)
	binary.LittleEndian.PutUint16(row[24:26], uint16(score))
	row[26] = byte(e.Result + 1)
	return row, nil
}
