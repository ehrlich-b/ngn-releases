package engine

import "math/bits"

// v2ZeroCont stands in for a missing continuation table, so scoring needs no nil checks. It is never written.
var v2ZeroCont v2ContTable

// v2PlainQuietScoring reports whether genScoredQuiets covers the active ordering policy. The other policies keep the
// general path, which is also the test's oracle.
func v2PlainQuietScoring() bool {
	return v2BundleHistory&v2AOrder == 0 && v2ContWeight3 == 0 && v2ContWeight6 == 0 && v2LowPlyWeight == 0 &&
		v2BundlePrune&v2BShortVeto == 0
}

// v2QuietScorer holds what is fixed while one piece type's quiet moves are generated and scored.
type v2QuietScorer struct {
	p                     *v2Picker
	main                  *[64][64][4]int16
	pawn, cont1, cont2    *[64]int16
	cont4                 *[64]int16
	threats, lesser       uint64 // all attacks, and attacks by pieces cheaper than the moving one
	skip, killer, counter Move
	n, change             int // change is the bonus for leaving a lesser attack
}

func v2ContRow(t *v2ContTable, pc Piece) *[64]int16 {
	if t == nil {
		t = &v2ZeroCont
	}
	return &t[pc]
}

// add scores one move of the current piece type and appends it. from and to must match m.
func (g *v2QuietScorer) add(m Move, from, to int) {
	if m == g.skip {
		return
	}
	from &= 63
	to &= 63
	fromBit := int(g.threats>>from) & 1
	h := int(g.main[from][to][(fromBit|int(g.threats>>to&1)<<1)&3]) + int(g.cont1[to]) + int(g.cont2[to]) +
		int(g.pawn[to])/2 + int(g.cont4[to])*v2ContWeight4/1024
	sc := h + (int(g.lesser>>from&1)-int(g.lesser>>to&1))*g.change
	if m == g.killer {
		sc += v2KillerBonus
	} else if m == g.counter {
		sc += v2CounterBonus
	}
	k := g.n & 255
	g.p.moves[k], g.p.scores[k], g.p.hscore[k] = m, int32(sc), int32(h)
	g.n++
}

// from is add for every target of one piece, with what the source square fixes loaded once.
func (g *v2QuietScorer) from(pc Piece, from int, targets uint64) {
	from &= 63
	base := NewMove(Square(from), 0, pc, NoPiece, NoType, 0)
	main, pawn, cont1, cont2, cont4 := &g.main[from], g.pawn, g.cont1, g.cont2, g.cont4
	p, n := g.p, g.n
	threats, lesser, change := g.threats, g.lesser, g.change
	skip, killer, counter := g.skip, g.killer, g.counter
	fromBit := int(threats>>from) & 1
	leaving := int(lesser>>from&1) * change
	for ; targets != 0; targets &= targets - 1 {
		to := bits.TrailingZeros64(targets) & 63
		m := base | Move(uint32(to)<<21)
		if m == skip {
			continue
		}
		h := int(main[to][(fromBit|int(threats>>to&1)<<1)&3]) + int(cont1[to]) + int(cont2[to]) +
			int(pawn[to])/2 + int(cont4[to])*v2ContWeight4/1024
		sc := h + leaving - int(lesser>>to&1)*change
		if m == killer {
			sc += v2KillerBonus
		} else if m == counter {
			sc += v2CounterBonus
		}
		k := n & 255
		p.moves[k], p.scores[k], p.hscore[k] = m, int32(sc), int32(h)
		n++
	}
	g.n = n
}

// genScoredQuiets generates the quiet moves in generateQuietsIntoBuffer's order and scores each as it is written,
// leaving out the hash move when it was already yielded. It needs the threats and v2PlainQuietScoring.
func (s *v2State) genScoredQuiets(p *v2Picker, pos *Position, ply int) int {
	board := &pos.Board
	occupied := board.WhiteOccupancy() | board.BlackOccupancy()
	stm := pos.Turn()
	var offset Piece
	var step int
	var singles, doubles uint64
	if stm == White {
		step = 8
		singles = (board.pieces[WhitePawn] << 8) &^ (occupied | RankMasks[Rank8])
		doubles = (singles & RankMasks[Rank3]) << 8 &^ occupied
	} else {
		offset = BlackPawn - WhitePawn
		step = -8
		singles = (board.pieces[BlackPawn] >> 8) &^ (occupied | RankMasks[Rank1])
		doubles = (singles & RankMasks[Rank6]) >> 8 &^ occupied
	}
	pawnHist := &s.hist.pawn[s.pawnBucket(pos)]
	cont1, cont2, cont4 := s.contAt(ply, 1), s.contAt(ply, 2), s.contAt(ply, 4)
	g := v2QuietScorer{p: p, main: &s.hist.main[stm], threats: p.threats, killer: p.killer, counter: p.counter}
	if p.ttYielded {
		g.skip = p.ttMove
	}
	table := func(pc Piece) {
		g.pawn, g.cont1, g.cont2, g.cont4 = &pawnHist[pc], v2ContRow(cont1, pc), v2ContRow(cont2, pc), v2ContRow(cont4, pc)
	}

	pawn := WhitePawn + offset
	table(pawn)
	base := NewMove(0, 0, pawn, NoPiece, NoType, 0)
	for ; singles != 0; singles &= singles - 1 {
		to := bits.TrailingZeros64(singles)
		from := (to - step) & 63
		g.add(base|Move(uint32(from)<<15)|Move(uint32(to)<<21), from, to)
	}
	for ; doubles != 0; doubles &= doubles - 1 {
		to := bits.TrailingZeros64(doubles)
		from := (to - 2*step) & 63
		g.add(base|Move(uint32(from)<<15)|Move(uint32(to)<<21), from, to)
	}

	knight := WhiteKnight + offset
	table(knight)
	g.lesser, g.change = p.pawnThreat, 7000
	for pieces := board.pieces[knight]; pieces != 0; pieces &= pieces - 1 {
		from := bits.TrailingZeros64(pieces)
		g.from(knight, from, KnightAttacks[from]&^occupied)
	}
	bishop := WhiteBishop + offset
	table(bishop)
	for pieces := board.pieces[bishop]; pieces != 0; pieces &= pieces - 1 {
		from := bits.TrailingZeros64(pieces)
		g.from(bishop, from, GetBishopAttacks(from, occupied)&^occupied)
	}
	rook := WhiteRook + offset
	table(rook)
	g.lesser, g.change = p.minorThr, 9000
	for pieces := board.pieces[rook]; pieces != 0; pieces &= pieces - 1 {
		from := bits.TrailingZeros64(pieces)
		g.from(rook, from, GetRookAttacks(from, occupied)&^occupied)
	}
	queen := WhiteQueen + offset
	table(queen)
	g.lesser, g.change = p.rookThr, 14000
	for pieces := board.pieces[queen]; pieces != 0; pieces &= pieces - 1 {
		from := bits.TrailingZeros64(pieces)
		g.from(queen, from, GetQueenAttacks(from, occupied)&^occupied)
	}
	king := WhiteKing + offset
	if kings := board.pieces[king]; kings != 0 {
		table(king)
		g.lesser, g.change = 0, 0
		from := bits.TrailingZeros64(kings)
		g.from(king, from, KingAttacks[from]&^occupied)
		var castles [4]Move
		for _, m := range castles[:generateCastlesIntoBuffer(pos, king, Square(from), castles[:])] {
			g.add(m, int(m.Source()), int(m.Destination()))
		}
	}
	return g.n
}

// genQuietsGeneral is the general quiet stage: generate, then score and compact in place.
func (s *v2State) genQuietsGeneral(p *v2Picker, pos *Position, ply int) int {
	n := generateQuietsIntoBuffer(pos, p.moves[:])
	history := s.quietHistory(pos, ply)
	mask := v2BundleHistory & v2AOrder
	if mask&v2ASix != 0 && history.contWeight6 == 0 {
		history.cont6 = s.contAt(ply, 6)
	}
	k := 0
	for i := 0; i < n; i++ {
		m := p.moves[i]
		if p.ttYielded && m == p.ttMove {
			continue
		}
		pc, source, target := m.MovingPiece(), m.Source(), m.Destination()
		var short *int32
		if v2BundlePrune&v2BShortVeto != 0 {
			short = &p.short[k]
		}
		h, sc := history.scoreQuiet(p.threats, pc, source, target, mask, short)
		switch pc {
		case WhiteQueen, BlackQueen:
			sc += v2ThreatChange(p.rookThr, source, target) * 14000
		case WhiteRook, BlackRook:
			sc += v2ThreatChange(p.minorThr, source, target) * 9000
		case WhiteKnight, BlackKnight, WhiteBishop, BlackBishop:
			sc += v2ThreatChange(p.pawnThreat, source, target) * 7000
		}
		if m == p.killer {
			sc += v2KillerBonus
		} else if m == p.counter {
			sc += v2CounterBonus
		}
		p.moves[k], p.scores[k], p.hscore[k] = m, int32(sc), int32(h)
		k++
	}
	return k
}
