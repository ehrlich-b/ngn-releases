package engine

import "math/bits"

// Compact accumulators use word arithmetic. A pawn-pair delta or sum may
// wrap on its own; adding it to the piece rows recovers the exact word.
type pp3wideCompactState struct {
	refresh [4]pp3wideCompactRefresh
	deltas  [2048]pp3wideCompactDelta
	removed [pp3wideRows / 4]*int16
	added   [pp3wideRows / 4]*int16
}

type pp3wideCompactRefresh struct {
	pawns pp3widePawns
	sum   []int16
}

type pp3wideDeltaKey struct {
	before pp3widePawns
	after  pp3widePawns
	orient uint8
}

type pp3wideCompactDelta struct {
	key   pp3wideDeltaKey
	value []int16
}

var pp3wideOrientedRows = makePP3WideOrientedRows()

func makePP3WideOrientedRows() (rows [4][64][64]uint16) {
	for orient := range rows {
		transform := uint8(orient/2*56) ^ uint8(orient%2*7)
		for a := range rows[orient] {
			for b := range rows[orient][a] {
				x, y := uint8(a)^transform, uint8(b)^transform
				if x < y {
					rows[orient][a][b] = pp3widePairs.rows[x][y]
				} else {
					// Mixed colors use different rows depending on which
					// pawn comes first in the oriented square order.
					rows[orient][a][b] = pp3widePairs.rows[y][x] | 1
				}
			}
		}
	}
	return rows
}

func (n *NGNN1Network) pp3wideRowPointers(dst []*int16, pawns pp3widePawns, changed uint64, orient uint8) int {
	occupied := pawns[0] | pawns[1]
	own := pawns[orient/2]
	width, weights := n.hidden, n.ngp2.pp3wide
	count := 0
	for dirty := occupied & changed; dirty != 0; dirty &= dirty - 1 {
		a := bitScanForward(dirty)
		occupied &^= uint64(1) << a
		partners := occupied & pp3widePairs.neighbors[a]
		same, other := partners&own, partners&^own
		color := 0
		if own&(uint64(1)<<a) == 0 {
			same, other = other, same
			color = 1
		}
		rows := &pp3wideOrientedRows[orient][a]
		for ; same != 0; same &= same - 1 {
			row := int(rows[bitScanForward(same)] &^ 1)
			dst[count] = &weights[(row+color)*width]
			count++
		}
		for ; other != 0; other &= other - 1 {
			row := int(rows[bitScanForward(other)]) ^ color
			dst[count] = &weights[(row+2)*width]
			count++
		}
	}
	return count
}

func (pp *pp3wideCompactState) apply(n *NGNN1Network, dst []int16, before, after pp3widePawns, changed uint64, orient uint8) {
	nr := n.pp3wideRowPointers(pp.removed[:], before, changed, orient)
	na := n.pp3wideRowPointers(pp.added[:], after, changed, orient)
	if nr+na != 0 {
		ngnn16RefreshRows(dst, pp.removed[:nr], pp.added[:na])
	}
}

func (s *ngnn1State) refreshPP3Wide16(slot, p int, mirror uint8, dst []int16) {
	ngnn16AddRow(dst, s.pp3wideRefresh16(slot, p, mirror))
}

func (s *ngnn1State) pp3wideRefresh16(slot, p int, mirror uint8) []int16 {
	pp := s.pp3wide.compact
	pawns := s.pp3wide.frames[slot].pawns
	orient := uint8(p*2) + mirror/7
	entry := &pp.refresh[orient]
	if entry.sum == nil {
		entry.sum = make([]int16, s.network.hidden)
	}
	if changed := (entry.pawns[0] ^ pawns[0]) | (entry.pawns[1] ^ pawns[1]); changed != 0 {
		pp.apply(s.network, entry.sum, entry.pawns, pawns, changed, orient)
		entry.pawns = pawns
	}
	return entry.sum
}

func (s *ngnn1State) pushPP3Wide16(slot int, updates uint8, child []int16) {
	s.collectPP3Wide16(slot, updates, child)
}

func (s *ngnn1State) collectPP3Wide16(slot int, updates uint8, child []int16) (rows [2][]int16) {
	if updates == 0 {
		return rows
	}
	before := s.pp3wide.frames[s.frames[slot-1].slot].pawns
	after := s.pp3wide.frames[slot].pawns
	changed := (before[0] ^ after[0]) | (before[1] ^ after[1])
	if changed == 0 {
		return rows
	}

	// Only pairs incident to changed squares contribute to the delta.
	// Ignore distant pawns so transpositions and neighboring branches
	// with the same local move can share the computed row sum.
	affected := changed
	for dirty := changed; dirty != 0; dirty &= dirty - 1 {
		affected |= pp3widePairs.neighbors[bitScanForward(dirty)]
	}
	key := pp3wideDeltaKey{
		before: pp3widePawns{before[0] & affected, before[1] & affected},
		after:  pp3widePawns{after[0] & affected, after[1] & affected},
	}
	hash := key.before[0]*0x9e3779b97f4a7c15 ^ bits.RotateLeft64(key.before[1]*0xbf58476d1ce4e5b9, 13) ^
		bits.RotateLeft64(key.after[0]*0x94d049bb133111eb, 27) ^ bits.RotateLeft64(key.after[1]*0xd6e8feb86659fd93, 39)
	pp := s.pp3wide.compact
	width := s.network.hidden
	for p := 0; p < 2; p++ {
		if updates&(1<<p) == 0 {
			continue
		}
		key.orient = uint8(p*2) + s.pending[slot].contexts[p].mirror/7
		index := (hash ^ (hash >> 32) ^ (uint64(key.orient) * 0x9e3779b9)) & uint64(len(pp.deltas)-1)
		entry := &pp.deltas[index]
		if entry.key != key {
			if entry.value == nil {
				entry.value = make([]int16, width)
			} else {
				clear(entry.value)
			}
			pp.apply(s.network, entry.value, key.before, key.after, changed, key.orient)
			entry.key = key
		}
		if child != nil {
			ngnn16AddRow(child[p*width:][:width], entry.value)
		} else {
			rows[p] = entry.value
		}
	}
	return rows
}
