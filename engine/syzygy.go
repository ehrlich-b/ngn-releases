package engine

import (
	"math/bits"
	"slices"

	"github.com/ehrlich-b/ngn/internal/syzygy"
)

const (
	tablebaseWin       = MATE_IN_MAX - 1
	tablebaseThreshold = tablebaseWin - v2MaxPly
)

type syzygyOptions struct {
	tables     *syzygy.Tables
	probeDepth int
	rule50     bool
	probeLimit int
}

func (o syzygyOptions) active() bool {
	return o.probeLimit > 0 && o.tables.Largest() > 0
}

func (o syzygyOptions) eligible(pos *Position, depth int) bool {
	largest := o.tables.Largest()
	count := bits.OnesCount64(pos.Board.WhiteOccupancy() | pos.Board.BlackOccupancy())
	return count <= min(o.probeLimit, largest) && !pos.HasCastling() &&
		(depth >= o.probeDepth || count < largest)
}

func tablebasePosition(pos *Position) syzygy.Position {
	result := syzygy.Position{
		BlackToMove: pos.Turn() == Black,
		Rule50:      int(pos.HalfMoveClock),
	}
	if pos.HasLegalEnPassant() {
		result.EnPassant = int(pos.EnPassant)
	}
	for kind := WhitePawn; kind <= WhiteKing; kind++ {
		result.Pieces[kind] = pos.Board.PieceOccupancy(kind)
		result.Pieces[kind+8] = pos.Board.PieceOccupancy(kind + 6)
	}
	return result
}

func (o syzygyOptions) probeNode(pos *Position, depth, ply int) (int, NodeType, bool) {
	if pos.HalfMoveClock != 0 || !o.eligible(pos, depth) {
		return 0, 0, false
	}
	wdl, ok := o.tables.WDL(tablebasePosition(pos))
	if !ok {
		return 0, 0, false
	}
	draw := b2i(o.rule50)
	switch {
	case wdl > draw:
		return tablebaseWin - ply, LowerBound, true
	case wdl < -draw:
		return -tablebaseWin + ply, UpperBound, true
	default:
		return 2 * wdl, Exact, true
	}
}

func (info *SearchInfo) v2Decisive(score int) bool {
	threshold := MATE_IN_MAX
	if info.rootSearch.syzygy.active() {
		threshold = tablebaseThreshold
	}
	return v2Abs(score) >= threshold
}

func (info *SearchInfo) v2ScoreToTT(score, ply int) int16 {
	if info.rootSearch.syzygy.active() {
		if score >= tablebaseThreshold {
			return int16(score + ply)
		}
		if score <= -tablebaseThreshold {
			return int16(score - ply)
		}
	}
	return scoreToTT(score, ply)
}

func (info *SearchInfo) v2ScoreFromTT(score int16, ply int) int {
	if info.rootSearch.syzygy.active() {
		if int(score) >= tablebaseThreshold {
			return int(score) - ply
		}
		if int(score) <= -tablebaseThreshold {
			return int(score) + ply
		}
	}
	return scoreFromTT(score, ply)
}

func dtzRank(distance, clock int, repeated bool) int {
	switch {
	case distance > 0:
		if distance+clock <= 99 && !repeated {
			return 1000
		}
		return 1000 - distance - clock
	case distance < 0:
		if -2*distance+clock < 100 {
			return -1000
		}
		return -1000 - distance + clock
	default:
		return 0
	}
}

func rootTBScore(rank int, rule50 bool) int {
	bound := 1
	if rule50 {
		bound = 900
	}
	switch {
	case rank >= bound:
		return tablebaseWin
	case rank <= -bound:
		return -tablebaseWin
	case rank > 0:
		return max(3, rank-800) / 2
	case rank < 0:
		return min(-3, rank+800) / 2
	default:
		return 0
	}
}

type rankedTBMove struct {
	move Move
	rank int
}

func (o syzygyOptions) rankRoot(pos *Position, moves []Move) ([]Move, int, bool, uint64) {
	// The root uses the piece limit but does not use the search depth setting.
	if !o.active() || !o.eligible(pos, o.probeDepth) {
		return moves, 0, false, 0
	}
	if _, ok := o.tables.WDL(tablebasePosition(pos)); !ok {
		return moves, 0, false, 0
	}
	repeated := false
	pos.positionsMutex.RLock()
	for _, count := range pos.Positions {
		if count >= 2 {
			repeated = true
			break
		}
	}
	pos.positionsMutex.RUnlock()

	ranked := make([]rankedTBMove, len(moves))
	var hits uint64 = 1
	for _, dtz := range [...]bool{true, false} {
		complete := true
		for i, move := range moves {
			ep, tag, clock, legal := pos.MakeMove(move)
			if !legal {
				return moves, 0, false, hits
			}
			child := tablebasePosition(pos)
			pos.positionsMutex.RLock()
			repetitions := pos.Positions[pos.Hash()]
			pos.positionsMutex.RUnlock()
			pos.UnMakeMove(move, tag, ep, clock)
			var rank int
			if dtz {
				distance, ok := o.tables.RootDTZ(child)
				if !ok {
					complete = false
					break
				}
				rank = dtzRank(distance, int(clock), repeated)
				if !o.rule50 {
					// Remove the clock from the ranking when wins beyond it count.
					rank = dtzRank(distance, 0, repeated)
				}
			} else {
				wdl, ok := o.tables.WDL(child)
				if !ok {
					complete = false
					break
				}
				ranks := [5]int{-1000, -899, 0, 899, 1000}
				if !o.rule50 {
					ranks[1], ranks[3] = ranks[0], ranks[4]
				}
				rank = ranks[2-wdl]
			}
			if repetitions >= 2 && child.Rule50 != 0 && !child.Checkmate() {
				rank = 0
			}
			ranked[i] = rankedTBMove{move, rank}
			hits++
		}
		if complete {
			slices.SortStableFunc(ranked, func(a, b rankedTBMove) int { return b.rank - a.rank })
			best := ranked[0].rank
			filtered := make([]Move, 0, len(ranked))
			for _, r := range ranked {
				if r.rank != best {
					break
				}
				filtered = append(filtered, r.move)
			}
			return filtered, rootTBScore(best, o.rule50), true, hits
		}
	}
	return moves, 0, false, hits
}
