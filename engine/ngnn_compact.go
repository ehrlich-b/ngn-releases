package engine

// Every square contains either no feature or one of twelve piece features.
// Summing each square's independent extrema overbounds even malformed boards.
// Bucket, rank and file transforms only permute these square terms. Once the
// complete accumulator fits int16, modular word adds/subtracts recover it
// exactly even if an intermediate update wraps. Saturating adds cannot do so.
func (n *NGNN1Network) compactInputBound() bool {
	return n.compactInputMargin() >= 0
}

func (n *NGNN1Network) compactInputMargin() int32 {
	margin := int32(32767)
	low, high := make([]int32, n.hidden), make([]int32, n.hidden)
	squareLow, squareHigh := make([]int16, n.hidden), make([]int16, n.hidden)
	var ppLow, ppHigh []int32
	if n.hasPP3Wide() {
		ppLow, ppHigh = n.pp3wideBounds()
	}
	for bucket := 0; bucket < n.kingBuckets; bucket++ {
		for lane, bias := range n.bias {
			low[lane], high[lane] = int32(bias), int32(bias)
		}
		for lane := range ppLow {
			low[lane] += ppLow[lane]
			high[lane] += ppHigh[lane]
		}
		for square := 0; square < 64; square++ {
			clear(squareLow)
			clear(squareHigh)
			for piece := 0; piece < 12; piece++ {
				for lane, weight := range n.row(bucket*768 + piece*64 + square) {
					squareLow[lane] = min(squareLow[lane], weight)
					squareHigh[lane] = max(squareHigh[lane], weight)
				}
			}
			for lane := range squareLow {
				low[lane] += int32(squareLow[lane])
				high[lane] += int32(squareHigh[lane])
			}
		}
		for lane := range low {
			margin = min(margin, low[lane]+32768, 32767-high[lane])
			if margin < 0 {
				return margin
			}
		}
	}
	return margin
}

func (s *ngnn1State) ensureCompact(depth int) {
	width := 2 * s.network.hidden
	if (depth+1)*width <= len(s.compactStack) {
		return
	}
	plies := max(128, 2*len(s.compactStack)/width, depth+1)
	next := make([]int16, plies*width)
	copy(next, s.compactStack)
	frames := make([]ngnn1Frame, plies)
	for ply := range frames {
		slot := ply
		if ply < len(s.frames) {
			slot = s.frames[ply].slot
		}
		frames[ply] = ngnn1Frame{slot: slot, compact: next[slot*width : (slot+1)*width]}
	}
	s.compactStack, s.frames = next, frames
	pending := make([]ngnnCompactPending, plies)
	copy(pending, s.pending)
	s.pending = pending
	if s.compactDeltas != nil {
		deltas := make([]ngnn1Delta, plies)
		copy(deltas, s.compactDeltas)
		s.compactDeltas = deltas
	}
	s.ensurePSQT(plies)
	s.growPP3Wide(plies)
}

// Existing diagnostics read int32 accumulators. This view is never touched
// by search, and aliases by physical slot just as null frames do.
func (s *ngnn1State) compactView(depth int) []int32 {
	if len(s.wideView) < len(s.compactStack) {
		s.wideView = make([]int32, len(s.compactStack))
	}
	frame := s.frames[depth]
	width := 2 * s.network.hidden
	view := s.wideView[frame.slot*width : (frame.slot+1)*width]
	for i, x := range frame.compact {
		view[i] = int32(x)
	}
	return view
}

func (s *ngnn1State) resetCompact(pos *Position) {
	h := s.network.hidden
	s.pending[0] = ngnnCompactPending{validMask: compactBoth}
	// Reset the root slot after prior searches containing null aliases.
	s.frames[0] = ngnn1Frame{slot: 0, compact: s.compactStack[:2*h]}
	for p, color := range [...]Color{White, Black} {
		context := s.network.kingContext(pos, color)
		s.pending[0].contexts[p] = context
		s.cachedRefreshCompact(p, context, pos, s.frames[0].compact[p*h:(p+1)*h], 0)
	}
}

const compactBoth uint8 = 0b11

// Mask bits 0 and 1 represent White and Black. Only refresh plies use pieces.
type ngnnCompactPending struct {
	move        Move
	contexts    [2]ngnn3Context
	refreshMask uint8
	validMask   uint8
	eager       bool
	pieces      [13]uint64
}

func (s *ngnn1State) recordCompact(depth int, move Move, pos *Position) {
	s.ensureCompact(depth)
	s.recordPP3Wide(depth, pos)
	p := &s.pending[depth]
	p.move, p.refreshMask, p.validMask, p.eager = move, 0, 0, false
	p.contexts = s.pending[depth-1].contexts
	var side int
	var color Color
	switch move.MovingPiece() {
	case WhiteKing:
		side, color = 0, White
	case BlackKing:
		side, color = 1, Black
	default:
		return
	}
	if next := s.network.contextAt(move.Destination(), color); next != p.contexts[side] {
		p.contexts[side] = next
		p.refreshMask = 1 << side
		p.pieces = pos.Board.pieces
	}
}

func (s *ngnn1State) recordCompactDelta(depth int, delta ngnn1Delta, pos *Position) {
	p, parent := &s.pending[depth], &s.pending[depth-1]
	p.move, p.refreshMask, p.validMask, p.eager = EmptyMove, delta.refreshMask, 0, false
	p.contexts = parent.contexts
	if delta.removes == 0 && delta.adds == 0 {
		s.frames[depth] = s.frames[depth-1]
		p.validMask = parent.validMask
		return
	}
	s.recordPP3Wide(depth, pos)
	p.eager = true
	if s.compactDeltas == nil {
		s.compactDeltas = make([]ngnn1Delta, len(s.pending))
	}
	s.compactDeltas[depth] = delta
	if delta.refreshMask != 0 {
		p.pieces = pos.Board.pieces
		for side := range p.contexts {
			if delta.refreshMask&(1<<side) != 0 {
				p.contexts[side] = delta.contexts[side]
			}
		}
	}
}

func (s *ngnn1State) compactDelta(depth int, p *ngnnCompactPending) ngnn1Delta {
	if p.eager {
		return s.compactDeltas[depth]
	}
	delta := ngnn3Delta(p.move, s.pending[depth-1].contexts)
	delta.refreshMask, delta.contexts = p.refreshMask, p.contexts
	return delta
}

func (s *ngnn1State) materializeCompact(depth int) {
	if s.pending[depth].validMask != compactBoth {
		s.materializeCompactMask(depth, compactBoth)
	}
}

func (s *ngnn1State) materializeCompactMask(depth int, mask uint8) {
	p := &s.pending[depth]
	missing := mask &^ p.validMask
	if missing == 0 {
		return
	}
	// Both the piece and pawn-pair refresh caches can rebuild this side
	// without materializing its parent.
	parentMask := missing &^ p.refreshMask
	if parentMask&^s.pending[depth-1].validMask != 0 {
		s.materializeCompactMask(depth-1, parentMask)
	}
	s.pushCompact(depth, p, missing)
	p.validMask |= missing
}

func (s *ngnn1State) pushCompact(depth int, pending *ngnnCompactPending, mask uint8) {
	if pending.move == EmptyMove && !pending.eager {
		s.frames[depth] = s.frames[depth-1]
		return
	}
	var delta ngnn1Delta
	updates := mask &^ pending.refreshMask
	if updates != 0 {
		delta = s.compactDelta(depth, pending)
	}
	n := s.network
	width := 2 * n.hidden
	child := s.compactStack[depth*width : (depth+1)*width]
	s.frames[depth] = ngnn1Frame{slot: depth, compact: child}
	parent := s.frames[depth-1].compact
	if s.psqtStack != nil && updates != 0 {
		s.pushPSQT(depth, &delta, updates)
	}
	if s.threats != nil {
		s.pushCompactThreats(depth, pending, &delta, mask, updates, child, parent)
		return
	}
	s.pushCompactRows(depth, pending, &delta, mask, updates, child, parent)
	if s.pp3wide != nil {
		s.pushPP3Wide16(depth, updates, child)
	}
}

func (s *ngnn1State) pushCompactRows(depth int, pending *ngnnCompactPending, delta *ngnn1Delta, mask, updates uint8, child, parent []int16) {
	n := s.network
	if updates == compactBoth && delta.removes == 1 && delta.adds == 1 {
		removeUs, addUs := n.row(int(delta.remove[0][0])), n.row(int(delta.add[0][0]))
		removeThem, addThem := n.row(int(delta.remove[1][0])), n.row(int(delta.add[1][0]))
		if ngnn16UseAVX2Pairs && (n.version == 3 || n.paired != nil || n.ngp2 != nil) && n.hidden%32 == 0 {
			ngnn16MovePairAVX2(child, parent, removeUs, addUs, removeThem, addThem)
		} else {
			ngnn16MovePair(child, parent, removeUs, addUs, removeThem, addThem)
		}
		return
	}
	if updates == compactBoth && delta.removes == 2 && delta.adds == 1 {
		removeUs, captureUs, addUs := n.row(int(delta.remove[0][0])), n.row(int(delta.remove[0][1])), n.row(int(delta.add[0][0]))
		removeThem, captureThem, addThem := n.row(int(delta.remove[1][0])), n.row(int(delta.remove[1][1])), n.row(int(delta.add[1][0]))
		if ngnn16UseAVX2Pairs && (n.version == 3 || n.paired != nil || n.ngp2 != nil) && n.hidden%32 == 0 {
			ngnn16CapturePairAVX2(child, parent, removeUs, captureUs, addUs, removeThem, captureThem, addThem)
		} else {
			ngnn16CapturePair(child, parent, removeUs, captureUs, addUs, removeThem, captureThem, addThem)
		}
		return
	}
	pos := &s.compactPosition
	if mask&pending.refreshMask != 0 {
		pos.Board.pieces = pending.pieces
	}
	for p := 0; p < 2; p++ {
		if mask&(1<<p) == 0 {
			continue
		}
		a := child[p*n.hidden : (p+1)*n.hidden]
		if pending.refreshMask&(1<<p) != 0 {
			s.cachedRefreshCompact(p, pending.contexts[p], pos, a, depth)
			continue
		}
		src := parent[p*n.hidden : (p+1)*n.hidden]
		switch {
		case delta.removes == 1 && delta.adds == 1:
			ngnn16MoveRows(a, src, n.row(int(delta.remove[p][0])), n.row(int(delta.add[p][0])))
		case delta.removes == 2 && delta.adds == 2:
			ngnn16CastleRows(a, src, n.row(int(delta.remove[p][0])), n.row(int(delta.remove[p][1])), n.row(int(delta.add[p][0])), n.row(int(delta.add[p][1])))
		default:
			copy(a, src)
			for i := 0; i < delta.removes; i++ {
				ngnn16SubRow(a, n.row(int(delta.remove[p][i])))
			}
			for i := 0; i < delta.adds; i++ {
				ngnn16AddRow(a, n.row(int(delta.add[p][i])))
			}
		}
	}
}

func (s *ngnn1State) cachedRefreshCompact(p int, context ngnn3Context, pos *Position, dst []int16, slot int) {
	n := s.network
	if s.refreshCache == nil {
		s.refreshCache = make([]ngnn3CacheEntry, 4*n.kingBuckets)
	}
	index := (p*n.kingBuckets + int(context.bucket)) * 2
	if context.mirror != 0 {
		index++
	}
	entry := &s.refreshCache[index]
	if entry.compact == nil {
		entry.compact = append([]int16(nil), n.bias...)
	}
	color := White
	if p == 1 {
		color = Black
	}
	if s.psqtStack != nil {
		s.refreshPSQT(p, context, color, &pos.Board, entry, slot)
	}
	n.refreshCompactRows(entry, &pos.Board, context, color)
	entry.pieces = pos.Board.pieces
	if s.threats != nil {
		r := s.threats.refreshRows(slot, color, context)
		pairs := s.pp3wideRefresh16(slot, p, context.mirror)
		r.addWord(pairs)
		r.apply16(dst, entry.compact)
		return
	}
	copy(dst, entry.compact)
	if s.pp3wide != nil {
		s.refreshPP3Wide16(slot, p, context.mirror, dst)
	}
}

// Use one assembly call per changed refresh entry. A square supplies at most
// one row to each list; the old and new boards each have at most 64 pieces.
func (n *NGNN1Network) refreshCompactRows(entry *ngnn3CacheEntry, board *Bitboard, context ngnn3Context, color Color) {
	var removed, added [64]*int16
	var nr, na int
	for piece := WhitePawn; piece <= BlackKing; piece++ {
		before, after := entry.pieces[piece], board.pieces[piece]
		for diff := before &^ after; diff != 0; diff &= diff - 1 {
			feature := context.feature(ngnn1Feature(piece, Square(bitScanForward(diff)), color))
			removed[nr] = &n.row(feature)[0]
			nr++
		}
		for diff := after &^ before; diff != 0; diff &= diff - 1 {
			feature := context.feature(ngnn1Feature(piece, Square(bitScanForward(diff)), color))
			added[na] = &n.row(feature)[0]
			na++
		}
	}
	if nr+na != 0 {
		ngnn16RefreshRows(entry.compact, removed[:nr], added[:na])
	}
}

func (s *ngnn1State) evaluatePosition(depth int, pos *Position, n *NGNN1Network) int {
	if n.ngp2 != nil {
		return s.evaluateNGP2Position(depth, pos, false)
	}
	if !n.compactInput {
		return n.evaluateBucket(s.at(depth), pos.Turn(), n.bucket(pos))
	}
	s.materializeCompact(depth)
	acc := s.frames[depth].compact
	us, them := acc[:n.hidden], acc[n.hidden:]
	if pos.Turn() == Black {
		us, them = them, us
	}
	bucket := n.bucket(pos)
	if n.paired != nil {
		return n.paired.evaluateCompact(us, them, bucket)
	}
	if n.head7 != nil {
		return ngnn7EvaluateCompact(&n.head7[bucket], us, them)
	}
	start := bucket * 2 * n.hidden
	sum := ngnn16OutputSmall(us, them, n.output[start:start+2*n.hidden])
	bias := n.outputBias
	if bucket > 0 {
		bias = n.otherBiases[bucket-1]
	}
	v := sum/ngnn1QA + int64(bias)
	cp := v * ngnn1Scale / (ngnn1QA * ngnn1QB)
	if n.residual != nil {
		cp += ngnn6ResidualCP(n.residual, us, them, bucket)
	}
	return int(min(ngnn1ScoreLimit, max(-ngnn1ScoreLimit, cp)))
}

func (s *ngnn1State) evaluateNGP2Position(depth int, pos *Position, blend bool) int {
	n := s.network
	compact := s.compactInput()
	if compact {
		s.materializeCompact(depth)
	}
	frame := &s.frames[depth]
	us, them := 0, 1
	if pos.Turn() == Black {
		us, them = them, us
	}
	bucket := n.bucket(pos)
	var diff int64
	if s.psqtStack != nil {
		psqt := &s.psqtStack[frame.slot]
		diff = int64(psqt[us][bucket]) - int64(psqt[them][bucket])
	}
	head := &n.ngp2.heads[bucket]
	var l1 *[ngp2L1 - 1]byte
	if v2L1DeltaLMR != 0 {
		if head.affine != nil {
			s.ngp2Eval = ngp2EvalState{kind: ngp2Affine}
		} else {
			s.ngp2Eval.kind = ngp2Stack
			l1 = &s.ngp2Eval.l1
		}
	}
	var positional int64
	width := n.hidden
	if compact {
		acc := frame.compact
		positional = ngp2PositionalCompact(head, acc[us*width:][:width], acc[them*width:][:width], l1)
	} else {
		acc := frame.values
		positional = ngp2Positional(head, acc[us*width:][:width], acc[them*width:][:width], l1)
	}
	s.ngp2Eval.positional = int32(positional / pairedScoreDivisor)
	if blend {
		return ngp2BlendScore(positional, diff/2)
	}
	return ngp2RawScore(positional, diff)
}
