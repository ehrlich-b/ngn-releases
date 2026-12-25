package engine

const (
	pp3wideRows      = 1488
	pp3widePawnRanks = 0x00ffffffffffff00
)

var pp3widePairs = makePP3WidePairs()

type pp3widePairTable struct {
	rows      [64][64]uint16
	neighbors [64]uint64
}

func makePP3WidePairs() (table pp3widePairTable) {
	row := uint16(0)
	for a := 8; a < 56; a++ {
		for b := a + 1; b < 56; b++ {
			if distance := a%8 - b%8; distance >= -1 && distance <= 1 {
				table.rows[a][b] = row
				table.neighbors[a] |= uint64(1) << b
				table.neighbors[b] |= uint64(1) << a
				row += 4
			}
		}
	}
	return table
}

type pp3widePawns [2]uint64 // White, Black, in board coordinates.

func pp3wideBoardPawns(board *Bitboard) pp3widePawns {
	return pp3widePawns{board.pieces[WhitePawn] & pp3widePawnRanks,
		board.pieces[BlackPawn] & pp3widePawnRanks}
}

// Visit each pair incident to a changed square once. Full refreshes use an
// empty board as the other endpoint. Canonical ordering is after orientation.
func (pawns pp3widePawns) visit(changed uint64, perspective int, mirror uint8, visit func(int)) {
	occupied := pawns[0] | pawns[1]
	own := pawns[perspective]
	transform := uint8(perspective*56) ^ mirror
	for dirty := occupied & changed; dirty != 0; dirty &= dirty - 1 {
		a := bitScanForward(dirty)
		occupied &^= uint64(1) << a
		for partners := occupied & pp3widePairs.neighbors[a]; partners != 0; partners &= partners - 1 {
			b := bitScanForward(partners)
			first, second := a, b
			x, y := a^transform, b^transform
			if x > y {
				first, second, x, y = second, first, y, x
			}
			ownA, ownB := own&(uint64(1)<<first) != 0, own&(uint64(1)<<second) != 0
			var color int
			switch {
			case ownA && ownB:
				color = 0
			case !ownA && !ownB:
				color = 1
			case ownA:
				color = 2
			default:
				color = 3
			}
			visit(int(pp3widePairs.rows[x][y]) + color)
		}
	}
}

func (n *NGNN1Network) pp3wideRow(row int) []int16 {
	start := row * n.hidden
	return n.ngp2.pp3wide[start : start+n.hidden]
}

func (n *NGNN1Network) hasPP3Wide() bool {
	return n.ngp2 != nil && n.ngp2.pp3wide != nil
}

func (n *NGNN1Network) pp3wideDelta(before, after pp3widePawns, perspective int, mirror uint8, update func([]int16, bool)) {
	changed := (before[0] ^ after[0]) | (before[1] ^ after[1])
	if changed == 0 {
		return
	}
	before.visit(changed, perspective, mirror, func(row int) { update(n.pp3wideRow(row), false) })
	after.visit(changed, perspective, mirror, func(row int) { update(n.pp3wideRow(row), true) })
}

// Each pair can supply at most one of its four color rows. Include absence
// (zero) and allow every pair to be present, even on malformed boards.
func (n *NGNN1Network) pp3wideBounds() (low, high []int32) {
	low, high = make([]int32, n.hidden), make([]int32, n.hidden)
	for row := 0; row < pp3wideRows; row += 4 {
		a, b, c, d := n.pp3wideRow(row), n.pp3wideRow(row+1), n.pp3wideRow(row+2), n.pp3wideRow(row+3)
		for lane := range low {
			low[lane] += int32(min(0, a[lane], b[lane], c[lane], d[lane]))
			high[lane] += int32(max(0, a[lane], b[lane], c[lane], d[lane]))
		}
	}
	return low, high
}

type pp3wideFrame struct {
	pawns   pp3widePawns
	mirror  [2]uint8
	values  [2][]int32
	storage [2][]int32
}

type pp3wideCacheEntry struct {
	pawns  pp3widePawns
	values []int32
}

// Piece refresh entries are keyed by king bucket and mirror. Pawn-pair
// entries need only the mirror. Keep the pair sum per frame so a bucket-only
// refresh can reuse it even if the Finny entry describes another branch.
type pp3wideState struct {
	frames  []pp3wideFrame
	cache   [2][2]pp3wideCacheEntry
	compact *pp3wideCompactState
}

func (s *ngnn1State) recordPP3Wide(slot int, pos *Position) {
	if s.pp3wide != nil {
		s.pp3wide.frames[slot].pawns = pp3wideBoardPawns(&pos.Board)
	}
}

func (s *ngnn1State) growPP3Wide(plies int) {
	if s.network.hasPP3Wide() {
		if s.pp3wide == nil {
			s.pp3wide = new(pp3wideState)
			if s.network.compactInput {
				s.pp3wide.compact = new(pp3wideCompactState)
			}
		}
		frames := make([]pp3wideFrame, plies)
		copy(frames, s.pp3wide.frames)
		s.pp3wide.frames = frames
	}
}

func (s *ngnn1State) updatePP3Wide(slot, p int, context ngnn3Context, refresh bool, update func([]int16, bool)) []int32 {
	n, pp := s.network, s.pp3wide
	frame := &pp.frames[slot]
	var before pp3widePawns
	var source []int32
	mirror := context.mirror
	if slot != 0 {
		parentSlot := s.frames[slot-1].slot
		parent := &pp.frames[parentSlot]
		switch {
		case !refresh:
			mirror = parent.mirror[p]
			before, source = parent.pawns, parent.values[p]
		case mirror == parent.mirror[p]:
			before, source = parent.pawns, parent.values[p]
		}
	}
	frame.mirror[p] = mirror
	if source == nil {
		// The root or a mirror crossing can refresh independently of its
		// ancestor, including during partial lazy materialization.
		entry := &pp.cache[p][mirror/7]
		if entry.values == nil {
			entry.values = make([]int32, n.hidden)
		}
		n.pp3wideDelta(entry.pawns, frame.pawns, p, mirror, func(row []int16, add bool) {
			if add {
				ngnn1AddRow(entry.values, row)
			} else {
				ngnn1SubRow(entry.values, row)
			}
		})
		entry.pawns = frame.pawns
		source, before = entry.values, frame.pawns
	} else if before == frame.pawns {
		frame.values[p] = source
		return source
	}

	// Cache values can change on another branch. Only immutable frame
	// storage may be shared by a child whose pawn features did not change.
	dst := frame.storage[p]
	if dst == nil {
		dst = make([]int32, n.hidden)
		frame.storage[p] = dst
	}
	copy(dst, source)
	n.pp3wideDelta(before, frame.pawns, p, mirror, func(row []int16, add bool) {
		if add {
			ngnn1AddRow(dst, row)
		} else {
			ngnn1SubRow(dst, row)
		}
		if update != nil {
			update(row, add)
		}
	})
	frame.values[p] = dst
	return dst
}

func (s *ngnn1State) pushPP3Wide32(slot int, updates uint8, child []int32) {
	for p := 0; p < 2; p++ {
		if updates&(1<<p) != 0 {
			dst := child[p*s.network.hidden:][:s.network.hidden]
			s.updatePP3Wide(slot, p, ngnn3Context{}, false, func(row []int16, add bool) {
				if add {
					ngnn1AddRow(dst, row)
				} else {
					ngnn1SubRow(dst, row)
				}
			})
		}
	}
}
