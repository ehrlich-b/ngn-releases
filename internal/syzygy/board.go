/*
Copyright (c) 2015 basil00
Modifications Copyright (c) 2016-2020 by Jon Dart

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

import "math/bits"

const (
	Pawn = iota + 1
	Knight
	Bishop
	Rook
	Queen
	King
)

// Position uses A1 = 0 bitboards, with piece codes 1–6 for white and 9–14
// for black. Callers supply a legal position with no castling rights.
type Position struct {
	Pieces      [16]uint64
	BlackToMove bool
	EnPassant   int // 0 when absent
	Rule50      int
}

type move struct {
	from, to, promotion int
	piece, capture      int
	ep                  bool
}

func (p *Position) occupied(color int) uint64 {
	return p.Pieces[color+Pawn] | p.Pieces[color+Knight] | p.Pieces[color+Bishop] |
		p.Pieces[color+Rook] | p.Pieces[color+Queen] | p.Pieces[color+King]
}

func (p *Position) turn() int {
	if p.BlackToMove {
		return 8
	}
	return 0
}

func takeSquare(bb *uint64) int {
	square := bits.TrailingZeros64(*bb)
	*bb &= *bb - 1
	return square
}

func bit(square int) uint64 { return uint64(1) << square }

var (
	kingAttacks   [64]uint64
	knightAttacks [64]uint64
	pawnAttacks   [2][64]uint64
	directions    = [8][2]int{{1, 0}, {-1, 0}, {0, 1}, {0, -1}, {1, 1}, {1, -1}, {-1, 1}, {-1, -1}}
)

func init() {
	for square := 0; square < 64; square++ {
		for _, d := range directions {
			kingAttacks[square] |= step(square, d[0], d[1])
		}
		for _, d := range [...][2]int{{1, 2}, {2, 1}, {-1, 2}, {-2, 1}, {1, -2}, {2, -1}, {-1, -2}, {-2, -1}} {
			knightAttacks[square] |= step(square, d[0], d[1])
		}
		for side, dy := range [...]int{1, -1} {
			pawnAttacks[side][square] = step(square, -1, dy) | step(square, 1, dy)
		}
	}
}

func step(square, dx, dy int) uint64 {
	x, y := square%8+dx, square/8+dy
	if x < 0 || x >= 8 || y < 0 || y >= 8 {
		return 0
	}
	return bit(8*y + x)
}

func sliding(square int, occupied uint64, dirs [][2]int) uint64 {
	var result uint64
	for _, d := range dirs {
		for x, y := square%8+d[0], square/8+d[1]; 0 <= x && x < 8 && 0 <= y && y < 8; x, y = x+d[0], y+d[1] {
			b := bit(8*y + x)
			result |= b
			if b&occupied != 0 {
				break
			}
		}
	}
	return result
}

func (p *Position) inCheck(color int) bool {
	king := bits.TrailingZeros64(p.Pieces[color+King])
	if king == 64 {
		return true
	}
	enemy := color ^ 8
	if kingAttacks[king]&p.Pieces[enemy+King] != 0 ||
		knightAttacks[king]&p.Pieces[enemy+Knight] != 0 ||
		pawnAttacks[color>>3][king]&p.Pieces[enemy+Pawn] != 0 {
		return true
	}
	occupied := p.occupied(0) | p.occupied(8)
	diagonal := p.Pieces[enemy+Bishop] | p.Pieces[enemy+Queen]
	straight := p.Pieces[enemy+Rook] | p.Pieces[enemy+Queen]
	return diagonal != 0 && sliding(king, occupied, directions[4:])&diagonal != 0 ||
		straight != 0 && sliding(king, occupied, directions[:4])&straight != 0
}

func (p *Position) play(m move) (Position, bool) {
	child := *p
	color := p.turn()
	child.BlackToMove = !p.BlackToMove
	child.EnPassant = 0
	child.Rule50++
	child.Pieces[m.piece] &^= bit(m.from)
	piece := m.piece
	if m.promotion != 0 {
		piece = color + m.promotion
	}
	child.Pieces[piece] |= bit(m.to)
	if m.capture != 0 {
		square := m.to
		if m.ep {
			square ^= 8
		}
		child.Pieces[m.capture] &^= bit(square)
		child.Rule50 = 0
	}
	if m.piece == color+Pawn {
		child.Rule50 = 0
		if m.from^m.to == 16 && pawnAttacks[color>>3][(m.from+m.to)/2]&p.Pieces[(color^8)+Pawn] != 0 {
			child.EnPassant = (m.from + m.to) / 2
		}
	}
	return child, !child.inCheck(color)
}

func (p *Position) moves(dst []move, capturesOnly bool) []move {
	color := p.turn()
	enemy := color ^ 8
	ours, theirs := p.occupied(color), p.occupied(enemy)
	occupied := ours | theirs
	for kind := King; kind >= Pawn; kind-- {
		piece := color + kind
		for froms := p.Pieces[piece]; froms != 0; {
			from := takeSquare(&froms)
			var targets uint64
			switch kind {
			case King:
				targets = kingAttacks[from]
			case Queen:
				targets = sliding(from, occupied, directions[:])
			case Rook:
				targets = sliding(from, occupied, directions[:4])
			case Bishop:
				targets = sliding(from, occupied, directions[4:])
			case Knight:
				targets = knightAttacks[from]
			case Pawn:
				targets = pawnAttacks[color>>3][from] & theirs
				if p.EnPassant != 0 && p.Pieces[enemy+Pawn]&bit(p.EnPassant^8) != 0 {
					targets |= pawnAttacks[color>>3][from] & bit(p.EnPassant)
				}
				if !capturesOnly {
					delta := 8 - color*2
					next := from + delta
					if next >= 0 && next < 64 && occupied&bit(next) == 0 {
						targets |= bit(next)
						if (from/8 == 1+5*(color>>3)) && occupied&bit(next+delta) == 0 {
							targets |= bit(next + delta)
						}
					}
				}
			}
			if capturesOnly && kind != Pawn {
				targets &= theirs
			}
			targets &^= ours | p.Pieces[enemy+King]
			for targets != 0 {
				to := takeSquare(&targets)
				m := move{from: from, to: to, piece: piece}
				if kind == Pawn && p.EnPassant != 0 && to == p.EnPassant {
					m.capture, m.ep = enemy+Pawn, true
				} else if theirs&bit(to) != 0 {
					for captured := Pawn; captured < King; captured++ {
						if p.Pieces[enemy+captured]&bit(to) != 0 {
							m.capture = enemy + captured
							break
						}
					}
				}
				if kind == Pawn && (to < 8 || to >= 56) {
					for _, promotion := range [...]int{Queen, Knight, Rook, Bishop} {
						m.promotion = promotion
						dst = append(dst, m)
					}
				} else {
					dst = append(dst, m)
				}
			}
		}
	}
	return dst
}

func (p *Position) hasLegalMove(includeEP bool) bool {
	var buffer [256]move
	for _, m := range p.moves(buffer[:0], false) {
		if includeEP || !m.ep {
			if _, ok := p.play(m); ok {
				return true
			}
		}
	}
	return false
}

// Checkmate reports whether the side to move has been mated.
func (p *Position) Checkmate() bool {
	return p.inCheck(p.turn()) && !p.hasLegalMove(true)
}

// legal checks the table format's board constraints and that the side that
// just moved has not left its king in check.
func (p *Position) legal() bool {
	const backRanks = uint64(0xff000000000000ff)
	if bits.OnesCount64(p.Pieces[King]) != 1 || bits.OnesCount64(p.Pieces[King+8]) != 1 ||
		(p.Pieces[Pawn]|p.Pieces[Pawn+8])&backRanks != 0 || p.EnPassant < 0 || p.EnPassant >= 64 {
		return false
	}
	return !p.inCheck(p.turn() ^ 8)
}
