package engine

import (
	"math"
	"math/bits"
	"slices"
)

// Search v2: a from-scratch principal-variation searcher selected by the SearchV2 option. It reuses ngn's board,
// move generation, evaluator stack, transposition table, node accounting and time manager, and owns its own
// histories, correction history, move picker and per-ply stack.
// Ideas come from published engines, mostly Stockfish. The code and default settings are ngn's own; see NOTICE.

const (
	v2MaxPly  = 120
	v2Off     = 6 // frames[ply+v2Off]; frames below v2Off are pre-root sentinels
	v2Inf     = 31000
	v2NoEval  = -31500
	v2Pickers = 2*v2MaxPly + 32
)

type v2Stage uint8

const (
	v2StageTT v2Stage = iota
	v2StageGenNoisy
	v2StageGoodNoisy
	v2StageGenQuiet
	v2StageQuiet
	v2StageBadNoisy
	v2StageDone
)

// v2Frame is the state that belongs to one ply of the current line.
type v2Frame struct {
	// The fields a neighbouring ply reads come first, within one 64-byte line.
	move        Move         // the move that led to this ply (EmptyMove at the root and after a null move)
	statScore   int32        // history score of that move, set by the parent's main move loop
	cont        *v2ContTable // continuation table of that move, nil if none
	mainHist    *int16       // main-history entry of that move if it was quiet, else nil
	staticEval  int          // corrected static eval, v2NoEval in check
	cutoffs     int          // beta cutoffs at this ply, reset according to V2_CutoffsReset
	priorRed    int          // LMR reduction (1/1024 ply) recorded by the parent, 0 if none
	excluded    Move         // singular-verification exclusion
	killerStore Move
	inCheck     bool
	ttPv        bool
	ttHit       bool
	isNull      bool

	corr      int // the correction applied, cp
	moveCount int // legal moves started by this node
	doubleExt int
	ngp2Eval  ngp2EvalState
}

// v2Picker is one node invocation's move list. Every invocation (including same-ply re-entries such as singular
// verification) takes its own slot from a pool, so no re-entry can clobber an outer move loop.
type v2Picker struct {
	stage      v2Stage
	ttMove     Move
	ttYielded  bool
	killer     Move
	counter    Move
	threats    uint64 // squares the opponent attacks
	pawnThreat uint64 // ... with pawns
	minorThr   uint64 // ... with minors or pawns
	rookThr    uint64 // ... with rooks, minors or pawns
	haveThreat bool
	haveCI     bool
	ci         v2CheckInfo // valid if haveCI
	n, idx     int
	nBad, iBad int
	nQuiets    int
	nNoisy     int
	moves      [256]Move
	scores     [256]int32
	hscore     [256]int32 // history-only part of a quiet's score (pruning and LMR)
	short      [256]int32 // main and the two most recent continuations, frozen with hscore
	bad        [64]Move
	quiets     [64]Move
	noisy      [32]Move
}

type v2State struct {
	hist          v2History
	corr          v2Corr
	frames        [v2MaxPly + v2Off + 4]v2Frame
	pickers       [v2Pickers]v2Picker
	top           int
	nmpMinPly     int
	c8Busy        bool // inside an extra-ply retry or its full-window search
	optimism      [2]int
	rootBest      Move
	partialBest   Move   // last root move to raise alpha in the current iteration, over all aspiration windows
	rootNodes     uint64 // nodes spent under the current best root move
	rootSelection *v2RootSelection
	lastPoll      uint64
	ttRule50      bool
	evalCache     [1 << v2EvalCacheBits]v2EvalEntry
	evalL1        []v2EvalL1

	// Search observations used by tests.
	moveLoopObserver func(ply int)
	lmrProbeObserver func(ply, depth, newDepth, reduced, reduction int)
	searchObserver   func(ply, depth, alpha, beta int)
}

type v2RootSelection struct {
	moves          []Move
	preferred      Move
	additionalPass bool
}

const v2EvalCacheBits = 18

// v2EvalEntry caches one raw static eval by the position's TT key (which includes the halfmove clock when the TT
// is clock-scoped), along with the head outputs, so re-visits skip the evaluator.
type v2EvalEntry struct {
	key        uint64
	eval       int32
	positional int32
}

type v2EvalL1 struct {
	l1   [ngp2L1 - 1]byte
	kind uint8
}

func (s *v2State) checkedStaticEval(pos *Position, info *SearchInfo) int {
	score := info.evaluator.searchStaticEval(pos)
	if v2EvalCheckEnabled {
		info.checkV2Eval(s, pos, score)
	}
	return score
}

func (s *v2State) rawEval(pos *Position, info *SearchInfo, key uint64, state *ngp2EvalState) int {
	index := key & (1<<v2EvalCacheBits - 1)
	e := &s.evalCache[index]
	if e.key != key {
		score := s.checkedStaticEval(pos, info)
		*e = v2EvalEntry{key: key, eval: int32(score)}
		nnue := info.evaluator.ngp2EvalState()
		if nnue != nil {
			e.positional = nnue.positional
		}
		if s.evalL1 != nil {
			side := v2EvalL1{}
			if nnue != nil {
				side = v2EvalL1{l1: nnue.l1, kind: nnue.kind}
			}
			s.evalL1[index] = side
		}
	}
	state.positional = e.positional
	if s.evalL1 != nil {
		state.l1 = s.evalL1[index].l1
		state.kind = s.evalL1[index].kind
	}
	return int(e.eval)
}

func (s *v2State) prepareEvalCache() {
	if v2L1DeltaLMR == 0 {
		s.evalL1 = nil
	} else if s.evalL1 == nil {
		s.evalL1 = make([]v2EvalL1, len(s.evalCache))
		// Previously cached scores have no corresponding L1 data.
		clear(s.evalCache[:])
	}
}

func (h *workerHistory) v2state() *v2State {
	if h.v2 == nil {
		h.v2 = new(v2State)
	}
	return h.v2
}

func (s *v2State) clear() {
	s.c8Busy = false
	s.hist.clear()
	s.corr.clear()
	clear(s.evalCache[:])
	clear(s.evalL1)
	if v2ClearKillers != 0 {
		s.clearKillers()
	}
}

func (s *v2State) clearKillers() {
	for i := range s.frames {
		s.frames[i].killerStore = EmptyMove
	}
}

func b2i(b bool) int {
	if b {
		return 1
	}
	return 0
}

func v2Abs(x int) int {
	if x < 0 {
		return -x
	}
	return x
}

func v2Lsb(x uint64) int { return bits.TrailingZeros64(x) }

func v2Quiet(m Move) bool { return !m.IsCapture() && m.PromoType() == NoType }

func v2HasNonPawn(b *Bitboard, c Color) bool {
	p := &b.pieces
	if c == White {
		return p[WhiteKnight]|p[WhiteBishop]|p[WhiteRook]|p[WhiteQueen] != 0
	}
	return p[BlackKnight]|p[BlackBishop]|p[BlackRook]|p[BlackQueen] != 0
}

func (s *v2State) key(hash uint64, hmc uint8) uint64 {
	return searchTTKey(hash, hmc, s.ttRule50)
}

// poll checks the external stop and the clock. With NodeCountOnce it runs every 1,024 nodes (checkSearchTime then reads
// the clock each call). With legacy accounting the time manager itself reads the clock only every 1,024th call, so poll
// must call it at every node, or the clock would be read about once per million nodes. A final tournament move checks
// on every poll, including in the first root pass.
func (s *v2State) poll(info *SearchInfo) bool {
	if NodeCountOnce != 0 && !info.finalTournamentMove {
		if info.Nodes-s.lastPoll < 1024 {
			return info.Stopped
		}
		s.lastPoll = info.Nodes
	}
	clockActive := info.finalTournamentMove || info.RootDepth > 1 || (s.rootSelection != nil && s.rootSelection.additionalPass)
	if info.shouldStopForControl(NodeCountOnce == 0) || (clockActive && info.checkSearchTime(info.RootDepth, timeCheckActiveSearch)) {
		info.Stopped = true
	}
	return info.Stopped
}

func (s *v2State) fr(ply int) *v2Frame { return &s.frames[ply+v2Off] }

// contAt returns the continuation table of the move k plies back from a node at ply (k=1: the move that led here).
func (s *v2State) contAt(ply, k int) *v2ContTable { return s.frames[ply+v2Off-k+1].cont }

func (s *v2State) pawnBucket(pos *Position) int {
	return v2PawnBucket(v2Mix(pos.Board.pieces[WhitePawn], pos.Board.pieces[BlackPawn]))
}

// ---------------------------------------------------------------------------------------------------------------
// Threats and history scoring.

func v2PawnAttacks(pawns uint64, c Color) uint64 {
	const notA = 0xfefefefefefefefe
	const notH = 0x7f7f7f7f7f7f7f7f
	if c == White {
		return (pawns<<7)&notH | (pawns<<9)&notA
	}
	return (pawns>>7)&notA | (pawns>>9)&notH
}

// squareAttackedBy queries pseudo-legal attacks with both colors' occupancy.
func squareAttackedBy(b *Bitboard, sq Square, attacker Color) bool {
	var base Piece
	pawns := WhitePawnAttackers[sq]
	if attacker == Black {
		base = 6
		pawns = BlackPawnAttackers[sq]
	}
	if pawns&b.pieces[base+WhitePawn] != 0 ||
		KnightAttacks[sq]&b.pieces[base+WhiteKnight] != 0 ||
		KingAttacks[sq]&b.pieces[base+WhiteKing] != 0 {
		return true
	}
	occ := b.occupiedByColor[White] | b.occupiedByColor[Black]
	queens := b.pieces[base+WhiteQueen]
	diagonal := b.pieces[base+WhiteBishop] | queens
	if diagonal != 0 && GetBishopAttacks(int(sq), occ)&diagonal != 0 {
		return true
	}
	straight := b.pieces[base+WhiteRook] | queens
	return straight != 0 && GetRookAttacks(int(sq), occ)&straight != 0
}

func (s *v2State) ensureThreats(p *v2Picker, pos *Position) {
	if p.haveThreat {
		return
	}
	p.haveThreat = true
	b := &pos.Board
	them := pos.Turn().Other()
	occ := b.occupiedByColor[0] | b.occupiedByColor[1]
	var pn, kn, bi, rk, qn, kg Piece
	if them == White {
		pn, kn, bi, rk, qn, kg = WhitePawn, WhiteKnight, WhiteBishop, WhiteRook, WhiteQueen, WhiteKing
	} else {
		pn, kn, bi, rk, qn, kg = BlackPawn, BlackKnight, BlackBishop, BlackRook, BlackQueen, BlackKing
	}
	pawnT := v2PawnAttacks(b.pieces[pn], them)
	minorT := pawnT
	for x := b.pieces[kn]; x != 0; x &= x - 1 {
		minorT |= KnightAttacks[v2Lsb(x)]
	}
	for x := b.pieces[bi]; x != 0; x &= x - 1 {
		minorT |= GetBishopAttacks(v2Lsb(x), occ)
	}
	rookT := minorT
	for x := b.pieces[rk]; x != 0; x &= x - 1 {
		rookT |= GetRookAttacks(v2Lsb(x), occ)
	}
	all := rookT
	for x := b.pieces[qn]; x != 0; x &= x - 1 {
		all |= GetQueenAttacks(v2Lsb(x), occ)
	}
	for x := b.pieces[kg]; x != 0; x &= x - 1 {
		all |= KingAttacks[v2Lsb(x)]
	}
	p.pawnThreat, p.minorThr, p.rookThr, p.threats = pawnT, minorT, rookT, all
}

// A quiet move can expose a new slider attack on its destination only if
// the slider already attacks the vacated origin.
func (p *v2Picker) quietSEESafe(move Move, threshold int) bool {
	return p.haveThreat && threshold <= 0 && v2Quiet(move) && !move.IsCastle() &&
		p.threats&(SquareMask[move.Source()]|SquareMask[move.Destination()]) == 0
}

func (p *v2Picker) skipQuietSEE(move Move, threshold int, diag *s2Diag, depth int) bool {
	if p.quietSEESafe(move, threshold) {
		diag.add(depth, s2QuietSEESafeEligible, 1)
		if v2QuietSEESafeSquares != 0 {
			diag.add(depth, s2QuietSEESafeSkips, 1)
			return true
		}
	}
	return false
}

// lesserThreats returns the picker's pre-move attacks by less valuable piece classes.
func (p *v2Picker) lesserThreats(piece Piece) uint64 {
	switch piece.Type() {
	case Queen:
		return p.rookThr
	case Rook:
		return p.minorThr
	case Bishop, Knight:
		return p.pawnThreat
	default:
		return 0
	}
}

func (p *v2Picker) threatReduction(move Move) int {
	threats := p.lesserThreats(move.MovingPiece())
	into := int((threats >> move.Destination()) & 1)
	away := int((threats >> move.Source()) & 1)
	return into*v2ThreatLMR - away*(v2ThreatLMR/2)
}

func v2HistoryThreatIndex(threats uint64, from, to Square) uint64 {
	return (threats>>from)&1 | ((threats>>to)&1)<<1
}

// mainEntry needs the threats computed.
func (s *v2State) mainEntry(p *v2Picker, stm Color, m Move) *int16 {
	from, to := m.Source(), m.Destination()
	return &s.hist.main[stm][from][to][v2HistoryThreatIndex(p.threats, from, to)]
}

func (s *v2State) mainEntryDirect(pos *Position, stm Color, m Move) *int16 {
	from, to := m.Source(), m.Destination()
	them := stm.Other()
	index := b2i(squareAttackedBy(&pos.Board, from, them)) |
		b2i(squareAttackedBy(&pos.Board, to, them))<<1
	return &s.hist.main[stm][from][to][index]
}

type v2QuietHistory struct {
	main                                    *[64][64][4]int16
	pawn, cont1, cont2, cont3, cont4, cont6 *v2ContTable
	lowPly                                  *v2LowPlyTable
	contWeight3, contWeight4, contWeight6   int
	lowPlyWeight                            int
}

func (s *v2State) quietHistory(pos *Position, ply int) v2QuietHistory {
	h := v2QuietHistory{
		main:         &s.hist.main[pos.Turn()],
		pawn:         &s.hist.pawn[s.pawnBucket(pos)],
		cont1:        s.contAt(ply, 1),
		cont2:        s.contAt(ply, 2),
		cont4:        s.contAt(ply, 4),
		contWeight3:  v2ContWeight3,
		contWeight4:  v2ContWeight4,
		contWeight6:  v2ContWeight6,
		lowPlyWeight: v2LowPlyWeight,
	}
	// SF17 search.cpp: include the ply-3 history alongside the other continuation offsets.
	if h.contWeight3 != 0 {
		h.cont3 = s.contAt(ply, 3)
	}
	if h.contWeight6 != 0 {
		h.cont6 = s.contAt(ply, 6)
	}
	if h.lowPlyWeight != 0 && ply < v2LowPlyCount {
		h.lowPly = &s.hist.lowPly[ply]
	}
	return h
}

func (q *v2QuietHistory) pruneByContinuation(pc Piece, to Square, depth, multiplier int) bool {
	history := int(q.pawn[pc][to])
	if q.cont1 != nil {
		history += int(q.cont1[pc][to])
	}
	if q.cont2 != nil {
		history += int(q.cont2[pc][to])
	}
	return history < -multiplier*depth
}

// score returns the legacy history used by first-move statistics.
func (q *v2QuietHistory) score(threats uint64, pc Piece, from, to Square) int {
	h, _ := q.scores(threats, pc, from, to, 0)
	return h
}

// scores freezes both values from one set of loads. Only the second value
// includes ordering adjustments. Pruning and reductions always use h.
func (q *v2QuietHistory) scores(threats uint64, pc Piece, from, to Square, mask int) (int, int) {
	return q.scoreQuiet(threats, pc, from, to, mask, nil)
}

func (q *v2QuietHistory) scoreQuiet(threats uint64, pc Piece, from, to Square, mask int, short *int32) (int, int) {
	// These two lookups also establish the index bounds for the optional tables.
	main := int(q.main[from][to][v2HistoryThreatIndex(threats, from, to)])
	pawn := int(q.pawn[pc][to])
	h := main
	var reply, four, six int
	if c := q.cont1; c != nil {
		reply = int(c[pc][to])
		h += reply
	}
	if c := q.cont2; c != nil {
		h += int(c[pc][to])
	}
	if short != nil {
		*short = int32(h)
	}
	h += pawn / 2
	if c := q.cont3; c != nil {
		h += int(c[pc][to]) * q.contWeight3 / 1024
	}
	if c := q.cont4; c != nil {
		four = int(c[pc][to])
		h += four * q.contWeight4 / 1024
	}
	if c := q.cont6; c != nil {
		six = int(c[pc][to])
		h += six * q.contWeight6 / 1024
	}
	if q.lowPly != nil {
		h += int(q.lowPly[from][to]) * q.lowPlyWeight / 1024
	}
	if mask == 0 {
		return h, h
	}
	order := h
	if mask&v2AMain != 0 {
		order += main / 2
	}
	if mask&v2AReply != 0 {
		order += reply / 2
	}
	if mask&v2APawn != 0 {
		order += pawn - pawn/2
	}
	if mask&v2AFour != 0 {
		order += four*768/1024 - four*q.contWeight4/1024
	}
	if mask&v2ASix != 0 && q.contWeight6 == 0 {
		order += six * 256 / 1024
	}
	return h, order
}

func v2CapturedType(m Move) int {
	cp := m.CapturedPiece()
	if cp == NoPiece {
		return 0
	}
	return int(cp.Type())
}

func (s *v2State) captHist(m Move) int {
	return int(s.hist.capture[m.MovingPiece()][m.Destination()][v2CapturedType(m)])
}

func (s *v2State) firstMoveStat(p *v2Picker, pos *Position, move Move, ply int) int32 {
	if !v2Quiet(move) {
		return int32(s.captHist(move))
	}
	if move != p.ttMove {
		return p.hscore[p.idx-1]
	}
	s.ensureThreats(p, pos)
	history := s.quietHistory(pos, ply)
	return int32(history.score(p.threats, move.MovingPiece(), move.Source(), move.Destination()))
}

// ---------------------------------------------------------------------------------------------------------------
// Staged move picker.

func (s *v2State) pickerInit(p *v2Picker, f *v2Frame, ttMove Move) {
	p.stage = v2StageTT
	p.ttMove = ttMove
	p.ttYielded = false
	p.haveThreat = false
	p.haveCI = false
	p.n, p.idx, p.nBad, p.iBad = 0, 0, 0, 0
	p.nQuiets, p.nNoisy = 0, 0
	p.killer = f.killerStore
	p.counter = EmptyMove
	if prev := f.move; prev != EmptyMove {
		p.counter = s.hist.counter[prev.MovingPiece()][prev.Destination()]
	}
}

// checkInfo returns the check and pin information of the picker's node, computed on first use. pos must be at the node.
func (p *v2Picker) checkInfo(pos *Position) *v2CheckInfo {
	if !p.haveCI {
		p.ci.set(pos)
		p.haveCI = true
	}
	return &p.ci
}

// v2ThreatChange is positive when the move leaves an attacked square.
func v2ThreatChange(threats uint64, from, to Square) int {
	return int((threats>>from)&1) - int((threats>>to)&1)
}

func (s *v2State) next(p *v2Picker, pos *Position, ply int, skipQuiets bool, skipped *s2Diag, entryDepth int, quietSkipEvent s2DiagEvent) Move {
	for {
		switch p.stage {
		case v2StageTT:
			p.stage = v2StageGenNoisy
			if p.ttMove != EmptyMove && v2TTMovePlayable(pos, p.ttMove) {
				p.ttYielded = true
				return p.ttMove
			}
		case v2StageGenNoisy:
			n := GenerateCapturesIntoBuffer(pos, p.moves[:])
			n += appendQuietPromotions(pos, p.moves[n:])
			k := 0
			for i := 0; i < n; i++ {
				m := p.moves[i]
				if p.ttYielded && m == p.ttMove {
					continue
				}
				sc := v2CaptValueMul*v2PieceValue[v2CapturedType(m)] + s.captHist(m)
				if pt := m.PromoType(); pt != NoType {
					if pt == Queen {
						sc += v2CaptValueMul * 900
					} else {
						sc -= 100000
					}
				}
				p.moves[k], p.scores[k] = m, int32(sc)
				k++
			}
			p.n, p.idx = k, 0
			p.stage = v2StageGoodNoisy
		case v2StageGoodNoisy:
			for p.idx < p.n {
				best := p.idx + v2BestScore(p.scores[p.idx:p.n])
				p.moves[p.idx], p.moves[best] = p.moves[best], p.moves[p.idx]
				p.scores[p.idx], p.scores[best] = p.scores[best], p.scores[p.idx]
				m, sc := p.moves[p.idx], int(p.scores[p.idx])
				p.idx++
				if pt := m.PromoType(); pt == NoType || pt == Queen {
					if seeNonLosingByMVV(m) || seeGe(pos, m, -sc/v2GoodNoisyDiv) {
						return m
					}
				}
				if p.nBad < len(p.bad) {
					p.bad[p.nBad] = m
					p.nBad++
				}
			}
			p.stage = v2StageGenQuiet
		case v2StageGenQuiet:
			if skipQuiets {
				skipped.skipQuietStage(entryDepth, quietSkipEvent, p, pos)
				p.stage = v2StageBadNoisy
				continue
			}
			s.ensureThreats(p, pos)
			if v2PlainQuietScoring() {
				p.n = s.genScoredQuiets(p, pos, ply)
			} else {
				p.n = s.genQuietsGeneral(p, pos, ply)
			}
			p.idx = 0
			p.stage = v2StageQuiet
		case v2StageQuiet:
			if !skipQuiets && p.idx < p.n {
				best := p.idx + v2BestScore(p.scores[p.idx:p.n])
				p.moves[p.idx], p.moves[best] = p.moves[best], p.moves[p.idx]
				p.scores[p.idx], p.scores[best] = p.scores[best], p.scores[p.idx]
				p.hscore[p.idx], p.hscore[best] = p.hscore[best], p.hscore[p.idx]
				if v2BundlePrune&v2BShortVeto != 0 {
					p.short[p.idx], p.short[best] = p.short[best], p.short[p.idx]
				}
				m := p.moves[p.idx]
				p.idx++
				return m
			}
			if skipQuiets {
				skipped.add(entryDepth, quietSkipEvent, uint64(p.n-p.idx))
			}
			p.stage = v2StageBadNoisy
		case v2StageBadNoisy:
			if p.iBad < p.nBad {
				m := p.bad[p.iBad]
				p.iBad++
				return m
			}
			p.stage = v2StageDone
		default:
			return EmptyMove
		}
	}
}

// ---------------------------------------------------------------------------------------------------------------
// History updates.

func (s *v2State) updateQuiet(p *v2Picker, pos *Position, ply int, m Move, bonus int) {
	s.updateQuietWithPolicy(p, pos, ply, m, bonus, 0)
}

func (s *v2State) updateQuietWithPolicy(p *v2Picker, pos *Position, ply int, m Move, bonus, mask int) {
	pc, to := m.MovingPiece(), m.Destination()
	if p.haveThreat {
		v2Gravity(s.mainEntry(p, pos.Turn(), m), bonus)
	} else {
		v2Gravity(s.mainEntryDirect(pos, pos.Turn(), m), bonus)
	}
	s.updateContinuationWithPolicy(ply, m, bonus, true, mask)
	if v2LowPlyWeight != 0 && ply < v2LowPlyCount {
		v2Gravity(&s.hist.lowPly[ply][m.Source()][to], bonus)
	}
	v2Gravity(&s.hist.pawn[s.pawnBucket(pos)][pc][to], bonus)
}

func (s *v2State) updateCont(ply int, m Move, bonus int) {
	s.updateContinuation(ply, m, bonus, v2ContSplit == 3)
}

func (s *v2State) updateContinuation(ply int, m Move, bonus int, includePly4 bool) {
	s.updateContinuationWithPolicy(ply, m, bonus, includePly4, 0)
}

// Lags can share a cell. Apply gravity in lag order, even for aliases.
func (s *v2State) updateContinuationWithPolicy(ply int, m Move, bonus int, includePly4 bool, mask int) {
	pc, to := m.MovingPiece(), m.Destination()
	if c := s.contAt(ply, 1); c != nil {
		v2Gravity(&c[pc][to], bonus)
	}
	if c := s.contAt(ply, 2); c != nil {
		v2Gravity(&c[pc][to], bonus)
	}
	// SF17 search.cpp: update_continuation_histories includes the ply-3 pair at reduced weight.
	if v2ContWeight3 != 0 {
		if c := s.contAt(ply, 3); c != nil {
			v2Gravity(&c[pc][to], bonus*v2ContWeight3/1024)
		}
	}
	if includePly4 {
		if c := s.contAt(ply, 4); c != nil {
			weight := v2ContWeight4
			if mask&v2AFour != 0 {
				weight = 768
			}
			v2Gravity(&c[pc][to], bonus*weight/1024)
		}
	}
	if v2ContWeight6 != 0 || mask&v2ASix != 0 {
		if c := s.contAt(ply, 6); c != nil {
			// An enabled legacy sixth lag owns the full step.
			if v2ContWeight6 == 0 {
				bonus = bonus * 256 / 1024
			}
			v2Gravity(&c[pc][to], bonus)
		}
	}
}

func (s *v2State) updateCapture(m Move, bonus int) {
	v2Gravity(&s.hist.capture[m.MovingPiece()][m.Destination()][v2CapturedType(m)], bonus)
}

// ---------------------------------------------------------------------------------------------------------------
// Main search.

func v2ClampEval(v int) int {
	return max(-MATE_IN_MAX+1, min(MATE_IN_MAX-1, v))
}

func v2LMRNodeReduction(cutNode, improving, ttPV, pvNode bool) int {
	r := v2LRCut*b2i(cutNode) + v2LRImprove*b2i(!improving)
	if ttPV && (!pvNode || v2LMRPVExclusive == 0) {
		r -= v2LRTTPv
	}
	return r - v2LRPV*b2i(pvNode)
}

func v2LMRTTPvBonus(ttPvHit, scoreAboveAlpha, deepEnough, cutNode bool) int {
	if !ttPvHit {
		return 0
	}
	if v2TTPvLMRSplit == 0 {
		return v2LRTTPvGood * b2i(scoreAboveAlpha && deepEnough)
	}
	return 1024 * (b2i(scoreAboveAlpha) + b2i(deepEnough) + b2i(deepEnough && cutNode))
}

func v2PruningDepth(depth, tableReduction, nodeReduction int) int {
	if v2FullLMRDepth != 0 {
		tableReduction += nodeReduction
	}
	return max(0, depth-1-tableReduction/1024)
}

func v2QuietPruningDepth(depth, tableReduction, nodeReduction, hist int) int {
	pruningDepth := v2PruningDepth(depth, tableReduction, nodeReduction)
	if v2LmrDepthHist > 0 {
		pruningDepth = max(0, pruningDepth+hist/v2LmrDepthHist)
	}
	return pruningDepth
}

func (s *v2State) l1Delta(ply int) int {
	if ply < 2 {
		return 0
	}
	current, ancestor := &s.fr(ply).ngp2Eval, &s.fr(ply-2).ngp2Eval
	if current.kind != ngp2Stack || ancestor.kind != ngp2Stack {
		return 0
	}
	delta := 0
	for i, value := range current.l1 {
		delta += v2Abs(int(value) - int(ancestor.l1[i]))
	}
	return delta
}

func v2NNUEAdjustment(spin, value int) int {
	return int(int64(spin) * int64(value) / 256)
}

func v2FDRv2Adjust(r, cutoffs int, noTTMove, isTTMove bool) int {
	if noTTMove {
		r += 2048
	}
	if cutoffs > 2 {
		r += v2LRCutoffs
	}
	if isTTMove {
		r = max(0, r-2048)
	}
	return r
}

func v2RFPMargin(depth, corr, complexity int, improving, opponentWorsening bool) int {
	return v2RFPMarginWithDiscount(depth, corr, complexity, v2RFPImprove*b2i(improving), opponentWorsening)
}

func v2RFPMarginWithDiscount(depth, corr, complexity, discount int, opponentWorsening bool) int {
	return max(0, v2RFPMul*depth-discount-v2RFPWorsen*b2i(opponentWorsening)) +
		v2RFPCorr*v2Abs(corr)/256 + v2NNUEAdjustment(v2ComplexRFP, complexity)
}

func v2Improvement(static, e2, e4 int) (improving bool, discount int) {
	ref := e2
	if ref == v2NoEval {
		ref = e4
	}
	if ref == v2NoEval {
		return true, v2RFPImprove
	}
	g := static - ref
	if v2BundlePrune&v2BRFPTrend != 0 {
		return g > 0, 25 + 96*max(-256, min(256, g))/1024
	}
	return g > 0, v2RFPImprove * b2i(g > 0)
}

func v2NullReduction(depth, surplus int, improving bool) int {
	r := v2NMPBase + depth/v2NMPDiv + min(surplus/v2NMPEvalDiv, v2NMPEvalCap)
	if v2BundlePrune&v2BNullDepth != 0 && !improving {
		return max(1, r-1)
	}
	return r
}

func (p *v2Picker) rejectHistory(hist, depth int, eligible bool) bool {
	if eligible && v2BundlePrune&v2BShortVeto != 0 && v2HistPruneLMR == 0 && depth >= 1 && depth <= 4 {
		return int(p.short[p.idx-1]) < -2560*depth
	}
	return hist < -v2HistPrune*max(1, depth)
}

func v2QuietSEEThreshold(j, hist int, eligible bool) int {
	threshold := -int64(v2SEEQuiet) * int64(j) * int64(j)
	if eligible && v2BundlePrune&v2BQuietSEE != 0 {
		threshold = min(0, threshold-int64(max(-64, min(64, hist/64))))
	}
	return int(max(threshold, int64(math.MinInt)))
}

// v2QuietFutility applies the selected two-tier margin to a prunable quiet.
func v2QuietFutility(mode, staticEval, bestScore, alpha, lmrDepth int, canSkipStage bool) (score int, prune, skipStage bool) {
	margin := 25
	if bestScore < staticEval-25 {
		margin = 70
	}
	value := staticEval + margin + 65*lmrDepth
	if value > alpha {
		return bestScore, false, false
	}
	if mode == 1 && v2Abs(bestScore) < MATE_IN_MAX && v2Abs(value) < MATE_IN_MAX {
		bestScore = max(bestScore, value)
	}
	return bestScore, true, mode == 2 && canSkipStage
}

func v2FutilityMargin(depth, hist, complexity int) int {
	return max(0, v2FutBase+v2FutMul*depth+hist/v2FutHistDiv) + v2NNUEAdjustment(v2ComplexFut, complexity)
}

func (s *v2State) nnueLMRAdjustment(ply, complexity int) int {
	// Bound each contribution independently of the other LMR terms.
	adjustment := max(-2048, min(2048, v2NNUEAdjustment(v2ComplexLMR, complexity)))
	if v2L1DeltaLMR != 0 {
		adjustment += max(-2048, min(2048, v2NNUEAdjustment(v2L1DeltaLMR, s.l1Delta(ply))))
	}
	return adjustment
}

func v2NoisySEEThreshold(depth, tableReduction, nodeReduction, hist int) int {
	if v2NoisySEELmr != 0 {
		depth = max(1, v2PruningDepth(depth, tableReduction, nodeReduction))
	}
	return -v2SEENoisy*depth - hist/v2SEENoisyH
}

func v2LMRWindowReduction(moveCount, alpha, bestScore, staticEval int, pvNode, inCheck bool) int {
	if pvNode {
		return 0
	}
	r := 0
	if v2PostGapLMR != 0 && moveCount >= v2PostGapMinM && bestScore < alpha && v2Abs(bestScore) < MATE_IN_MAX {
		r += min(2048, (alpha-bestScore)*v2PostGapLMR/128)
	}
	if v2WinDistLMR != 0 && !inCheck && staticEval < alpha && v2Abs(staticEval) < MATE_IN_MAX {
		r += min(2048, (alpha-staticEval)*v2WinDistLMR/128)
	}
	return r
}

func v2LMRResearchDepths(newDepth, score, bestScore int) (zwDepth, fullDepth int) {
	zwDepth = newDepth
	if score > bestScore+v2LRDeeper+2*newDepth {
		zwDepth++
	} else if score < bestScore+newDepth {
		zwDepth--
	}
	if v2ReDepthSplit == 0 {
		return zwDepth, zwDepth
	}
	return zwDepth, newDepth
}

func (info *SearchInfo) v2Ordinary(score int) bool {
	return score != v2NoEval && score > -v2Inf && score < v2Inf && !info.v2Decisive(score)
}

// Replace only the credit in the probe. The cached node terms also govern pruning.
func (info *SearchInfo) v2ProbeTTBonus(hit bool, bound NodeType, score, alpha, ttDepth, depth int) int {
	if !hit {
		return 0
	}
	high := (bound == Exact || bound == LowerBound) && score > alpha && info.v2Ordinary(score)
	return 512 * (b2i(high) + b2i(ttDepth >= depth))
}

func v2ProbeTerms(mask, table, row, ordinal, hist, corr, corr0 int, quiet, pv, cut bool) int {
	column := min(ordinal, 63)
	if mask&v2CDepthBase != 0 {
		column = 3
	}
	r := int(v2LMR[table][row][column])
	divisor := v2LRHistQuiet
	if !quiet {
		divisor = v2LRHistNoisy
		if mask&v2CNoisyHist != 0 {
			divisor = 6144
		}
		if mask&v2CNoisyNode != 0 {
			r += 128*b2i(!pv) - 384*b2i(cut)
		}
	}
	r -= hist * 1024 / divisor
	if mask&v2CCorrRelief != 0 {
		return r - min(512, 2200*v2Abs(corr0)/256)
	}
	return r - v2LRCorr*v2Abs(corr)/256
}

func v2ProbeDepth(n, r int, pv, cut, noBest bool) int {
	ceiling := n + 1 + b2i(pv)
	if v2LMRAllNodeCap != 0 {
		ceiling = n + b2i((!pv && cut) || (pv && noBest))
	}
	probe := max(1, min(n-r/1024, ceiling))
	if v2LMRCapNewDepth != 0 {
		probe = min(probe, n)
	}
	return probe
}

// The caller has already checked that a reduced probe beat alpha.
func (s *v2State) retryDepths(info *SearchInfo, mask, n, score, best, ext, ply int) (zw, full int, extra bool) {
	zw, full = v2LMRResearchDepths(n, score, best)
	if mask&(v2CRetryGap|v2CExtraPly) == 0 || !info.v2Ordinary(score) {
		return
	}
	gap := score - best
	if mask&v2CRetryGap != 0 {
		zw = n + b2i(gap > 17) - b2i(gap < 3)
		full = zw
	}
	if mask&v2CExtraPly != 0 && zw == n+1 && gap > 179 && n >= 4 && ext == 0 &&
		ply < 2*info.RootDepth && ply+n+2 < v2MaxPly && !s.c8Busy {
		return n + 2, n + 2, true
	}
	return
}

func v2RetryStep(mask, zw, full, score, alpha, beta int, completed bool) int {
	if mask&v2CRetryCredit != 0 {
		if !completed || (score > alpha && score < beta) {
			return 0
		}
		full = zw
	}
	if score > alpha {
		return v2HistBonus(full)
	}
	return -v2HistMalus(full)
}

func (s *v2State) searchAttempt(pos *Position, info *SearchInfo, depth, ply, alpha, beta int, cut, extra bool) int {
	if !extra {
		return s.search(pos, info, depth, ply, alpha, beta, cut)
	}
	saved := s.c8Busy
	s.c8Busy = true
	score := s.search(pos, info, depth, ply, alpha, beta, cut)
	s.c8Busy = saved
	return score
}

// Event IDs are shared by the tagged counters and the no-op hooks.
type s2DiagEvent int

const (
	s2Entries s2DiagEvent = iota
	s2Children
	s2TTProbes
	s2TTHits
	s2TTCuts
	s2BetaCuts
	s2FirstCuts
	s2RazorTries
	s2RazorHits
	s2RFPTries
	s2RFPHits
	s2NullTries
	s2NullHits
	s2ProbCutTries
	s2ProbCutHits
	s2LMPTries
	s2LMPHits
	s2LMPSkips
	s2FutilityTries
	s2FutilityHits
	s2FutilitySkips
	s2HistoryTries
	s2HistoryHits
	s2QuietSEETries
	s2QuietSEEHits
	s2NoisySEETries
	s2NoisySEEHits
	s2BNFPTries
	s2BNFPHits
	s2GoodNoisyFPTries
	s2GoodNoisyFPHits
	s2GoodCaptFPTries
	s2GoodCaptFPHits
	s2QInCheck
	s2QStandTries
	s2QStandHits
	s2QDeltaTries
	s2QDeltaHits
	s2QSEETries
	s2QSEEHits
	s2QEvasionTries
	s2QEvasionPruned
	s2QEvasionSearched
	s2IIRPVReductions
	s2QuietSEESafeEligible
	s2QuietSEESafeSkips
	s2SingularTries
	s2SingularExtensions
	s2LMRReductionSum
	s2LMRSearches
	s2BNFPSkips
	s2QLateEligible
	s2QLateSkips
	s2LMRExtensionSum
	s2EventCount
)

// v2LegacyIIR applies the ordinary reduction and its shallow PV rule.
func v2LegacyIIR(info *SearchInfo, depth, entryDepth, alpha, beta int, pvNode, root, inCheck bool, ttMove Move, ttDepth int) int {
	if depth >= v2IIRDepth && (ttMove == EmptyMove || ttDepth+4 < depth) {
		return depth - 1
	}
	if v2IIRPVDepth > 0 && depth >= v2IIRPVDepth && depth < v2IIRDepth &&
		pvNode && !root && !inCheck && ttMove == EmptyMove &&
		v2Abs(alpha) < MATE_IN_MAX && v2Abs(beta) < MATE_IN_MAX {
		info.s2diag.add(entryDepth, s2IIRPVReductions, 1)
		return depth - 1
	}
	return depth
}

func v2DepthAfterAlphaRaise(depth, score int, selectedRoot bool) int {
	if !selectedRoot && v2AlphaRaise != 0 && depth > 2 && depth < v2AlphaRaiseMaxD && v2Abs(score) < MATE_IN_MAX {
		return depth - v2AlphaRaiseDrop
	}
	return depth
}

func (s *v2State) search(pos *Position, info *SearchInfo, depth, ply, alpha, beta int, cutNode bool) int {
	return s.searchWithLoss(pos, info, depth, ply, alpha, beta, cutNode, 0)
}

func (s *v2State) searchWithLoss(pos *Position, info *SearchInfo, depth, ply, alpha, beta int, cutNode bool, lost int) int {
	if s.searchObserver != nil {
		s.searchObserver(ply, depth, alpha, beta)
	}
	if depth <= 0 {
		return s.qsearch(pos, info, ply, alpha, beta)
	}
	if info.Stopped || s.poll(info) {
		return 0
	}
	info.s2diag.add(depth, s2Entries, 1)
	root := ply == 0
	if ply > info.SelDepth {
		info.SelDepth = ply
	}
	hash := pos.Hash()
	if !root {
		if score, draw := searchDrawScore(pos, ply, hash, info); draw {
			return score
		}
		if ply >= v2MaxPly || s.top >= v2Pickers {
			if pos.IsInCheck() {
				return 0
			}
			return v2ClampEval(s.checkedStaticEval(pos, info))
		}
		alpha = max(alpha, -MATE_VALUE+ply)
		beta = min(beta, MATE_VALUE-ply-1)
		if alpha >= beta {
			return alpha
		}
	}
	pvNode := beta-alpha > 1
	if v2Cuckoo != 0 && !root && alpha < 0 && s.fr(ply).excluded == EmptyMove && upcomingRepetition(pos, hash, info) != EmptyMove {
		alpha = 0
		if alpha >= beta {
			return alpha
		}
	}
	savedRep := info.RepStackLen
	if savedRep < len(info.RepStack) {
		info.RepStack[savedRep] = hash
		info.RepStackLen = savedRep + 1
	}
	p := &s.pickers[s.top]
	s.top++
	score := s.nodeWithLoss(pos, info, s.fr(ply), p, hash, depth, ply, alpha, beta, root, pvNode, cutNode, savedRep, lost)
	s.top--
	info.RepStackLen = savedRep
	if root && !info.Stopped && info.finalMoveDeadlineReached() {
		info.Stopped = true
	}
	return score
}

func (s *v2State) node(pos *Position, info *SearchInfo, f *v2Frame, p *v2Picker, hash uint64, depth, ply, alpha, beta int, root, pvNode, cutNode bool, savedRep int) int {
	return s.nodeWithLoss(pos, info, f, p, hash, depth, ply, alpha, beta, root, pvNode, cutNode, savedRep, 0)
}

func (s *v2State) nodeWithLoss(pos *Position, info *SearchInfo, f *v2Frame, p *v2Picker, hash uint64, depth, ply, alpha, beta int, root, pvNode, cutNode bool, savedRep int, lost int) int {
	mask := v2BundleDepth // UCI joins active searches before changing the policy.
	entryDepth := depth   // Attribute events to the same bucket as the node entry.
	if v2ClearKillers != 0 {
		s.fr(ply + 2).killerStore = EmptyMove
	}
	stm := pos.Turn()
	inCheck := pos.IsInCheck()
	f.inCheck = inCheck
	// The root has no parent move loop. Select its check context from the cached flag.
	if root && v2ContSplit >= 2 && f.move != EmptyMove {
		f.cont = s.hist.continuation(f.move, inCheck)
	}
	excluded := f.excluded
	key := s.key(hash, pos.HalfMoveClock)

	selectedRoot := root && s.rootSelection != nil
	ttMove, ttScore, ttDepth, ttBound, ttHit := EmptyMove, 0, 0, NodeType(0), false
	if selectedRoot {
		// Root bounds from a different set of moves cannot guide this pass.
		ttMove = s.rootSelection.preferred
		f.ttPv = pvNode
	} else if excluded == EmptyMove {
		info.s2diag.add(entryDepth, s2TTProbes, 1)
		m, sc, d, b, hit, pv := info.tt.Get(key)
		if hit {
			info.s2diag.add(entryDepth, s2TTHits, 1)
			ttMove, ttScore, ttDepth, ttBound, ttHit = m, info.v2ScoreFromTT(sc, ply), int(d), b, true
		}
		f.ttPv = pvNode || (hit && pv)
	}
	f.moveCount, f.ttHit = 0, ttHit
	ttCapture := ttMove != EmptyMove && !v2Quiet(ttMove)

	// Transposition cutoff.
	if !pvNode && ttHit && ttDepth >= depth && pos.HalfMoveClock < 90 &&
		(ttBound == Exact || (ttBound == LowerBound && ttScore >= beta) || (ttBound == UpperBound && ttScore <= alpha)) {
		info.s2diag.add(entryDepth, s2TTCuts, 1)
		if ttMove != EmptyMove && ttScore >= beta && v2Quiet(ttMove) && v2TTMovePlayable(pos, ttMove) {
			p.haveThreat = false
			s.updateQuiet(p, pos, ply, ttMove, v2HistBonus(depth))
		}
		if ttScore >= beta {
			s.penalizePriorMove(ply, depth, true)
		}
		return ttScore
	}
	if v2TTProbCutMargin != 0 && !root && !pvNode && (!inCheck || v2TTPCAll != 0) && ttHit && pos.HalfMoveClock < 90 &&
		(ttBound == LowerBound || ttBound == Exact) && ttDepth >= depth-4 && (ttDepth >= 1 || v2TTPCAll != 0) &&
		v2Abs(beta) < MATE_IN_MAX && !info.v2Decisive(ttScore) && ttScore >= beta+v2TTProbCutMargin {
		info.s2diag.add(entryDepth, s2TTCuts, 1)
		return beta + v2TTProbCutMargin
	}

	tbFloor, tbCeiling := -v2Inf, v2Inf
	if !root && excluded == EmptyMove && info.rootSearch.syzygy.active() {
		if score, bound, ok := info.rootSearch.syzygy.probeNode(pos, depth, ply); ok {
			info.TBHits++
			if bound == Exact || (bound == LowerBound && score >= beta) || (bound == UpperBound && score <= alpha) {
				info.tt.setV2(key, EmptyMove, info.v2ScoreToTT(score, ply), int8(min(depth+6, 127)), bound, f.ttPv)
				return score
			}
			if pvNode {
				if bound == LowerBound {
					tbFloor = score
					alpha = max(alpha, score)
				} else {
					tbCeiling = score
				}
			}
		}
	}

	// Static evaluation.
	prev := s.fr(ply - 1)
	var keys v2CorrKeys
	var corrMoves v2CorrMoves
	var discount int
	corr0 := 0
	eval := v2NoEval
	improving, opponentWorsening := false, false
	if inCheck {
		f.staticEval = v2NoEval
		f.ngp2Eval.positional = 0
		if s.evalL1 != nil {
			f.ngp2Eval.l1 = [ngp2L1 - 1]byte{}
			f.ngp2Eval.kind = 0
		}
	} else if excluded != EmptyMove {
		eval = f.staticEval
	} else {
		keys = v2CorrKeysOf(&pos.Board)
		raw := s.rawEval(pos, info, key, &f.ngp2Eval)
		corrMoves = s.corrMoves(ply)
		f.corr = s.corr.correction(stm, &keys, corrMoves)
		corr0 = f.corr // Keep the original lookup across same-ply verification.
		f.staticEval = v2ClampEval(raw + f.corr + s.optimism[stm])
		eval = f.staticEval
		if ttHit && !info.v2Decisive(ttScore) &&
			(ttBound == Exact || (ttBound == LowerBound && ttScore > eval) || (ttBound == UpperBound && ttScore < eval)) {
			eval = ttScore
		}
	}
	complexity := v2Abs(int(f.ngp2Eval.positional))
	if !inCheck {
		improving, discount = v2Improvement(f.staticEval, s.fr(ply-2).staticEval, s.fr(ply-4).staticEval)
		if prev.staticEval != v2NoEval {
			opponentWorsening = f.staticEval > -prev.staticEval
		}
		// Eval-delta history: the opponent's quiet move that worsened our eval relative to theirs was a good move.
		if excluded == EmptyMove && !root && prev.staticEval != v2NoEval && f.mainHist != nil && !prev.inCheck {
			b := max(-v2EvalHistMax, min(v2EvalHistMax, -(f.staticEval+prev.staticEval)*v2EvalHistMul))
			v2Gravity(f.mainHist, b)
		}
	}
	child := s.fr(ply + 1)
	if v2CutoffsReset == 2 {
		s.fr(ply + 2).cutoffs = 0
	} else {
		child.cutoffs = 0
	}
	child.excluded = EmptyMove
	child.priorRed = 0

	// Only the first probe can supply a loss. TT and tablebase used the issued depth.
	if lost >= 3 && mask&v2CRecover != 0 && v2Hindsight == 0 && depth >= 2 && !pvNode && !root && !inCheck &&
		excluded == EmptyMove && f.staticEval != v2NoEval && prev.staticEval != v2NoEval && f.staticEval+prev.staticEval < 0 {
		depth++
	}

	// Hindsight: a heavily reduced node whose opponent is not worsening gets a ply back; a reduced node whose
	// position turned out calmer than the parent expected gives one up.
	if v2Hindsight != 0 && !inCheck && !root && excluded == EmptyMove && prev.staticEval != v2NoEval {
		if f.priorRed >= 3*1024 && !opponentWorsening {
			depth++
		}
		if f.priorRed >= 2*1024 && depth >= 2 && f.staticEval+prev.staticEval > v2HindsightMargin {
			depth--
		}
	}

	if !pvNode && !inCheck && excluded == EmptyMove {
		// Razoring.
		if depth <= 3 && eval+v2RazorBase+v2RazorQuad*depth*depth < alpha {
			info.s2diag.add(entryDepth, s2RazorTries, 1)
			info.RepStackLen = savedRep
			v := s.qsearch(pos, info, ply, alpha, alpha+1)
			info.RepStackLen = savedRep + 1
			if info.Stopped {
				return 0
			}
			if v < alpha && v2Abs(v) < MATE_IN_MAX {
				info.s2diag.add(entryDepth, s2RazorHits, 1)
				return v
			}
		}
		// Reverse futility.
		if (!f.ttPv || v2RFPTtPvMargin > 0) && depth <= v2RFPDepth && v2Abs(eval) < MATE_IN_MAX && (ttMove == EmptyMove || ttCapture || v2RFPQuietTT != 0) {
			info.s2diag.add(entryDepth, s2RFPTries, 1)
			margin := v2RFPMarginWithDiscount(depth, f.corr, complexity, discount, opponentWorsening)
			if f.ttPv {
				margin += v2RFPTtPvMargin
			}
			if v2ParentStatPrune != 0 {
				margin += int(f.statScore) / v2ParentStatDiv
			}
			if v2RFPCutMiss != 0 && cutNode && !ttHit {
				margin = margin * 85 / 122
			}
			if eval >= beta && eval-margin >= beta {
				info.s2diag.add(entryDepth, s2RFPHits, 1)
				if v2RFPReturn3 != 0 {
					return beta + (eval-beta)/3
				}
				return (eval + beta) / 2
			}
		}
		// Null move.
		if (cutNode || v2NMPAllNodes != 0) && !f.isNull && eval >= beta && f.staticEval >= beta-v2NMPStatMul*depth+v2NMPStatBase &&
			ply >= s.nmpMinPly && v2Abs(beta) < MATE_IN_MAX && v2HasNonPawn(&pos.Board, stm) &&
			(v2ParentStatPrune == 0 || f.statScore < v2HistLimit/2) {
			r := v2NullReduction(depth, eval-beta, improving)
			if !info.startChild() {
				info.Stopped = true
				return 0
			}
			info.s2diag.add(entryDepth, s2Children, 1)
			info.s2diag.add(entryDepth, s2NullTries, 1)
			en := info.evaluator.mustPrepareNull(pos)
			oldEP := pos.MakeNullMove()
			s.prefetchChild(info.tt, s.key(pos.Hash(), pos.HalfMoveClock))
			info.evaluator.mustPushMadeNull(pos, en, oldEP)
			child.move, child.cont, child.mainHist, child.isNull, child.doubleExt = EmptyMove, nil, nil, true, f.doubleExt
			child.statScore = 0
			savedCuckooStart := info.cuckooStart
			if v2Cuckoo != 0 {
				info.cuckooStart = info.RepStackLen
			}
			v := -s.search(pos, info, depth-r, ply+1, -beta, -beta+1, false)
			info.cuckooStart = savedCuckooStart
			info.evaluator.mustPop()
			pos.UnMakeNullMove(oldEP)
			child.isNull = false
			if info.Stopped {
				return 0
			}
			if v >= beta && v < MATE_IN_MAX {
				if s.nmpMinPly != 0 || depth < v2NMPVerify {
					info.s2diag.add(entryDepth, s2NullHits, 1)
					return v
				}
				s.nmpMinPly = ply + (depth-r)*v2NMPVerifyFrac/16
				info.RepStackLen = savedRep
				w := s.search(pos, info, depth-r, ply, beta-1, beta, false)
				info.RepStackLen = savedRep + 1
				s.nmpMinPly = 0
				if info.Stopped {
					return 0
				}
				if w >= beta {
					info.s2diag.add(entryDepth, s2NullHits, 1)
					return v
				}
			}
		}
	}

	earlyIIR := v2IIRPVDrop != 0 || v2IIRCutMode != 0
	if earlyIIR && !selectedRoot && excluded == EmptyMove {
		if pvNode {
			if v2IIRPVDrop == 0 {
				depth = v2LegacyIIR(info, depth, entryDepth, alpha, beta, pvNode, root, inCheck, ttMove, ttDepth)
			} else if ttMove == EmptyMove {
				depth -= v2IIRPVDrop
				info.s2diag.add(entryDepth, s2IIRPVReductions, 1)
				if depth <= 0 {
					// Quiescence enters this position afresh, without its search frame on the stacks.
					info.RepStackLen = savedRep
					s.top--
					score := s.qsearch(pos, info, ply, alpha, beta)
					s.top++
					return score
				}
			}
		} else if v2IIRCutMode != 0 && cutNode && depth >= 7 && (ttMove == EmptyMove || ttBound == UpperBound) {
			depth -= 1 + b2i(ttMove == EmptyMove)
		}
	}

	if !pvNode && !inCheck && excluded == EmptyMove {
		// ProbCut.
		plan, attempt := v2PlanProbCut(depth, beta, f.staticEval, improving, cutNode, ttMove, ttHit, ttDepth, ttScore)
		if attempt {
			info.s2diag.add(entryDepth, s2ProbCutTries, 1)
			v, ok := s.runProbCut(pos, info, f, p, key, entryDepth, ply, plan, cutNode)
			if ok {
				info.s2diag.add(entryDepth, s2ProbCutHits, 1)
				return v
			}
			if info.Stopped {
				return 0
			}
		}
	}

	// Keep legacy IIR after ProbCut when both options are off.
	if !earlyIIR && !selectedRoot && excluded == EmptyMove && (pvNode || cutNode) {
		depth = v2LegacyIIR(info, depth, entryDepth, alpha, beta, pvNode, root, inCheck, ttMove, ttDepth)
	}
	if mask&v2CAllIIR != 0 && !earlyIIR && !selectedRoot && excluded == EmptyMove &&
		!root && !inCheck && !pvNode && !cutNode && !ttHit && depth >= 4 {
		depth--
	}
	origDepth := depth

	s.pickerInit(p, f, ttMove)
	alphaOrig := alpha
	bestScore, bestMove := tbFloor, EmptyMove
	moveCount := 0
	skipQuiets := false
	quietSkipEvent := s2LMPSkips
	nonPawn := v2HasNonPawn(&pos.Board, stm)
	if v2CutoffsReset == 1 {
		child.cutoffs = 0
	}
	if s.moveLoopObserver != nil {
		s.moveLoopObserver(ply)
	}
	lmrBase := v2LMRNodeReduction(cutNode, improving, f.ttPv, pvNode)
	lmrTTCapture := v2LRTTCapture * b2i(ttCapture)
	ttPvHit := f.ttPv && ttHit
	noTTMove := ttMove == EmptyMove && (excluded == EmptyMove || v2SingularTT == 0)
	lmrNode := lmrBase - v2LMRTTPvBonus(ttPvHit, ttScore > alpha, ttDepth >= depth, cutNode)
	lmrQuiet := lmrNode + lmrTTCapture
	lmrNNUE := s.nnueLMRAdjustment(ply, complexity)
	lmrUpperTT := v2LMRUpperTT * b2i(!pvNode && ttHit && ttBound == UpperBound && ttScore <= alpha)
	for {
		move := s.next(p, pos, ply, skipQuiets, &info.s2diag, entryDepth, quietSkipEvent)
		if move == EmptyMove {
			break
		}
		if move == excluded || (selectedRoot && !slices.Contains(s.rootSelection.moves, move)) {
			continue
		}
		if move.IsCastle() && !isLegalCastle(pos, move) {
			continue
		}
		quiet := v2Quiet(move)
		// Pruning and late move reductions only use history after a legal move was searched.
		hist := 0
		if moveCount != 0 {
			if quiet {
				// The only quiet move outside the quiet stage is the first TT move.
				hist = int(p.hscore[p.idx-1])
			} else {
				hist = s.captHist(move)
			}
		}
		dm := min(depth, 63)

		checkQuiet := false
		// A tablebase floor is a score without a move: pruning must wait until one legal move has been searched.
		pruneMoves := !root && bestScore > -MATE_IN_MAX && nonPawn && (moveCount > 0 || tbFloor == -v2Inf)
		if quiet && (v2SafeCheckOnly != 0 || (pruneMoves && move != p.ttMove)) {
			checkQuiet = p.checkInfo(pos).givesCheck(&pos.Board, move)
		}
		checkedQuietSEE := checkQuiet && v2SafeCheckOnly != 0
		unsafeQuietCheck := checkedQuietSEE && !seeGe(pos, move, 0)

		// Move-loop pruning.
		if pruneMoves {
			lmpLimit := v2LMPBase + depth*depth*v2LMPQuad/16
			if !improving {
				lmpLimit = lmpLimit * v2LMPNotImp / 16
			}
			if s2DiagEnabled && !skipQuiets {
				info.s2diag.add(entryDepth, s2LMPTries, 1)
				if moveCount >= lmpLimit {
					info.s2diag.add(entryDepth, s2LMPHits, 1)
				}
			}
			if moveCount >= lmpLimit {
				skipQuiets = true
			}
			if quiet {
				lmrDepth := v2QuietPruningDepth(depth, int(v2LMR[0][dm][min(moveCount+1, 63)]), lmrQuiet, hist)
				prunableQuiet := move != p.ttMove && !checkQuiet
				eligible := prunableQuiet && !inCheck && moveCount > 0 && p.stage == v2StageQuiet
				if prunableQuiet || (move != p.ttMove && unsafeQuietCheck) {
					if skipQuiets {
						info.s2diag.add(entryDepth, quietSkipEvent, 1)
						continue
					}
					if !inCheck && lmrDepth <= v2FutDepth {
						info.s2diag.add(entryDepth, s2FutilityTries, 1)
						canSkipStage := v2KillerFutSkip == 0 || (move != p.killer && move != p.counter)
						var futile, skipStage bool
						if v2QuietFutV2 == 0 {
							futile = eval+v2FutilityMargin(lmrDepth, hist, complexity) <= alpha
							skipStage = canSkipStage
						} else {
							bestScore, futile, skipStage = v2QuietFutility(v2QuietFutV2, f.staticEval, bestScore, alpha, lmrDepth, canSkipStage)
						}
						if futile {
							info.s2diag.add(entryDepth, s2FutilityHits, 1)
							info.s2diag.add(entryDepth, s2FutilitySkips, 1)
							if skipStage {
								skipQuiets = true
								quietSkipEvent = s2FutilitySkips
							}
							continue
						}
					}
				}
				if v2HistPruneLMR == 0 || prunableQuiet {
					if v2ContHistPrune != 0 {
						info.s2diag.add(entryDepth, s2HistoryTries, 1)
						history := s.quietHistory(pos, ply)
						if history.pruneByContinuation(move.MovingPiece(), move.Destination(), depth, v2ContHistPruneMul) {
							info.s2diag.add(entryDepth, s2HistoryHits, 1)
							continue
						}
					} else {
						histPruneDepth := depth
						if v2HistPruneLMR != 0 {
							histPruneDepth = lmrDepth
						}
						if histPruneDepth <= v2HistPruneD {
							info.s2diag.add(entryDepth, s2HistoryTries, 1)
							if p.rejectHistory(hist, histPruneDepth, eligible) {
								info.s2diag.add(entryDepth, s2HistoryHits, 1)
								continue
							}
						}
					}
				}
				seeThreshold := v2QuietSEEThreshold(lmrDepth, hist, eligible)
				// A safe check already passed SEE at zero, which also
				// proves it at any nonpositive pruning threshold.
				if !checkedQuietSEE || unsafeQuietCheck {
					info.s2diag.add(entryDepth, s2QuietSEETries, 1)
					skipped := (s2DiagEnabled || v2QuietSEESafeSquares != 0) &&
						p.skipQuietSEE(move, seeThreshold, &info.s2diag, entryDepth)
					if !skipped && !seeGe(pos, move, seeThreshold) {
						info.s2diag.add(entryDepth, s2QuietSEEHits, 1)
						continue
					}
				}
			} else {
				// Bad-noisy futility: the first futile losing capture ends the move loop. Skipping one capture at a
				// time and guarding promotions and checks measured worse at 20k nodes (11/30 bisect).
				if (p.stage == v2StageDone || p.stage == v2StageBadNoisy) && !inCheck && depth <= v2BNFPDepth {
					info.s2diag.add(entryDepth, s2BNFPTries, 1)
					if eval+v2PieceValue[v2CapturedType(move)]+v2BNFPBase+v2BNFPMul*depth <= alpha {
						info.s2diag.add(entryDepth, s2BNFPHits, 1)
						if s2DiagEnabled {
							// The picker already advanced past the triggering move.
							info.s2diag.add(entryDepth, s2BNFPSkips, uint64(1+p.nBad-p.iBad))
						}
						break
					}
				}
				if v2GoodNoisyFP != 0 && p.stage == v2StageGoodNoisy && move.IsCapture() && !inCheck {
					info.s2diag.add(entryDepth, s2GoodNoisyFPTries, 1)
					lmrDepth := v2PruningDepth(depth, int(v2LMR[1][dm][min(moveCount+1, 63)]), lmrNode)
					if lmrDepth <= 6 && eval+v2PieceValue[v2CapturedType(move)]+v2BNFPBase+v2BNFPMul*lmrDepth <= alpha &&
						!p.checkInfo(pos).givesCheck(&pos.Board, move) {
						info.s2diag.add(entryDepth, s2GoodNoisyFPHits, 1)
						continue
					}
				}
				if v2GoodCaptFP != 0 && !pvNode && !inCheck && p.stage == v2StageGoodNoisy &&
					move.IsCapture() && move.PromoType() == NoType {
					info.s2diag.add(entryDepth, s2GoodCaptFPTries, 1)
					lmrDepth := v2PruningDepth(depth, int(v2LMR[1][dm][min(moveCount+1, 63)]), lmrNode)
					if lmrDepth <= 6 && eval+v2PieceValue[v2CapturedType(move)]+v2GoodCaptFP+180*lmrDepth+hist/16 <= alpha &&
						!p.checkInfo(pos).givesCheck(&pos.Board, move) {
						info.s2diag.add(entryDepth, s2GoodCaptFPHits, 1)
						continue
					}
				}
				if !seeNonLosingByMVV(move) {
					info.s2diag.add(entryDepth, s2NoisySEETries, 1)
					if !seeGe(pos, move, v2NoisySEEThreshold(depth, int(v2LMR[1][dm][min(moveCount+1, 63)]), lmrNode, hist)) {
						info.s2diag.add(entryDepth, s2NoisySEEHits, 1)
						continue
					}
				}
			}
		}

		// Singular extension.
		ext := 0
		seDepth := v2SEDepth
		if v2SEv2 != 0 {
			seDepth = 4 + b2i(f.ttPv)
		}
		if !root && depth >= seDepth && move == ttMove && excluded == EmptyMove && (ttBound == LowerBound || ttBound == Exact) &&
			ttDepth >= depth-3 && !info.v2Decisive(ttScore) && ply < 2*info.RootDepth {
			margin := v2SEMargin
			if v2SEv2 != 0 {
				margin = v2SEv2Margin + v2SEv2TTPvMargin*b2i(f.ttPv && !pvNode)
			}
			if s2DiagEnabled {
				info.s2diag.add(entryDepth, s2SingularTries, 1)
			}
			sBeta := ttScore - margin*depth/64
			f.excluded = move
			info.RepStackLen = savedRep
			v := s.search(pos, info, (depth-1)/2, ply, sBeta-1, sBeta, cutNode)
			info.RepStackLen = savedRep + 1
			f.excluded = EmptyMove
			f.moveCount, f.ttHit = moveCount, ttHit
			if info.Stopped {
				return 0
			}
			if v < sBeta {
				if s2DiagEnabled {
					info.s2diag.add(entryDepth, s2SingularExtensions, 1)
				}
				ext = 1
				if !pvNode && v < sBeta-v2SEDouble && f.doubleExt < v2SEMaxDbl {
					ext = 2
					if quiet && v < sBeta-v2SETriple {
						ext = 3
					}
				}
				if v2SEv2 != 0 && !pvNode && depth < 16 {
					depth++
				}
			} else if v2SEv2 != 0 {
				switch {
				case v >= beta && v2Abs(v) < MATE_IN_MAX:
					return v
				case ttScore >= beta:
					ext = -3
				case cutNode:
					ext = -2
				case ttScore <= alpha:
					ext = -1
				}
			} else if sBeta >= beta {
				return sBeta
			} else if ttScore >= beta || cutNode {
				ext = -2
			} else if ttScore <= alpha {
				ext = -1
			}
		}

		// A quiet TT move can precede generation of the parent threat map.
		var mainHist *int16
		if quiet && !p.haveThreat {
			mainHist = s.mainEntryDirect(pos, stm, move)
		}
		if v2ParentStatPrune != 0 || v2HistFeedback != 0 {
			child.statScore = int32(hist)
			if moveCount == 0 {
				child.statScore = s.firstMoveStat(p, pos, move, ply)
			}
		}

		fdrEligible := v2FullDepthRed != 0 && !root && !inCheck && excluded == EmptyMove
		if v2FDRv2 != 0 && fdrEligible && moveCount == 0 && !pvNode && depth-1+ext > 0 {
			// Read the first move's history while the parent position is still available.
			hist = int(s.firstMoveStat(p, pos, move, ply))
		}

		// Make the move.
		compact := info.evaluator.compactMoves()
		var em workerEvalMove
		if !compact {
			em = info.evaluator.mustPrepareMove(pos, move)
		}
		undo, givesCheck, ok := pos.makeV2Move(move, p.checkInfo(pos), inCheck)
		if !ok {
			continue
		}
		s.prefetchChild(info.tt, s.key(pos.Hash(), pos.HalfMoveClock))
		nodesBeforeChild := info.Nodes
		if !info.startChild() {
			pos.unmakeV2Move(move, undo)
			info.Stopped = true
			return 0
		}
		info.s2diag.add(entryDepth, s2Children, 1)
		if compact {
			info.evaluator.pushCompactMove(pos, move)
		} else {
			info.evaluator.mustPushMadeMove(pos, em, move, undo.tag, undo.ep, undo.clock)
		}
		moveCount++
		f.moveCount = moveCount
		child.move, child.cont, child.isNull = move, s.hist.continuation(move, givesCheck), false
		child.mainHist = mainHist
		if quiet {
			if p.haveThreat {
				child.mainHist = s.mainEntry(p, stm, move)
			}
			if p.nQuiets < len(p.quiets) {
				p.quiets[p.nQuiets] = move
				p.nQuiets++
			}
		} else if p.nNoisy < len(p.noisy) {
			p.noisy[p.nNoisy] = move
			p.nNoisy++
		}
		child.doubleExt = f.doubleExt + b2i(ext >= 2)
		nodesBefore := info.Nodes
		n := depth - 1 + ext
		newDepth, extra := n, false

		score := 0
		// A negative SEv2 extension can send the child straight to qsearch.
		seReachesQsearch := v2SEv2 != 0 && ext < 0 && newDepth <= 0
		if !selectedRoot && depth >= 2 && moveCount > 1+b2i(root) && !seReachesQsearch {
			policy := 0
			if mask != 0 && !root && !inCheck && excluded == EmptyMove && n >= 1 && info.v2Ordinary(bestScore) && info.v2Ordinary(alpha) {
				policy = mask
			}
			r := lmrNode
			if quiet {
				r = lmrQuiet
			}
			table := b2i(!quiet)
			if v2BadNoisyLMR != 0 && p.stage == v2StageBadNoisy && move.IsCapture() {
				table = 0
			}
			if policy&v2CTTPV != 0 {
				r += lmrBase - lmrNode - info.v2ProbeTTBonus(ttPvHit, ttBound, ttScore, alpha, ttDepth, depth)
			}
			r += v2ProbeTerms(policy, table, dm, moveCount, hist, f.corr, corr0, quiet, pvNode, cutNode) + lmrUpperTT
			if cutNode && noTTMove {
				r += v2LMRCutNoTT
			}
			if givesCheck && !unsafeQuietCheck {
				r -= v2LRCheck
			}
			if child.cutoffs > 2 {
				r += v2LRCutoffs
			}
			if quiet {
				if v2ThreatLMR != 0 {
					r += p.threatReduction(move)
				}
				if v2ThreatLMRInto != 0 {
					threats := p.lesserThreats(move.MovingPiece())
					r += int((threats>>move.Destination())&1) * v2ThreatLMRInto
				}
			}
			if v2PostGapLMR != 0 || v2WinDistLMR != 0 {
				r += v2LMRWindowReduction(moveCount, alpha, bestScore, f.staticEval, pvNode, inCheck)
			}
			r -= lmrNNUE
			reduced := v2ProbeDepth(n, r, pvNode, cutNode, bestMove == EmptyMove)
			probeLoss := 0
			if policy&v2CRecover != 0 && v2Hindsight == 0 {
				probeLoss = max(0, n-reduced)
			}
			if v2PriorRedActual != 0 {
				child.priorRed = max(0, (newDepth-reduced)*1024)
			} else {
				child.priorRed = max(0, r)
			}
			if s.lmrProbeObserver != nil {
				s.lmrProbeObserver(ply, depth, newDepth, reduced, r)
			}
			if s2DiagEnabled {
				info.s2diag.add(entryDepth, s2LMRSearches, 1)
				info.s2diag.add(entryDepth, s2LMRReductionSum, uint64(max(0, n-reduced)))
				info.s2diag.add(entryDepth, s2LMRExtensionSum, uint64(max(0, reduced-n)))
			}
			score = -s.searchWithLoss(pos, info, reduced, ply+1, -alpha-1, -alpha, true, probeLoss)
			child.priorRed = 0
			if score > alpha && reduced < n && !info.Stopped {
				var zwDepth int
				zwDepth, newDepth, extra = s.retryDepths(info, policy, n, score, bestScore, ext, ply)
				completed := false
				if reduced < zwDepth {
					score = -s.searchAttempt(pos, info, zwDepth, ply+1, -alpha-1, -alpha, !cutNode, extra)
					completed = !info.Stopped
				}
				if quiet && !info.Stopped {
					if step := v2RetryStep(policy, zwDepth, newDepth, score, alpha, beta, completed); step != 0 {
						s.updateCont(ply, move, step)
					}
				}
			}
		} else if !pvNode || moveCount > 1 {
			d := newDepth
			fdrEligible = fdrEligible && !givesCheck
			useFDRv2 := v2FDRv2 != 0 && fdrEligible && d > 0
			if !useFDRv2 && v2LRNoTTCutRed != 0 && cutNode && noTTMove && d > 1 {
				d--
			} else if useFDRv2 || (fdrEligible && d > 1) {
				r := lmrNode + int(v2LMR[b2i(!quiet)][dm][min(moveCount, 63)]) + lmrUpperTT - lmrNNUE
				if quiet {
					r += lmrTTCapture - hist*1024/v2LRHistQuiet
				} else {
					r -= hist * 1024 / v2LRHistNoisy
				}
				if useFDRv2 {
					r = v2FDRv2Adjust(r, child.cutoffs, ttMove == EmptyMove, move == ttMove)
				} else if ttMove == EmptyMove {
					r += 2048
				}
				if r >= v2FullDepthRed {
					d--
				}
			}
			score = -s.search(pos, info, d, ply+1, -alpha-1, -alpha, !cutNode)
		}
		if pvNode && !info.Stopped && (moveCount == 1 || score > alpha) {
			if v2IIRPVDrop != 0 && move == ttMove && ply <= 2*info.RootDepth {
				newDepth = max(newDepth, 1)
			}
			score = -s.searchAttempt(pos, info, newDepth, ply+1, -beta, -alpha, false, extra)
		}
		info.evaluator.mustPop()
		pos.unmakeV2Move(move, undo)
		if info.Stopped {
			return 0
		}
		if !info.countLegacyNode() {
			info.Stopped = true
			return 0
		}
		if root && info.rootMoveNodes != nil {
			info.rootMoveNodes[move] += info.Nodes - nodesBeforeChild
		}

		if score > bestScore {
			bestScore = score
			if score > alpha {
				bestMove = move
				if root {
					s.rootBest = move
					s.rootNodes = info.Nodes - nodesBefore
				}
				if score >= beta {
					info.s2diag.add(entryDepth, s2BetaCuts, 1)
					if s2DiagEnabled && moveCount == 1 {
						info.s2diag.add(entryDepth, s2FirstCuts, 1)
					}
					f.cutoffs++
					break
				}
				alpha = score
				depth = v2DepthAfterAlphaRaise(depth, score, selectedRoot)
				// An alpha raise can change both criteria for the good TT-PV bonus.
				lmrNode = lmrBase - v2LMRTTPvBonus(ttPvHit, ttScore > alpha, ttDepth >= depth, cutNode)
				lmrQuiet = lmrNode + lmrTTCapture
			}
		}
	}

	if moveCount == 0 {
		if excluded != EmptyMove {
			return alpha
		}
		if inCheck {
			return -MATE_VALUE + ply
		}
		return 0
	}

	bestScore = min(bestScore, tbCeiling)
	s.updateNodeHistories(pos, p, ply, origDepth, alphaOrig, beta, bestScore, bestMove, ttMove, pvNode, cutNode)

	// Fail-medium: pull a non-PV cutoff score toward beta, weighting beta by v2FailMediumW/16 plies of depth.
	if !pvNode && bestScore >= beta && v2FailMedium != 0 && origDepth > 2 && !info.v2Decisive(bestScore) && !info.v2Decisive(beta) {
		bestScore = (bestScore*origDepth*16 + beta*v2FailMediumW) / (origDepth*16 + v2FailMediumW)
	}

	if excluded == EmptyMove && !selectedRoot {
		bound := Exact
		if bestScore >= beta {
			bound = LowerBound
		} else if bestScore <= alphaOrig {
			bound = UpperBound
			if v2FailLowTTPv != 0 && !root && origDepth > 3 {
				f.ttPv = f.ttPv || prev.ttPv
			}
		}
		info.tt.setV2(key, bestMove, info.v2ScoreToTT(bestScore, ply), int8(min(origDepth, 127)), bound, f.ttPv)
		if !inCheck && (bestMove == EmptyMove || v2Quiet(bestMove)) && !info.v2Decisive(bestScore) &&
			!(bound == LowerBound && bestScore <= f.staticEval) && !(bound == UpperBound && bestScore >= f.staticEval) {
			s.corr.train(stm, &keys, corrMoves, bestScore-f.staticEval, origDepth)
		}
	}
	return bestScore
}

// v2ProbCutCaptureBound bounds the initial SEE gain of any capture.
func v2ProbCutCaptureBound(pos *Position) int {
	ownPawn, enemyPawn, promotionRank := WhitePawn, BlackPawn, Rank7
	if pos.Turn() == Black {
		ownPawn, enemyPawn, promotionRank = BlackPawn, WhitePawn, Rank2
	}

	// In a legal position the opposing king cannot be captured. The other
	// pieces are ordered by increasing SEE weight, with the queen last.
	gain := 0
	for victim := enemyPawn + Piece(Queen-Pawn); victim >= enemyPawn; victim-- {
		if pos.Board.PieceOccupancy(victim) != 0 {
			gain = int(victim.seeWeight())
			break
		}
	}
	if pos.Board.PieceOccupancy(ownPawn)&RankMasks[promotionRank] != 0 {
		gain += int(WhiteQueen.seeWeight() - WhitePawn.seeWeight())
	}
	return gain
}

// A single plan ties the parent veto and lower-bound depth to the
// confirmation actually requested, before any late IIR reduction.
type v2PCPlan struct{ target, threshold, confirm, store int }

func v2PlanProbCut(depth, beta, static int, improving, cutNode bool, ttMove Move, ttHit bool, ttDepth, ttScore int) (v2PCPlan, bool) {
	mask := v2BundlePrune
	focus := cutNode && (ttMove == EmptyMove || !v2Quiet(ttMove))
	extra := mask&v2BPCFour != 0 && v2PCDepth == 5 && depth == 4 && improving && focus
	if (depth < v2PCDepth && !extra) || (mask&v2BPCFocus != 0 && !focus) || v2Abs(beta) >= MATE_IN_MAX {
		return v2PCPlan{}, false
	}
	target := beta + v2PCMargin - v2PCImprove*b2i(improving)
	plan := v2PCPlan{target: target, threshold: target - static, confirm: depth - 4, store: depth - 3}
	if mask&(v2BPCFour|v2BPCImprove) != 0 {
		plan.confirm = max(1, plan.confirm-b2i(mask&v2BPCImprove != 0 && improving))
		plan.store = plan.confirm + 1
	}
	if mask&v2BPCFloor != 0 {
		plan.threshold = max(0, plan.threshold)
	}
	return plan, !(ttHit && ttDepth >= plan.store && ttScore < target)
}

// probCut retains the original direct probe for callers without node context.
func (s *v2State) probCut(pos *Position, info *SearchInfo, f *v2Frame, p *v2Picker, key uint64, depth, entryDepth, ply, pcBeta int, cutNode bool) (int, bool) {
	plan := v2PCPlan{target: pcBeta, threshold: pcBeta - f.staticEval, confirm: depth - 4, store: depth - 3}
	return s.runProbCut(pos, info, f, p, key, entryDepth, ply, plan, cutNode)
}

func (s *v2State) runProbCut(pos *Position, info *SearchInfo, f *v2Frame, p *v2Picker, key uint64, entryDepth, ply int, plan v2PCPlan, cutNode bool) (int, bool) {
	pcBeta, threshold := plan.target, plan.threshold
	if threshold > v2ProbCutCaptureBound(pos) {
		return 0, false
	}
	n := GenerateCapturesIntoBuffer(pos, p.moves[:])
	p.haveCI = false
	child := s.fr(ply + 1)
	for i := 0; i < n; i++ { // generation order; sorting by victim value measured no better (11/30 bisect)
		m := p.moves[i]
		if pt := m.PromoType(); pt == NoType {
			// SEE's backward pass can only lower the initial capture gain.
			if int(m.CapturedPiece().seeWeight()) < threshold {
				continue
			}
		} else if pt != Queen {
			continue
		}
		if !seeGe(pos, m, threshold) {
			continue
		}
		compact := info.evaluator.compactMoves()
		var em workerEvalMove
		if !compact {
			em = info.evaluator.mustPrepareMove(pos, m)
		}
		undo, _, ok := pos.makeV2Move(m, p.checkInfo(pos), pos.IsInCheck())
		if !ok {
			continue
		}
		s.prefetchChild(info.tt, s.key(pos.Hash(), pos.HalfMoveClock))
		if !info.startChild() {
			pos.unmakeV2Move(m, undo)
			info.Stopped = true
			return 0, false
		}
		info.s2diag.add(entryDepth, s2Children, 1)
		if compact {
			info.evaluator.pushCompactMove(pos, m)
		} else {
			info.evaluator.mustPushMadeMove(pos, em, m, undo.tag, undo.ep, undo.clock)
		}
		child.move, child.cont, child.mainHist, child.isNull = m, s.hist.continuation(m, v2ContSplit >= 2 && pos.IsInCheck()), nil, false
		child.statScore = 0
		child.doubleExt = f.doubleExt
		v := -s.qsearch(pos, info, ply+1, -pcBeta, -pcBeta+1)
		if v >= pcBeta && !info.Stopped {
			v = -s.search(pos, info, plan.confirm, ply+1, -pcBeta, -pcBeta+1, !cutNode)
		}
		info.evaluator.mustPop()
		pos.unmakeV2Move(m, undo)
		if info.Stopped {
			return 0, false
		}
		if !info.countLegacyNode() {
			info.Stopped = true
			return 0, false
		}
		if v >= pcBeta {
			info.tt.setV2(key, m, info.v2ScoreToTT(v, ply), int8(plan.store), LowerBound, f.ttPv)
			return v, true
		}
	}
	return 0, false
}

// ---------------------------------------------------------------------------------------------------------------
// Quiescence.

func (s *v2State) qsearch(pos *Position, info *SearchInfo, ply, alpha, beta int) int {
	if !info.countLegacyNode() {
		info.Stopped = true
		return 0
	}
	if info.Stopped || s.poll(info) {
		return 0
	}
	info.QNodes++
	info.s2diag.add(0, s2Entries, 1)
	if ply > info.SelDepth {
		info.SelDepth = ply
	}
	hash := pos.Hash()
	if score, draw := searchDrawScore(pos, ply, hash, info); draw {
		if s2DiagEnabled && pos.IsInCheck() {
			info.s2diag.add(0, s2QInCheck, 1)
		}
		return score
	}
	inCheck := pos.IsInCheck()
	if s2DiagEnabled && inCheck {
		info.s2diag.add(0, s2QInCheck, 1)
	}
	if ply >= v2MaxPly || s.top >= v2Pickers {
		if inCheck {
			return 0
		}
		return v2ClampEval(s.checkedStaticEval(pos, info))
	}
	pvNode := beta-alpha > 1
	canRepeat := v2Cuckoo != 0 && alpha < 0 && upcomingRepetition(pos, hash, info) != EmptyMove
	if canRepeat {
		alpha = 0
		if alpha >= beta {
			return alpha
		}
	}
	f := s.fr(ply)
	stm := pos.Turn()
	key := s.key(hash, pos.HalfMoveClock)
	ttMove, ttScore, ttBound, ttHit := EmptyMove, 0, NodeType(0), false
	ttPv := false
	info.s2diag.add(0, s2TTProbes, 1)
	if m, sc, _, b, hit, pv := info.tt.Get(key); hit {
		info.s2diag.add(0, s2TTHits, 1)
		ttMove, ttScore, ttBound, ttHit = m, info.v2ScoreFromTT(sc, ply), b, true
		ttPv = v2QsTTPv != 0 && pv
	}
	// The same 50-move guard as the main search's TT cutoff: near the draw line a stored score may be stale.
	if !pvNode && ttHit && pos.HalfMoveClock < 90 &&
		(ttBound == Exact || (ttBound == LowerBound && ttScore >= beta) || (ttBound == UpperBound && ttScore <= alpha)) {
		info.s2diag.add(0, s2TTCuts, 1)
		if canRepeat {
			return max(0, ttScore)
		}
		return ttScore
	}

	bestScore := -v2Inf
	eval := v2NoEval
	if !inCheck {
		keys := v2CorrKeysOf(&pos.Board)
		raw := s.rawEval(pos, info, key, &f.ngp2Eval)
		f.corr = s.corr.correction(stm, &keys, s.corrMoves(ply))
		f.staticEval = v2ClampEval(raw + f.corr + s.optimism[stm])
		eval = f.staticEval
		// Stand pat uses the position's own evaluation when a path-dependent draw is available.
		if !canRepeat && ttHit && !info.v2Decisive(ttScore) &&
			(ttBound == Exact || (ttBound == LowerBound && ttScore > eval) || (ttBound == UpperBound && ttScore < eval)) {
			eval = ttScore
		}
		info.s2diag.add(0, s2QStandTries, 1)
		if eval >= beta {
			info.s2diag.add(0, s2QStandHits, 1)
			if !ttHit {
				info.tt.setV2(key, EmptyMove, info.v2ScoreToTT(eval, ply), 0, LowerBound, false)
			}
			return eval
		}
		if eval > alpha {
			alpha = eval
		}
		bestScore = eval
	} else {
		f.staticEval = v2NoEval
		f.ngp2Eval.positional = 0
		if s.evalL1 != nil {
			f.ngp2Eval.l1 = [ngp2L1 - 1]byte{}
			f.ngp2Eval.kind = 0
		}
	}

	savedRep := info.RepStackLen
	if savedRep < len(info.RepStack) {
		info.RepStack[savedRep] = hash
		info.RepStackLen = savedRep + 1
	}
	p := &s.pickers[s.top]
	s.top++
	score := s.qloop(pos, info, p, key, ply, alpha, beta, bestScore, eval, inCheck, pvNode, ttPv, canRepeat, ttMove)
	s.top--
	info.RepStackLen = savedRep
	return score
}

func v2QAlphaSEEFilter(pos *Position, info *SearchInfo, move, ttMove Move, alpha, futilityBase, bestScore int) (int, bool) {
	threshold := v2QSEE
	dynamic := move != ttMove && move.IsCapture() && !move.IsEnPassant() && move.PromoType() == NoType &&
		futilityBase <= alpha && alpha-futilityBase > threshold &&
		v2Abs(alpha) < MATE_IN_MAX && !wave2GivesCheck(&pos.Board, move)
	if dynamic {
		threshold = alpha - futilityBase
	} else if seeNonLosingByMVV(move) {
		return bestScore, false
	}
	info.s2diag.add(0, s2QSEETries, 1)
	if seeGe(pos, move, threshold) {
		return bestScore, false
	}
	info.s2diag.add(0, s2QSEEHits, 1)
	if dynamic {
		bestScore = max(bestScore, futilityBase)
	}
	return bestScore, true
}

func (s *v2State) qloop(pos *Position, info *SearchInfo, p *v2Picker, key uint64, ply, alpha, beta, bestScore, eval int, inCheck, pvNode, ttPv, canRepeat bool, ttMove Move) int {
	stm := pos.Turn()
	p.haveCI = false
	var n int
	if inCheck {
		n = GenerateMovesIntoBuffer(pos, p.moves[:])
	} else {
		n = GenerateCapturesIntoBuffer(pos, p.moves[:])
		n += appendQuietPromotions(pos, p.moves[n:])
	}
	k := 0
	for i := 0; i < n; i++ {
		m := p.moves[i]
		pt := m.PromoType()
		if pt != NoType && pt != Queen && !inCheck {
			continue
		}
		sc := 0
		if m == ttMove {
			sc = 1 << 24
		} else if m.IsCapture() || pt != NoType {
			sc = 1<<20 + v2CaptValueMul*v2PieceValue[v2CapturedType(m)] + s.captHist(m)
			if pt == Queen {
				sc += v2CaptValueMul * 900
			}
		} else {
			sc = int(s.hist.main[stm][m.Source()][m.Destination()][0])
		}
		p.moves[k], p.scores[k] = m, int32(sc)
		k++
	}
	n = k
	child := s.fr(ply + 1)
	futilityBase := eval + v2QFutility
	bestMove := EmptyMove
	legal := 0
	lateCapture := (s2DiagEnabled || v2QLateCaptureLimit > 0) && !inCheck && !pvNode && v2HasNonPawn(&pos.Board, stm)
	previous := EmptyMove
	if lateCapture && !s.fr(ply).isNull {
		previous = s.fr(ply).move
	}
	for i := 0; i < n; i++ {
		best := i + v2BestScore(p.scores[i:n])
		p.moves[i], p.moves[best] = p.moves[best], p.moves[i]
		p.scores[i], p.scores[best] = p.scores[best], p.scores[i]
		m := p.moves[i]
		if s2DiagEnabled && inCheck {
			info.s2diag.add(0, s2QEvasionTries, 1)
		}
		if m.IsCastle() && !isLegalCastle(pos, m) {
			continue
		}
		if lateCapture && (s2DiagEnabled || legal >= v2QLateCaptureLimit) &&
			bestScore > -MATE_IN_MAX && m != ttMove && m.IsCapture() &&
			!m.IsEnPassant() && m.PromoType() == NoType &&
			(previous == EmptyMove || m.Destination() != previous.Destination()) &&
			!p.checkInfo(pos).givesCheck(&pos.Board, m) {
			info.s2diag.add(0, s2QLateEligible, 1)
			if v2QLateCaptureLimit > 0 && legal >= v2QLateCaptureLimit {
				info.s2diag.add(0, s2QLateSkips, 1)
				continue
			}
		}
		if !inCheck {
			gain := v2PieceValue[v2CapturedType(m)]
			if m.PromoType() == NoType {
				info.s2diag.add(0, s2QDeltaTries, 1)
				if futilityBase+gain <= alpha && !p.checkInfo(pos).givesCheck(&pos.Board, m) {
					info.s2diag.add(0, s2QDeltaHits, 1)
					bestScore = max(bestScore, futilityBase+gain)
					continue
				}
			}
			if v2QAlphaSEE != 0 {
				var pruned bool
				bestScore, pruned = v2QAlphaSEEFilter(pos, info, m, ttMove, alpha, futilityBase, bestScore)
				if pruned {
					continue
				}
			} else if !seeNonLosingByMVV(m) {
				info.s2diag.add(0, s2QSEETries, 1)
				if !seeGe(pos, m, v2QSEE) {
					info.s2diag.add(0, s2QSEEHits, 1)
					continue
				}
			}
		} else if v2QCheckEvasionPrune != 0 && legal > 0 && bestScore > -MATE_IN_MAX &&
			m != ttMove && v2Quiet(m) && !seeGe(pos, m, 0) {
			info.s2diag.add(0, s2QEvasionPruned, 1)
			continue
		}
		compact := info.evaluator.compactMoves()
		var em workerEvalMove
		if !compact {
			em = info.evaluator.mustPrepareMove(pos, m)
		}
		undo, _, ok := pos.makeV2Move(m, p.checkInfo(pos), inCheck)
		if !ok {
			continue
		}
		s.prefetchChild(info.tt, s.key(pos.Hash(), pos.HalfMoveClock))
		if !info.startChild() {
			pos.unmakeV2Move(m, undo)
			info.Stopped = true
			return 0
		}
		info.s2diag.add(0, s2Children, 1)
		if s2DiagEnabled && inCheck {
			info.s2diag.add(0, s2QEvasionSearched, 1)
		}
		if compact {
			info.evaluator.pushCompactMove(pos, m)
		} else {
			info.evaluator.mustPushMadeMove(pos, em, m, undo.tag, undo.ep, undo.clock)
		}
		legal++
		child.move, child.cont, child.mainHist, child.isNull = m, s.hist.continuation(m, v2ContSplit >= 2 && pos.IsInCheck()), nil, false
		child.statScore = 0
		score := -s.qsearch(pos, info, ply+1, -beta, -alpha)
		info.evaluator.mustPop()
		pos.unmakeV2Move(m, undo)
		if info.Stopped {
			return 0
		}
		if score > bestScore {
			bestScore = score
			if score > alpha {
				bestMove = m
				if score >= beta {
					info.s2diag.add(0, s2BetaCuts, 1)
					if s2DiagEnabled && legal == 1 {
						info.s2diag.add(0, s2FirstCuts, 1)
					}
					break
				}
				alpha = score
			}
		}
	}
	if inCheck && legal == 0 {
		return -MATE_VALUE + ply
	}
	// The repetition draw depends on the path and cannot be cached as a position score.
	if canRepeat && bestScore <= 0 {
		return 0
	}
	bound := UpperBound
	if bestScore >= beta {
		bound = LowerBound
	} else if pvNode && bestMove != EmptyMove {
		bound = Exact
	}
	// qsearch stores even over deeper entries; keeping them measured no better (11/30 bisect).
	info.tt.setV2(key, bestMove, info.v2ScoreToTT(bestScore, ply), 0, bound, ttPv)
	return bestScore
}

// ---------------------------------------------------------------------------------------------------------------
// Root: iterative deepening with aspiration windows.

func (s *v2State) prepare(info *SearchInfo) {
	s.c8Busy = false
	info.cuckooStart = 0
	s.prepareEvalCache()
	v2EnsureLMR()
	if v2CorrContPair == 0 {
		s.corr.contPair = nil
	}
	if v2LowPlyWeight != 0 {
		s.hist.ageLowPly()
	}
	if v2ClearKillers != 0 {
		s.clearKillers()
	}
	s.ttRule50 = info.v2ClockKeys()
	s.nmpMinPly = 0
	s.optimism = [2]int{}
	s.top = 0
	s.lastPoll = info.Nodes
	for i := range s.frames {
		f := &s.frames[i]
		f.move, f.cont, f.mainHist, f.staticEval, f.corr = EmptyMove, nil, nil, v2NoEval, 0
		f.ngp2Eval = ngp2EvalState{}
		f.excluded, f.inCheck, f.ttPv, f.isNull, f.cutoffs, f.doubleExt = EmptyMove, false, false, false, 0, 0
		f.priorRed, f.statScore = 0, 0
		f.moveCount, f.ttHit = 0, false
	}
	if last := info.history.GetLastMovePlayed(); last != EmptyMove {
		f := s.fr(0)
		f.move = last
		if v2ContSplit < 2 {
			f.cont = s.hist.continuation(last, false)
		}
	}
}

func v2IterativeDeepening(pos *Position, maxDepth int, callback DepthCallback, info *SearchInfo) {
	// A root with pseudo-legal moves but no legal one is checkmate or stalemate: report it with no move, as v1 does.
	moves := info.rootSearch.moves
	if moves == nil {
		moves = GenerateLegalMoves(pos)
	}
	if len(moves) == 0 {
		info.BestMove, info.BestScore = EmptyMove, 0
		if pos.IsInCheck() {
			info.BestScore = -MATE_VALUE
		}
		info.observeTermination(searchTerminationTerminal)
		return
	}
	// On a clock, a single legal reply cannot be improved by thinking: a short search still reports a score and PV.
	if len(moves) == 1 && info.TimeManager != nil && info.TimeManager.timeControl == Tournament &&
		(info.rootSearch.moves == nil || len(GenerateLegalMoves(pos)) == 1) {
		maxDepth = min(maxDepth, 4)
	}
	// The first pass at depth 1 is exempt from soft stops so it can find a searched move.
	s := info.history.v2state()
	s.prepare(info)
	moves, tbScore, tbRoot, hits := info.rootSearch.syzygy.rankRoot(pos, moves)
	info.TBHits += hits
	if tbRoot {
		// Retain a ranked move if the first iteration runs out of time.
		info.BestMove, info.BestScore = moves[0], tbScore
	}
	selectedRoot := tbRoot || info.rootSearch.moves != nil || info.rootSearch.multiPV > 1
	lineCount := min(len(moves), max(1, info.rootSearch.multiPV))
	previous := 0
	average, completed := 0, false
	terminal := false
	for depth := 1; depth <= maxDepth && !info.Stopped; depth++ {
		if info.shouldStopForControl(NodeCountOnce != 0) {
			info.Stopped = true
			break
		}
		if info.TimeManager != nil {
			info.TimeManager.NewIteration()
		}
		info.SelDepth = depth
		info.RootDepth = depth
		if depth > 1 && info.checkSearchTime(depth, timeCheckIterationAdmission) {
			info.Stopped = true
			break
		}
		if v2Optimism != 0 {
			stm := pos.Turn()
			opt := v2Optimism * average / (v2Abs(average) + 43)
			s.optimism[stm], s.optimism[stm.Other()] = opt, -opt
		}
		var score, attempts int
		var complete bool
		attemptStart := info.Nodes
		if selectedRoot {
			lines := s.searchRootLines(pos, info, moves, depth, lineCount, callback != nil)
			if len(lines) == lineCount {
				if tbRoot {
					for i := range lines {
						if v2Abs(lines[i].score) < MATE_IN_MAX {
							lines[i].score = tbScore
						}
					}
				}
				info.rootLines = lines
				s.rootBest, s.rootNodes, score = lines[0].move, lines[0].nodes, lines[0].score
				attempts = 1
				complete = true
			}
		} else {
			score, attempts, attemptStart, complete = s.searchWithAspiration(pos, info, depth, previous)
		}
		if complete && !selectedRoot && s.rootBest == EmptyMove && v2IIRPVDrop > 0 {
			// A root that fell through to quiescence did not pick a move.
			// Keep deepening until the root has a main-search ply.
			previous = score
			continue
		}
		if !complete || s.rootBest == EmptyMove {
			// Stopped inside depth 1: a fully searched root move that raised alpha beats the UCI layer's
			// first-legal-move fallback.
			if depth == 1 && info.BestMove == EmptyMove && s.rootBest != EmptyMove {
				info.BestMove = s.rootBest
			}
			if v2PartialRoot != 0 && depth > 1 && !selectedRoot && s.partialBest != EmptyMove {
				info.BestMove = s.partialBest
			}
			break
		}
		if v2Optimism != 0 {
			if completed {
				average = (average + score) / 2
			} else {
				average, completed = score, true
			}
		}
		changed := s.rootBest != info.BestMove
		if changed && depth > 1 {
			info.RootBestMoveChanges++
		}
		info.BestMove, info.BestScore = s.rootBest, score
		previous = score
		if info.TimeManager != nil {
			frac := info.rootNodeFraction(s.rootBest, s.rootNodes, attemptStart)
			info.TimeManager.ReportCompletedIteration(changed, attempts == 1, frac, score)
			info.TimeManager.observeCompletedIteration(depth, attempts)
		}
		info.Depth = depth
		info.publishNodesIfDue(true)
		if callback != nil {
			refreshSearchReport(pos, info)
			callback(info)
		}
		const mateStopMargin = 5
		if depth > mateStopMargin && !(sf17FullNodeBudget && info.maxNodes > 0) &&
			(score >= MATE_VALUE-(depth-mateStopMargin) || score <= -MATE_VALUE+(depth-mateStopMargin)) {
			terminal = true
			break
		}
	}
	if !info.Stopped {
		reason := searchTerminationDepthComplete
		if terminal {
			reason = searchTerminationTerminal
		}
		info.observeTermination(reason)
	}
}

func (s *v2State) searchWithAspiration(pos *Position, info *SearchInfo, depth, previous int) (score, attempts int, attemptStart uint64, complete bool) {
	alpha, beta, delta := -v2Inf, v2Inf, 0
	if depth >= 4 {
		delta = v2AspBase + previous*previous/v2AspAvgDiv
		alpha, beta = max(-v2Inf, previous-delta), min(v2Inf, previous+delta)
	}
	failHigh := 0
	s.partialBest = EmptyMove
	for !info.Stopped {
		attempts++
		if depth > 1 && info.checkSearchTime(depth, timeCheckActiveSearch) {
			info.Stopped = true
			break
		}
		s.rootBest = EmptyMove
		attemptStart = info.Nodes
		score = s.search(pos, info, max(1, depth-failHigh), 0, alpha, beta, false)
		if s.rootBest != EmptyMove {
			s.partialBest = s.rootBest
		}
		if info.Stopped {
			break
		}
		if score <= alpha && alpha > -v2Inf {
			beta = (alpha + beta) / 2
			alpha = max(-v2Inf, score-delta)
			failHigh = 0
			info.AspFailLows++
		} else if score >= beta && beta < v2Inf {
			beta = min(v2Inf, score+delta)
			failHigh = min(failHigh+1, 3)
			info.AspFailHighs++
		} else {
			return score, attempts, attemptStart, true
		}
		delta += delta * v2AspWiden / 100
	}
	return score, attempts, attemptStart, false
}

func (s *v2State) searchRootLines(pos *Position, info *SearchInfo, moves []Move, depth, count int, reportPV bool) []rootPVLine {
	selection := v2RootSelection{moves: slices.Clone(moves)}
	s.rootSelection = &selection
	defer func() { s.rootSelection = nil }()

	lines := make([]rootPVLine, 0, count)
	for len(lines) < count {
		if selection.additionalPass && (info.shouldStopForControl(NodeCountOnce != 0) ||
			(info.TimeManager != nil && info.TimeManager.checkSearchTime(depth, timeCheckActiveSearch, true))) {
			info.Stopped = true
			break
		}
		selection.preferred = EmptyMove
		for _, line := range info.rootLines {
			if slices.Contains(selection.moves, line.move) {
				selection.preferred = line.move
				break
			}
		}
		s.rootBest = EmptyMove
		score := s.search(pos, info, depth, 0, -v2Inf, v2Inf, false)
		if info.Stopped || s.rootBest == EmptyMove {
			break
		}
		line := rootPVLine{move: s.rootBest, score: score, nodes: s.rootNodes}
		if reportPV {
			line.pv = extractPVFromTT(info.tt, pos, line.move, 32, s.ttRule50)
		}
		lines = append(lines, line)
		selection.additionalPass = true
		index := slices.Index(selection.moves, line.move)
		selection.moves = slices.Delete(selection.moves, index, index+1)
	}
	if len(lines) > 0 && len(lines) < count {
		s.rootBest = lines[0].move
	}
	// Passes may change history and TT ordering, so rank by the scores obtained.
	slices.SortStableFunc(lines, func(a, b rootPVLine) int { return b.score - a.score })
	return lines
}
