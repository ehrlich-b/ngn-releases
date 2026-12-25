package engine

import (
	"math/bits"
	"sync"
	"unsafe"
)

// threatLine holds everything needed to number the T50416 rows of one
// attacker on one square in one view, in a single cache line. Rows for an
// attacker, square and victim follow the order of the destination squares, so
// a row is the class start plus the count of lower attacked squares.
type threatLine struct {
	attacks uint64 // Empty-board destinations in the view's orientation.
	// Indexed by the raw victim piece. The low half is the first row. The
	// high half is the first destination without a row: 64 when every
	// destination has one, the source square when like pieces share an edge,
	// and zero when the layout has no such contact.
	victims [13]uint32
	_       uint32
}

// threatLines is indexed by view (White, Black), attacker and oriented square.
type threatLines [2][13][64]threatLine

// Shift a table to a cache line boundary inside its own allocation.
func alignedTable[T any]() *T {
	var zero T
	raw := make([]byte, unsafe.Sizeof(zero)+64)
	skip := -uintptr(unsafe.Pointer(&raw[0])) & 63
	return (*T)(unsafe.Pointer(&raw[skip]))
}

var threatLineTable = sync.OnceValue(func() *threatLines {
	table := alignedTable[threatLines]()
	layout := threatRows()
	for view, color := range []Color{White, Black} {
		code := &threatCode[color]
		for attacker := WhitePawn; attacker <= BlackKing; attacker++ {
			if attacker.Type() == King {
				continue
			}
			a := code[attacker]
			// Orient the attacker itself: own pieces look up the board.
			oriented := GetPiece(attacker.Type(), White)
			if a >= 6 {
				oriented = GetPiece(attacker.Type(), Black)
			}
			for from := 0; from < 64; from++ {
				line := &table[view][attacker][from]
				line.attacks = ngnn5Attacks(oriented, Square(from), 0)
				for victim := WhitePawn; victim <= BlackKing; victim++ {
					v := code[victim]
					for to := 63; to >= 0; to-- {
						row := layout[a][from][to][v]
						if row == 0 {
							continue
						}
						limit := 64
						if attacker.Type() == victim.Type() {
							limit = from
						}
						below := bits.OnesCount64(line.attacks & (uint64(1)<<to - 1))
						line.victims[victim] = uint32(limit)<<16 | uint32(int(row)-1-below)&0xffff
					}
				}
			}
		}
	}
	return table
})

// row returns the zero-based row, or false for a contact without one.
func (l *threatLine) row(victim Piece, to int) (int, bool) {
	entry := l.victims[victim]
	below := bits.OnesCount64(l.attacks & (uint64(1)<<(to&63) - 1))
	return int(uint16(entry + uint32(below))), uint32(to) < entry>>16
}

// threatPairRows holds both views' rows for one move. pp3wideThreatRows stays
// the boundary with the kernel that applies them.
type threatPairRows struct {
	view     [2]pp3wideThreatRows
	lines    *threatLines
	geometry *threatGeometry
}

func (r *threatPairRows) init(table *pp3wideThreatWeights) {
	for i := range r.view {
		r.view[i].table, r.view[i].width = table, table.width
	}
	r.lines, r.geometry = threatLineTable(), threatGeometryTable()
}

func (r *threatPairRows) edge(added bool, attacker Piece, from int, victim Piece, to int, flips *[2]int) {
	for view := range r.view {
		flip := flips[view]
		row, ok := r.lines[view][attacker][(from^flip)&63].row(victim, to^flip)
		if !ok {
			continue
		}
		side := &r.view[view]
		ptr := &side.table.weights[row*side.table.width]
		if added {
			side.add[side.added] = ptr
			side.added++
		} else {
			side.remove[side.removed] = ptr
			side.removed++
		}
	}
}

// incident visits the edges that touch a changed square on one board. Edges
// between two changed squares are taken from their attacker only.
func (r *threatPairRows) incident(added bool, board *Bitboard, sq int, changed uint64, flips *[2]int) {
	piece := board.mailbox[sq]
	if piece == NoPiece || piece.Type() == King {
		return
	}
	occupied := board.WhiteOccupancy() | board.BlackOccupancy()
	for out := ngnn5Attacks(piece, Square(sq), occupied) & occupied &^ board.Kings(); out != 0; out &= out - 1 {
		to := bits.TrailingZeros64(out)
		r.edge(added, piece, sq, board.mailbox[to], to, flips)
	}
	queens := board.Queens()
	self := uint64(1) << sq
	in := GetBishopAttacks(sq, occupied)&(board.Bishops()|queens) |
		GetRookAttacks(sq, occupied)&(board.Rooks()|queens) |
		KnightAttacks[sq]&board.Knights() |
		v2PawnAttacks(self, Black)&board.pieces[WhitePawn] |
		v2PawnAttacks(self, White)&board.pieces[BlackPawn]
	for in &^= changed; in != 0; in &= in - 1 {
		from := bits.TrailingZeros64(in)
		r.edge(added, board.mailbox[from], from, piece, sq, flips)
	}
}

// The eight ray directions, each four places from its opposite.
var threatRays = [8][2]int{{0, 1}, {1, 1}, {1, 0}, {1, -1}, {0, -1}, {-1, -1}, {-1, 0}, {-1, 1}}

// first returns the nearest blocker on a ray, or -1.
func threatFirst(blockers uint64, sq, ray int) int {
	file, rank := sq&7, sq>>3
	for {
		file += threatRays[ray][0]
		rank += threatRays[ray][1]
		if file < 0 || file > 7 || rank < 0 || rank > 7 {
			return -1
		}
		if to := rank*8 + file; blockers&(uint64(1)<<to) != 0 {
			return to
		}
	}
}

// through visits the edges between two unmoved pieces that a square newly
// blocks or uncovers. Blockers are the union of both boards: a second changed
// square on the same line ends the search, because its own edges cover it.
func (r *threatPairRows) through(added bool, board *Bitboard, sq int, blockers, changed uint64, flips *[2]int) {
	for ray := range threatRays {
		from := threatFirst(blockers, sq, ray)
		if from < 0 || changed&(uint64(1)<<from) != 0 {
			continue
		}
		kind := board.mailbox[from].Type()
		if kind != Queen && (ray&1 == 0 && kind != Rook || ray&1 != 0 && kind != Bishop) {
			continue
		}
		to := threatFirst(blockers, sq, ray^4)
		if to < 0 || changed&(uint64(1)<<to) != 0 || board.mailbox[to].Type() == King {
			continue
		}
		r.edge(added, board.mailbox[from], from, board.mailbox[to], to, flips)
	}
}

// deltaGo lists every edge that differs between two boards one move apart. No
// row appears as both removed and added.
func (r *threatPairRows) deltaGo(before, after *Bitboard, changed uint64, flips *[2]int) {
	occBefore := before.WhiteOccupancy() | before.BlackOccupancy()
	occAfter := after.WhiteOccupancy() | after.BlackOccupancy()
	vacated, filled := occBefore&^occAfter, occAfter&^occBefore
	for squares := changed; squares != 0; squares &= squares - 1 {
		sq := bits.TrailingZeros64(squares)
		self := uint64(1) << sq
		r.incident(false, before, sq, changed, flips)
		r.incident(true, after, sq, changed, flips)
		if (vacated|filled)&self == 0 {
			continue
		}
		blockers := occBefore | occAfter
		if vacated&self != 0 && before.mailbox[sq].Type() == Pawn {
			// En passant empties two adjacent squares of a rank. Look through
			// both from the lower one, and let each block the other above it.
			if pair := vacated &^ self; pair != 0 && pair > self {
				blockers &^= pair
			}
		}
		r.through(vacated&self != 0, before, sq, blockers, changed, flips)
	}
}
