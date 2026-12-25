package engine

// A context is the perspective's input row block and horizontal orientation.
// NGNN1/2 use the zero context, preserving their feature indices.
type ngnn3Context struct {
	bucket uint8
	mirror uint8 // 0 or 7, XORed into the square bits only
}

func (c ngnn3Context) feature(base int) int {
	return int(c.bucket)*ngnn1Features + (base ^ int(c.mirror))
}

func (n *NGNN1Network) kingInputs() bool {
	return n.version == 3 || n.version == 6 || n.version == 7 || n.paired != nil ||
		n.ngp2 != nil || (n.specOutput != nil && n.kingBuckets > 0)
}

func (n *NGNN1Network) featureCount() int {
	if n.kingInputs() || n.version == 5 {
		return n.kingBuckets * ngnn1Features
	}
	return ngnn1Features
}

func (n *NGNN1Network) validKingLayout() bool {
	if !n.kingInputs() && n.version != 5 {
		return true
	}
	limit := 8
	if n.specOutput != nil {
		limit = 64
	}
	if n.ngp2 != nil {
		limit = ngp2MaxKingBuckets
	}
	if n.kingBuckets < 1 || n.kingBuckets > limit {
		return false
	}
	for _, b := range n.kingMap {
		if int(b) >= n.kingBuckets {
			return false
		}
	}
	return true
}

func (n *NGNN1Network) contextAt(king Square, perspective Color) ngnn3Context {
	k := int(king)
	if perspective == Black {
		k ^= 56
	}
	mirror := uint8(0)
	if k&7 >= 4 {
		mirror = 7
		// Native king maps use the mirrored king square. The ngn-i16le
		// encoding indexes its descriptor map before mirroring features.
		if n.specOutput == nil {
			k ^= 7
		}
	}
	return ngnn3Context{bucket: n.kingMap[k], mirror: mirror}
}

func (n *NGNN1Network) kingContext(pos *Position, perspective Color) ngnn3Context {
	k := bitScanForward(pos.Board.pieces[GetPiece(King, perspective)])
	// Defensive fallback for diagnostic positions without kings. Training
	// requires exactly one king per side; legal engine positions never use this.
	if k == 64 {
		k = 0
	}
	return n.contextAt(Square(k), perspective)
}

// Build bucket-relative rows directly instead of returning an ordinary delta
// and then walking its rows again. Removed and added rows use the old king
// context; a crossing king move refreshes that perspective in the new context.
func (n *NGNN1Network) ngnn3MoveDelta(pos *Position, move Move) ngnn1Delta {
	var contexts [2]ngnn3Context
	var nextContexts [2]ngnn3Context
	var refreshMask uint8
	for p, color := range [...]Color{White, Black} {
		context := n.kingContext(pos, color)
		contexts[p] = context
		if move.MovingPiece() == GetPiece(King, color) {
			next := n.contextAt(move.Destination(), color)
			if next != context {
				refreshMask |= 1 << p
				nextContexts[p] = next
			}
		}
	}
	d := ngnn3Delta(move, contexts)
	d.refreshMask, d.contexts = refreshMask, nextContexts
	return d
}

// ngnn3Features holds ngnn1Feature for White and Black.
var ngnn3Features = func() (table [13][64][2]uint16) {
	for _, piece := range Pieces {
		for square := range table[piece] {
			table[piece][square] = [2]uint16{uint16(ngnn1Feature(piece, Square(square), White)), uint16(ngnn1Feature(piece, Square(square), Black))}
		}
	}
	return table
}()

func ngnn3Delta(move Move, contexts [2]ngnn3Context) ngnn1Delta {
	var d ngnn1Delta
	white, black := uint16(contexts[0].bucket)*ngnn1Features, uint16(contexts[1].bucket)*ngnn1Features
	whiteMirror, blackMirror := uint16(contexts[0].mirror), uint16(contexts[1].mirror)
	moving := move.MovingPiece()
	placed := moving
	if promo := move.PromoType(); promo != NoType {
		placed = GetPiece(promo, moving.Color())
	}
	from, to := &ngnn3Features[moving][move.Source()&63], &ngnn3Features[placed][move.Destination()&63]
	d.remove[0][0], d.remove[1][0] = white+(from[0]^whiteMirror), black+(from[1]^blackMirror)
	d.add[0][0], d.add[1][0] = white+(to[0]^whiteMirror), black+(to[1]^blackMirror)
	d.removes, d.adds = 1, 1
	if captured := move.CapturedPiece(); captured != NoPiece {
		square := move.Destination()
		if move.IsEnPassant() {
			square = enPassantVictimSquare(move)
		}
		gone := &ngnn3Features[captured][square&63]
		d.remove[0][1], d.remove[1][1] = white+(gone[0]^whiteMirror), black+(gone[1]^blackMirror)
		d.removes = 2
	}
	if move.IsCastle() {
		from, to := H1, F1
		if move.IsQueenSideCastle() {
			from, to = A1, D1
		}
		if moving.Color() == Black {
			from ^= 56
			to ^= 56
		}
		rook := &ngnn3Features[GetPiece(Rook, moving.Color())]
		d.remove[0][1], d.remove[1][1] = white+(rook[from][0]^whiteMirror), black+(rook[from][1]^blackMirror)
		d.add[0][1], d.add[1][1] = white+(rook[to][0]^whiteMirror), black+(rook[to][1]^blackMirror)
		d.removes, d.adds = 2, 2
	}
	return d
}

// Each worker owns a lazily populated (perspective, bucket, mirror) cache.
// The masks are in board coordinates; only changed pieces touch input rows.
// Cache entries may describe any previous branch, independent of stack undo.
type ngnn3CacheEntry struct {
	acc     []int32
	compact []int16
	pieces  [13]uint64
	psqt    [ngp2Buckets]int32
}

func (s *ngnn1State) cachedRefresh(p int, context ngnn3Context, pos *Position, dst []int32, slot int) {
	n := s.network
	if s.refreshCache == nil {
		s.refreshCache = make([]ngnn3CacheEntry, 4*n.kingBuckets)
	}
	index := (p*n.kingBuckets + int(context.bucket)) * 2
	if context.mirror != 0 {
		index++
	}
	entry := &s.refreshCache[index]
	if entry.acc == nil {
		entry.acc = make([]int32, n.hidden)
		for i, b := range n.bias {
			entry.acc[i] = int32(b)
		}
	}
	color := White
	if p == 1 {
		color = Black
	}
	if s.psqtStack != nil {
		s.refreshPSQT(p, context, color, &pos.Board, entry, slot)
	}
	for piece := WhitePawn; piece <= BlackKing; piece++ {
		before, after := entry.pieces[piece], pos.Board.pieces[piece]
		removed, added := before&^after, after&^before
		// Pair changed squares of the same piece type to read and write the
		// accumulator once. The cache can come from any previous search branch;
		// unmatched removals/additions still use the independent row kernels.
		for removed != 0 && added != 0 {
			r := context.feature(ngnn1Feature(piece, Square(bitScanForward(removed)), color))
			a := context.feature(ngnn1Feature(piece, Square(bitScanForward(added)), color))
			ngnn1MoveRows(entry.acc, entry.acc, n.row(r), n.row(a))
			removed &= removed - 1
			added &= added - 1
		}
		for ; removed != 0; removed &= removed - 1 {
			feature := context.feature(ngnn1Feature(piece, Square(bitScanForward(removed)), color))
			ngnn1SubRow(entry.acc, n.row(feature))
		}
		for ; added != 0; added &= added - 1 {
			feature := context.feature(ngnn1Feature(piece, Square(bitScanForward(added)), color))
			ngnn1AddRow(entry.acc, n.row(feature))
		}
	}
	entry.pieces = pos.Board.pieces
	if s.threats != nil {
		r := s.threats.refreshRows(slot, color, context)
		pawns := s.pp3wide.frames[slot].pawns
		r.wordAdded = n.pp3wideRowPointers(r.wordAdd[:], pawns, pawns[0]|pawns[1], uint8(p*2)+context.mirror/7)
		r.apply32(dst, entry.acc)
		return
	}
	copy(dst, entry.acc)
	if s.pp3wide != nil {
		for lane, value := range s.updatePP3Wide(slot, p, context, true, nil) {
			dst[lane] += value
		}
	}
}

func (s *ngnn1State) refreshPSQT(p int, context ngnn3Context, color Color, board *Bitboard, entry *ngnn3CacheEntry, slot int) {
	rows := s.network.ngp2.psqt
	for piece := WhitePawn; piece <= BlackKing; piece++ {
		before, after := entry.pieces[piece], board.pieces[piece]
		for removed := before &^ after; removed != 0; removed &= removed - 1 {
			feature := context.feature(ngnn1Feature(piece, Square(bitScanForward(removed)), color))
			ngp2UpdatePSQT(&entry.psqt, &rows[feature], -1)
		}
		for added := after &^ before; added != 0; added &= added - 1 {
			feature := context.feature(ngnn1Feature(piece, Square(bitScanForward(added)), color))
			ngp2UpdatePSQT(&entry.psqt, &rows[feature], 1)
		}
	}
	s.psqtStack[slot][p] = entry.psqt
}
