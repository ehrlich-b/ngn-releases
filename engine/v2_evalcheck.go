//go:build ngn_evalcheck

package engine

import (
	"fmt"
	"io"
	"strings"
	"sync"
	"sync/atomic"
)

const v2EvalCheckEnabled = true

type v2EvalCheckOptions struct{ evalCheck *v2EvalCheck }
type v2EvalCheckScratch struct {
	evalCheckSource *NGNN1Network
	evalCheckFresh  *ngnn1State
}

type v2EvalClass int

const (
	v2EvalRoot v2EvalClass = iota
	v2EvalQuiet
	v2EvalCapture
	v2EvalCastle
	v2EvalEnPassant
	v2EvalPromotion
	v2EvalNull
	v2EvalKingBucket
	v2EvalClassCount
)

var v2EvalClassNames = [...]string{
	"root", "quiet", "capture", "castling", "en-passant", "promotion", "null-move", "king-bucket-change",
}

type v2EvalCheck struct {
	output     io.Writer
	first      sync.Once
	checks     [v2EvalClassCount]atomic.Uint64
	mismatches [v2EvalClassCount]atomic.Uint64
}

func (opts *rootSearchOptions) startV2EvalCheck(output io.Writer) {
	opts.evalCheck = &v2EvalCheck{output: output}
}

func (opts *rootSearchOptions) reportV2EvalCheck(output io.Writer) {
	if c := opts.evalCheck; c != nil {
		opts.evalCheck = nil // The node-limit receipt can publish this before bestmove.
		var line strings.Builder
		line.WriteString("info string ngp2check counts")
		var total uint64
		for i, name := range v2EvalClassNames {
			mismatches := c.mismatches[i].Load()
			fmt.Fprintf(&line, " %s=%d/%d", name, c.checks[i].Load(), mismatches)
			total += mismatches
		}
		fmt.Fprintf(&line, " total-mismatches=%d", total)
		fmt.Fprintln(output, line.String())
	}
}

func v2EvalMoveClass(n *NGNN1Network, move Move) v2EvalClass {
	switch {
	case move == EmptyMove:
		return v2EvalNull
	case move.IsCastle():
		return v2EvalCastle
	case move.IsEnPassant():
		return v2EvalEnPassant
	case move.PromoType() != NoType:
		return v2EvalPromotion
	case move.MovingPiece().Type() == King &&
		n.contextAt(move.Source(), move.MovingPiece().Color()).bucket !=
			n.contextAt(move.Destination(), move.MovingPiece().Color()).bucket:
		return v2EvalKingBucket
	case move.IsCapture():
		return v2EvalCapture
	default:
		return v2EvalQuiet
	}
}

// refreshNGP2Check rebuilds the FT and PSQT independently of the search stack
// and its king-context cache. The one-frame state is reused by this worker.
func (s *ngnn1State) refreshNGP2Check(pos *Position) {
	n := s.network
	n.refresh(pos, s.frames[0].values)
	if s.psqtStack != nil {
		s.psqtStack[0] = [2][ngp2Buckets]int32{}
		for p, color := range [...]Color{White, Black} {
			context := n.kingContext(pos, color)
			for square, piece := range pos.Board.mailbox {
				if validPiece(piece) {
					feature := context.feature(ngnn1Feature(piece, Square(square), color))
					ngp2UpdatePSQT(&s.psqtStack[0][p], &n.ngp2.psqt[feature], 1)
				}
			}
		}
	}
}

func ngp2FirstFTDifference[T int16 | int32](got []T, want []int32) (int, int32) {
	for i, value := range got {
		if int32(value) != want[i] {
			return i, int32(value)
		}
	}
	return -1, 0
}

func (info *SearchInfo) checkV2Eval(s *v2State, pos *Position, incremental int) {
	e := info.evaluator
	if e.nnue == nil || e.nnue.network.ngp2 == nil || e.staticOracle != nil {
		return
	}
	n := e.nnue.network
	if info.evalCheckSource != n {
		wide := *n
		wide.compactInput = false
		info.evalCheckSource = n
		info.evalCheckFresh = &ngnn1State{
			network: &wide,
			frames:  []ngnn1Frame{{values: make([]int32, 2*n.hidden)}},
		}
		info.evalCheckFresh.ensurePSQT(1)
	}
	fresh := info.evalCheckFresh
	fresh.refreshNGP2Check(pos)
	if table := e.model.identity.pp3wideThreats; table != nil {
		occ := pos.Board.WhiteOccupancy() | pos.Board.BlackOccupancy()
		for p, color := range []Color{White, Black} {
			flip := pp3wideThreatFlip(color, n.kingContext(pos, color))
			codes := threatCode[color]
			for from, piece := range pos.Board.mailbox {
				if !validPiece(piece) || piece.Type() == King {
					continue
				}
				for mask := ngnn5Attacks(piece, Square(from), occ) & occ; mask != 0; mask &= mask - 1 {
					to := int(bitScanForward(mask))
					row := threatRows()[codes[piece]][from^flip][to^flip][codes[pos.Board.mailbox[to]]]
					if row == 0 {
						continue
					}
					for j, w := range table.weights[int(row-1)*n.hidden:][:n.hidden] {
						fresh.frames[0].values[p*n.hidden+j] += int32(w)
					}
				}
			}
		}
	}
	oracle := workerEvaluator{model: e.model, hce: e.hce, nnue: fresh}
	recomputed := oracle.searchStaticEval(pos)

	frame := &e.nnue.frames[e.depth]
	wantFT := fresh.frames[0].values
	var ftIndex int
	var ftValue int32
	if e.nnue.compactInput() {
		ftIndex, ftValue = ngp2FirstFTDifference(frame.compact, wantFT)
	} else {
		ftIndex, ftValue = ngp2FirstFTDifference(frame.values, wantFT)
	}
	var psqt, wantPSQT [2][ngp2Buckets]int32
	if fresh.psqtStack != nil {
		psqt = e.nnue.psqtStack[frame.slot]
		wantPSQT = fresh.psqtStack[0]
	}
	if info.rootSearch.evalCheck == nil {
		info.rootSearch.startV2EvalCheck(io.Discard)
	}
	check := info.rootSearch.evalCheck
	class := v2EvalRoot
	if e.depth > 0 {
		class = v2EvalMoveClass(n, s.fr(e.depth).move)
	}
	check.checks[class].Add(1)
	if ftIndex < 0 && psqt == wantPSQT && incremental == recomputed {
		return
	}
	check.mismatches[class].Add(1)
	check.first.Do(func() {
		var path []string
		for ply := 1; ply <= e.depth; ply++ {
			move := s.fr(ply).move
			if move == EmptyMove {
				path = append(path, "0000")
			} else {
				path = append(path, move.ToString())
			}
		}
		ftDiff := ""
		if ftIndex >= 0 {
			ftDiff = fmt.Sprintf(" ft-index=%d ft-incremental=%d ft-refresh=%d", ftIndex, ftValue, wantFT[ftIndex])
		}
		psqtDiff := ""
		if psqt != wantPSQT {
			psqtDiff = fmt.Sprintf(" psqt-incremental=%v psqt-refresh=%v", psqt, wantPSQT)
		}
		fmt.Fprintf(check.output, "info string ngp2check mismatch type=%s fen=%q path=%q eval-incremental=%d eval-refresh=%d%s%s\n",
			v2EvalClassNames[class], GenerateFEN(pos), strings.Join(path, " "), incremental, recomputed, ftDiff, psqtDiff)
	})
}
