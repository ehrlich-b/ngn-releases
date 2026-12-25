package engine

import (
	"math/bits"
	"sync"
	"unsafe"
)

const (
	pp3wideThreatFeatures = 50416
	pp3wideMaxThreatRows  = 64 * 8
)

type pp3wideThreatWeights struct {
	width   int
	weights []int8
}

func supportedThreatWidth(h int) bool { return h == 768 || h == 512 }

var zero768 = sync.OnceValue(func() *pp3wideThreatWeights { return newZeroThreatWeights(768) })
var zero512 = sync.OnceValue(func() *pp3wideThreatWeights { return newZeroThreatWeights(512) })

func newZeroThreatWeights(h int) *pp3wideThreatWeights {
	return &pp3wideThreatWeights{h, make([]int8, pp3wideThreatFeatures*h)}
}

type pp3wideThreatFrame struct {
	board    Bitboard
	contexts [2]ngnn3Context
	parent   int
	slot     int
	changed  uint64
	move     Move
}

type pp3wideThreatState struct {
	frames []pp3wideThreatFrame
	rows   pp3wideThreatRows // One view of a whole board.
	pair   threatPairRows    // Both views of one move.
	wide   bool
}

func newPP3WideThreatState(n *NGNN1Network, table *pp3wideThreatWeights) *pp3wideThreatState {
	s := &pp3wideThreatState{rows: pp3wideThreatRows{table: table, width: n.hidden}}
	s.pair.init(table)
	if n.fileThreats() == table {
		// The file proof already includes all T terms, grouped by source and ray.
		return s
	}
	if n.compactInput {
		// The loader reserved this much space at both ends of the word range.
		// Bound the complete sum, including on boards with excess pieces.
		limit := n.ngp2.compactMargin / pp3wideMaxThreatRows
		if limit < 128 {
			for _, weight := range table.weights {
				if value := int32(weight); value < -limit || value > limit {
					s.wide = true
					return s
				}
			}
		}
	}
	return s
}

func (s *pp3wideThreatState) ensure(depth int) {
	if depth < len(s.frames) {
		return
	}
	frames := make([]pp3wideThreatFrame, max(128, 2*len(s.frames), depth+1))
	copy(frames, s.frames)
	s.frames = frames
}

func (s *pp3wideThreatState) reset(n *NGNN1Network, pos *Position) {
	s.ensure(0)
	f := &s.frames[0]
	f.board, f.parent, f.slot = pos.Board, -1, 0
	f.contexts = [2]ngnn3Context{n.kingContext(pos, White), n.kingContext(pos, Black)}
}

func (s *pp3wideThreatState) record(n *NGNN1Network, depth int, move Move, pos *Position) {
	s.ensure(depth)
	parent := s.frames[depth-1].slot
	f := &s.frames[depth]
	if move == EmptyMove {
		f.slot = parent
		return
	}
	contexts := s.frames[parent].contexts
	switch move.MovingPiece() {
	case WhiteKing:
		contexts[0] = n.contextAt(move.Destination(), White)
	case BlackKing:
		contexts[1] = n.contextAt(move.Destination(), Black)
	}
	changed := SquareMask[move.Source()] | SquareMask[move.Destination()]
	if move.IsEnPassant() {
		changed |= SquareMask[enPassantVictimSquare(move)]
	}
	if move.IsCastle() {
		changed |= s.frames[parent].board.Rooks() ^ pos.Board.Rooks()
	}
	f.board, f.contexts, f.parent, f.slot = pos.Board, contexts, parent, depth
	f.changed, f.move = changed, move
}

type pp3wideThreatRows struct {
	table                  *pp3wideThreatWeights
	width                  int
	remove, add            [pp3wideMaxThreatRows]*int8
	wordRemove, wordAdd    [pp3wideRows/4 + 4]*int16
	removed, added         int
	wordRemoved, wordAdded int
}

func (r *pp3wideThreatRows) reset() {
	r.removed, r.added, r.wordRemoved, r.wordAdded = 0, 0, 0, 0
}

func (r *pp3wideThreatRows) addWord(row []int16) {
	if row != nil {
		r.wordAdd[r.wordAdded] = &row[0]
		r.wordAdded++
	}
}

// Normalize both endpoints to own P..K, other P..K in each view.
var threatCode = [2][13]uint8{
	White: {0, 0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11},
	Black: {0, 6, 7, 8, 9, 10, 11, 0, 1, 2, 3, 4, 5},
}

// Zero means absent. The remaining values are one-based T50416 rows.
// Delay construction until the engine attack tables have been initialized.
type threatLayout [12][64][64][12]uint16

var threatRows = sync.OnceValue(func() *threatLayout {
	layout := new(threatLayout)
	targets := [][]PieceType{{Knight, Rook}, {Pawn, Knight, Bishop, Rook, Queen}, {Pawn, Knight, Bishop, Rook}, {Pawn, Knight, Bishop, Rook}, {Pawn, Knight, Bishop, Rook, Queen}}
	row := 0
	for side, color := range []Color{White, Black} {
		for kind, victims := range targets {
			for other := 0; other < 2; other++ {
				for _, victim := range victims {
					for from := 0; from < 64; from++ {
						mask := ngnn5Attacks(GetPiece(PieceType(kind+1), color), Square(from), 0)
						if victim == Pawn {
							mask &= 0x00ffffffffffff00
						}
						if int(victim) == kind+1 {
							mask &= (uint64(1) << from) - 1
						}
						for ; mask != 0; mask &= mask - 1 {
							to := bits.TrailingZeros64(mask)
							row++
							layout[side*6+kind][from][to][other*6+int(victim)-1] = uint16(row)
						}
					}
				}
			}
		}
	}
	if row != pp3wideThreatFeatures {
		panic("invalid T50416 layout")
	}
	return layout
})

func pp3wideThreatFlip(color Color, context ngnn3Context) int {
	flip := int(context.mirror)
	if color == Black {
		flip ^= 56
	}
	return flip
}

// refresh lists every row of a board in one view, in the order of the
// attacker's square and then the victim's.
func (r *pp3wideThreatRows) refresh(board *Bitboard, color Color, context ngnn3Context) {
	flip := pp3wideThreatFlip(color, context)
	view := &threatLineTable()[0]
	if color == Black {
		view = &threatLineTable()[1]
	}
	occupied := board.WhiteOccupancy() | board.BlackOccupancy()
	victims := occupied &^ board.Kings()
	n := r.added
	for attackers := victims; attackers != 0; attackers &= attackers - 1 {
		from := bits.TrailingZeros64(attackers)
		piece := board.mailbox[from]
		line := &view[piece][(from^flip)&63]
		for targets := ngnn5Attacks(piece, Square(from), occupied) & victims; targets != 0; targets &= targets - 1 {
			to := bits.TrailingZeros64(targets) & 63
			if row, ok := line.row(board.mailbox[to], to^flip); ok {
				r.add[n] = &r.table.weights[row*r.table.width]
				n++
			}
		}
	}
	r.added = n
}

func (s *pp3wideThreatState) refreshRows(slot int, color Color, context ngnn3Context) *pp3wideThreatRows {
	r := &s.rows
	r.reset()
	r.refresh(&s.frames[slot].board, color, context)
	return r
}

// deltaRows fills s.pair with the rows that one move changes in both views.
func (s *pp3wideThreatState) deltaRows(slot int) *threatPairRows {
	f := &s.frames[slot]
	r := &s.pair
	r.view[0].reset()
	r.view[1].reset()
	flips := [2]int{pp3wideThreatFlip(White, f.contexts[0]), pp3wideThreatFlip(Black, f.contexts[1])}
	r.delta(&s.frames[f.parent].board, &f.board, f.changed, f.move, &flips)
	return r
}

func (r *pp3wideThreatRows) pieceRows(n *NGNN1Network, p int, delta *ngnn1Delta) {
	for _, feature := range delta.remove[p][:delta.removes] {
		r.wordRemove[r.wordRemoved] = &n.row(int(feature))[0]
		r.wordRemoved++
	}
	for _, feature := range delta.add[p][:delta.adds] {
		r.wordAdd[r.wordAdded] = &n.row(int(feature))[0]
		r.wordAdded++
	}
}

func (s *ngnn1State) pushCompactThreats(depth int, pending *ngnnCompactPending, delta *ngnn1Delta, mask, updates uint8, child, parent []int16) {
	n := s.network
	pairs := s.collectPP3Wide16(depth, updates, nil)
	pos := &s.compactPosition
	if mask&pending.refreshMask != 0 {
		pos.Board.pieces = pending.pieces
	}
	var threats *threatPairRows
	if updates != 0 {
		threats = s.threats.deltaRows(depth)
	}
	for p := 0; p < 2; p++ {
		if mask&(1<<p) == 0 {
			continue
		}
		dst := child[p*n.hidden:][:n.hidden]
		if pending.refreshMask&(1<<p) != 0 {
			s.cachedRefreshCompact(p, pending.contexts[p], pos, dst, depth)
			continue
		}
		r := &threats.view[p]
		r.pieceRows(n, p, delta)
		r.addWord(pairs[p])
		r.apply16(dst, parent[p*n.hidden:][:n.hidden])
	}
}

func (s *ngnn1State) pushWideThreats(depth int, delta *ngnn1Delta, pos *Position, child, parent []int32) {
	n := s.network
	before := s.pp3wide.frames[s.frames[depth-1].slot].pawns
	after := s.pp3wide.frames[depth].pawns
	changed := (before[0] ^ after[0]) | (before[1] ^ after[1])
	var threats *threatPairRows
	if delta.refreshMask != compactBoth {
		threats = s.threats.deltaRows(depth)
	}
	for p := 0; p < 2; p++ {
		dst := child[p*n.hidden:][:n.hidden]
		if delta.refreshMask&(1<<p) != 0 {
			s.cachedRefresh(p, delta.contexts[p], pos, dst, depth)
			continue
		}
		r := &threats.view[p]
		if changed != 0 {
			orient := uint8(p*2) + s.threats.frames[depth].contexts[p].mirror/7
			r.wordRemoved = n.pp3wideRowPointers(r.wordRemove[:], before, changed, orient)
			r.wordAdded = n.pp3wideRowPointers(r.wordAdd[:], after, changed, orient)
		}
		r.pieceRows(n, p, delta)
		r.apply32(dst, parent[p*n.hidden:][:n.hidden])
	}
}

func (r *pp3wideThreatRows) apply16(dst, base []int16) {
	applyPP3WideThreat16(dst, base, r.wordRemove[:r.wordRemoved], r.wordAdd[:r.wordAdded], r.remove[:r.removed], r.add[:r.added], r.width)
}

func (r *pp3wideThreatRows) apply32(dst, base []int32) {
	pp3wideThreatApplyWide(dst, base, r.wordRemove[:r.wordRemoved], r.wordAdd[:r.wordAdded], r.remove[:r.removed], r.add[:r.added], r.width)
}

func pp3wideThreatApplyGo[T int16 | int32](dst, base []T, wordRemove, wordAdd []*int16, removed, added []*int8, width int) {
	copy(dst, base)
	for _, row := range wordRemove {
		for i, weight := range unsafe.Slice(row, len(dst)) {
			dst[i] -= T(weight)
		}
	}
	for _, row := range wordAdd {
		for i, weight := range unsafe.Slice(row, len(dst)) {
			dst[i] += T(weight)
		}
	}
	for _, row := range removed {
		for i, weight := range unsafe.Slice(row, width) {
			dst[i] -= T(weight)
		}
	}
	for _, row := range added {
		for i, weight := range unsafe.Slice(row, width) {
			dst[i] += T(weight)
		}
	}
}
