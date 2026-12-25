package engine

// Search v2 correction history. Entries are int16 in 1/16 cp and move by gravity toward the gap between the search
// result and the corrected static eval. Keys are piece-typed: each piece type's bitboard enters the hash separately,
// so the same squares held by different pieces land in different slots, and White's and Black's non-pawn material
// key two separate tables.

const (
	v2CorrSize  = 16384
	v2CorrShift = 64 - 14
	v2CorrLimit = 8192 // 512 cp
)

// v2CorrPairTable indexes side to move, then the older and newer (piece, to) pairs.
type v2CorrPairTable [2][v2ContPieces][64]v2ContTable

type v2Corr struct {
	pawn     [2][v2CorrSize]int16
	npW      [2][v2CorrSize]int16
	npB      [2][v2CorrSize]int16
	minor    [2][v2CorrSize]int16
	major    [2][v2CorrSize]int16
	cont1    [2][v2ContPieces][64]int16 // keyed by the previous move's (piece, to)
	cont2    [2][v2ContPieces][64]int16 // keyed by the move two plies back
	contPair *v2CorrPairTable           // allocated on the first enabled update with two moves
}

// v2CorrKeys holds one node's correction slots.
type v2CorrKeys struct {
	pawn, npW, npB, minor, major int32
}

func (c *v2Corr) clear() {
	clear(c.pawn[:])
	clear(c.npW[:])
	clear(c.npB[:])
	clear(c.minor[:])
	clear(c.major[:])
	clear(c.cont1[:])
	clear(c.cont2[:])
	if c.contPair != nil {
		clear(c.contPair[:])
	}
}

func v2Mix(a, b uint64) uint64 {
	h := a*0x9fb21c651e98df25 ^ (b+0x6a09e667f3bcc909)*0xd6e8feb86659fd93
	h ^= h >> 32
	h *= 0x94d049bb133111eb
	h ^= h >> 29
	return h
}

func v2CorrIndex(h uint64) int32 { return int32(h >> v2CorrShift) }

func v2CorrKeysOf(b *Bitboard) v2CorrKeys {
	p := &b.pieces
	return v2CorrKeys{
		pawn:  v2CorrIndex(v2Mix(p[WhitePawn], p[BlackPawn])),
		npW:   v2CorrIndex(v2Mix(v2Mix(p[WhiteKnight], p[WhiteBishop]), v2Mix(p[WhiteRook], p[WhiteQueen]^v2KingMix(p[WhiteKing], 1)))),
		npB:   v2CorrIndex(v2Mix(v2Mix(p[BlackKnight], p[BlackBishop]), v2Mix(p[BlackRook], p[BlackQueen]^v2KingMix(p[BlackKing], 1)))),
		minor: v2CorrIndex(v2Mix(v2Mix(p[WhiteKnight], p[BlackKnight]), v2Mix(p[WhiteBishop]^v2KingMix(p[WhiteKing], 3), p[BlackBishop]^v2KingMix(p[BlackKing], 3)))),
		major: v2CorrIndex(v2Mix(v2Mix(p[WhiteRook], p[BlackRook]), v2Mix(p[WhiteQueen]^v2KingMix(p[WhiteKing], 5), p[BlackQueen]^v2KingMix(p[BlackKing], 5)))),
	}
}

// Keep moves, not pointers into the lazy table, across recursive calls.
// fourth is present only when it contributes a distinct pair key.
type v2CorrMoves struct{ latest, second, fourth Move }

func (s *v2State) corrMoves(ply int) v2CorrMoves {
	m := v2CorrMoves{latest: s.fr(ply).move, second: s.fr(ply - 1).move}
	if v2BundlePrune&v2BPairFour == 0 || v2CorrContPair == 0 {
		return m
	}
	for i := 0; i < 4; i++ {
		f := s.fr(ply - i)
		if f.isNull || f.move == EmptyMove {
			return m
		}
	}
	older := s.fr(ply - 3).move
	if older.MovingPiece() != m.second.MovingPiece() || older.Destination() != m.second.Destination() {
		m.fourth = older
	}
	return m
}

func (c *v2Corr) pair(stm Color, older, latest Move) *int16 {
	return &c.contPair[stm][older.MovingPiece()][older.Destination()][latest.MovingPiece()][latest.Destination()]
}

func (c *v2Corr) value(stm Color, k *v2CorrKeys, prev1, prev2 Move) int {
	return c.correction(stm, k, v2CorrMoves{latest: prev1, second: prev2})
}

func (c *v2Corr) correction(stm Color, k *v2CorrKeys, m v2CorrMoves) int {
	pawn, white, black, total, limit := v2CorrPawn, v2CorrNPW, v2CorrNPB, v2CorrContPair, v2CorrMaxCP
	if v2BundlePrune&v2BCorrMix != 0 {
		pawn, white, black, limit = 74, 75, 75, 211
		if total > 0 {
			total = 218
		}
	}
	sum := int64(pawn)*int64(c.pawn[stm][k.pawn]) + int64(white)*int64(c.npW[stm][k.npW]) + int64(black)*int64(c.npB[stm][k.npB]) +
		int64(v2CorrMinor)*int64(c.minor[stm][k.minor]) + int64(v2CorrMajor)*int64(c.major[stm][k.major])
	if a := m.latest; a != EmptyMove {
		sum += int64(v2CorrCont1) * int64(c.cont1[stm][a.MovingPiece()][a.Destination()])
	}
	if b := m.second; b != EmptyMove {
		sum += int64(v2CorrCont2) * int64(c.cont2[stm][b.MovingPiece()][b.Destination()])
	}
	if total > 0 && c.contPair != nil && m.latest != EmptyMove && m.second != EmptyMove {
		if m.fourth != EmptyMove {
			share := total / 4
			sum += int64(share) * int64(*c.pair(stm, m.fourth, m.latest))
			total -= share
		}
		sum += int64(total) * int64(*c.pair(stm, m.second, m.latest))
	}
	return max(-limit, min(limit, int(sum/(1024*16))))
}

func v2CorrGravity(e *int16, step int) {
	mag := step
	if mag < 0 {
		mag = -mag
	}
	v := int(*e)
	v += step - v*mag/v2CorrLimit
	*e = int16(v)
}

// update nudges every table toward diff = searchScore - correctedEval (cp) at depth d.
func (c *v2Corr) update(stm Color, k *v2CorrKeys, prev1, prev2 Move, diff, depth int) {
	c.train(stm, k, v2CorrMoves{latest: prev1, second: prev2}, diff, depth)
}

func (c *v2Corr) train(stm Color, k *v2CorrKeys, m v2CorrMoves, diff, depth int) {
	prev1, prev2 := m.latest, m.second
	step := int(int64(diff) * 16 * int64(depth) / int64(v2CorrUpdDiv))
	step = max(-v2CorrLimit/4, min(v2CorrLimit/4, step))
	s := int(stm)
	v2CorrGravity(&c.pawn[s][k.pawn], step)
	v2CorrGravity(&c.npW[s][k.npW], step)
	v2CorrGravity(&c.npB[s][k.npB], step)
	v2CorrGravity(&c.minor[s][k.minor], step)
	v2CorrGravity(&c.major[s][k.major], step)
	if prev1 != EmptyMove {
		v2CorrGravity(&c.cont1[s][prev1.MovingPiece()][prev1.Destination()], step)
	}
	if prev2 != EmptyMove {
		v2CorrGravity(&c.cont2[s][prev2.MovingPiece()][prev2.Destination()], step)
	}
	if v2CorrContPair > 0 && prev1 != EmptyMove && prev2 != EmptyMove {
		if c.contPair == nil {
			c.contPair = new(v2CorrPairTable)
		}
		v2CorrGravity(c.pair(stm, prev2, prev1), step)
		if m.fourth != EmptyMove {
			v2CorrGravity(c.pair(stm, m.fourth, prev1), step/2)
		}
	}
}

// v2KingMix folds a king bitboard into a correction key by a left shift, so a king on the top ranks adds nothing.
// Rotating instead, which keeps every king square, measured no better (11/30 bisect).
func v2KingMix(k uint64, r int) uint64 {
	return k << uint(r)
}
