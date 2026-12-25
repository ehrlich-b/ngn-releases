//go:build amd64 && amd64.v3 && !purego && !race

package engine

import (
	"sync"
	"unsafe"
)

// threatGeometry describes the board as seen from one square. Slots 8r to
// 8r+6 are the squares at distance 1 to 7 along ray r, in the order of
// threatRays, and slot 8r+7 is one knight move. Squares off the board have
// the high bit set. A view of a mailbox in this order turns line scans into
// byte arithmetic.
type threatGeometry struct {
	square  [64][64]uint8
	shuffle [64][4][64]uint8 // square, adjusted for one 16-byte lane each; other lanes have the high bit set.
	attack  [64]uint8        // Class bits of a piece in this slot that attacks the center.
	class   [32]uint8        // Class bits by piece, repeated in both halves.
	reach   [16]uint64       // Slots attacked by a piece in the center.
	target  [16]uint64       // All slots for a piece that can be a victim.
}

const (
	threatClassKnight = 1 << iota
	threatClassDiagonal
	threatClassStraight
	threatClassWhitePawn
	threatClassBlackPawn
	_
	threatClassKing
	threatClassSlider
)

var threatGeometryTable = sync.OnceValue(func() *threatGeometry {
	g := alignedTable[threatGeometry]()
	knights := [8][2]int{{1, 2}, {2, 1}, {2, -1}, {1, -2}, {-1, -2}, {-2, -1}, {-2, 1}, {-1, 2}}
	for center := range g.square {
		for slot := range g.square[center] {
			ray, step := slot/8, slot%8
			file, rank := center%8, center/8
			if step < 7 {
				file += threatRays[ray][0] * (step + 1)
				rank += threatRays[ray][1] * (step + 1)
			} else {
				file += knights[ray][0]
				rank += knights[ray][1]
			}
			sq := uint8(0x80)
			if file >= 0 && file < 8 && rank >= 0 && rank < 8 {
				sq = uint8(rank*8 + file)
			}
			g.square[center][slot] = sq
			for lane := range g.shuffle[center] {
				adjusted := uint8(0x80)
				if int(sq>>4) == lane {
					adjusted = sq & 15
				}
				g.shuffle[center][lane][slot] = adjusted
			}
		}
	}
	for slot := range g.attack {
		ray, step := slot/8, slot%8
		bit := uint64(1) << slot
		if step == 7 {
			g.attack[slot] = threatClassKnight
			g.reach[WhiteKnight] |= bit
			continue
		}
		if ray%2 == 0 {
			g.attack[slot] = threatClassStraight
			g.reach[WhiteRook] |= bit
			continue
		}
		g.attack[slot] = threatClassDiagonal
		g.reach[WhiteBishop] |= bit
		if step == 0 {
			// A white pawn attacks the center from the rank below it.
			if threatRays[ray][1] > 0 {
				g.attack[slot] |= threatClassBlackPawn
				g.reach[WhitePawn] |= bit
			} else {
				g.attack[slot] |= threatClassWhitePawn
				g.reach[BlackPawn] |= bit
			}
		}
	}
	g.reach[WhiteQueen] = g.reach[WhiteBishop] | g.reach[WhiteRook]
	for piece := WhiteKnight; piece <= WhiteQueen; piece++ {
		g.reach[piece+6] = g.reach[piece]
	}
	classes := [...]uint8{NoType: 0, Knight: threatClassKnight, Bishop: threatClassDiagonal | threatClassSlider,
		Rook: threatClassStraight | threatClassSlider, Queen: threatClassDiagonal | threatClassStraight | threatClassSlider,
		King: threatClassKing}
	for piece := WhitePawn; piece <= BlackKing; piece++ {
		class := classes[piece.Type()]
		switch piece {
		case WhitePawn:
			class = threatClassWhitePawn
		case BlackPawn:
			class = threatClassBlackPawn
		}
		g.class[piece], g.class[piece+16] = class, class
		if piece.Type() != King {
			g.target[piece] = ^uint64(0)
		}
	}
	return g
})

// threatMove is one ordinary move: a piece leaves from and lands on to,
// perhaps promoted, perhaps on a victim. board is the position before it.
type threatMove struct {
	board    *[64]Piece
	from, to int
	mover    int
	placed   int
	victim   int
	flips    [2]int
	lines    *threatLines
	geometry *threatGeometry
	weights  *int8
	width    int
	rows     *threatPairRows
}

//go:noescape
func threatMoveRows(m *threatMove, vbmi bool)

// The compact kernels already check AVX-512F/BW, OS support and NGN_FORCE_AVX2.
var threatUseVBMI = ngnn16UseAVX512 && threatHasVBMI()

func threatHasVBMI() bool

// The assembly stores row pointers without write barriers. They only point
// into the weight table, which the evaluator model keeps alive throughout.
func (r *threatPairRows) delta(before, after *Bitboard, changed uint64, move Move, flips *[2]int) {
	if move.IsCastle() || move.IsEnPassant() {
		r.deltaGo(before, after, changed, flips)
		return
	}
	table := r.view[0].table
	from, to := int(move.Source()), int(move.Destination())
	m := threatMove{
		board: &before.mailbox, from: from, to: to,
		mover: int(before.mailbox[from]), placed: int(after.mailbox[to]), victim: int(before.mailbox[to]),
		flips: *flips, lines: r.lines, geometry: r.geometry,
		weights: unsafe.SliceData(table.weights), width: table.width, rows: r,
	}
	threatMoveRows(&m, threatUseVBMI)
}
