/*
Copyright (c) 2013-2018 Ronald de Man
Copyright (c) 2015 basil00
Modifications Copyright (c) 2016-2024 by Jon Dart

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

// WDL gives the side-to-move result from -2 (loss) to +2 (win).
// Values -1 and +1 are draws under the 50-move rule.
func (t *Tables) WDL(p Position) (int, bool) {
	if !p.legal() {
		return 0, false
	}
	value, status := t.wdl(&p)
	return value, status != 0
}

// DTZ gives signed plies to the next zeroing move. The sign gives the
// result and magnitudes above 100 indicate a cursed win or blessed loss.
func (t *Tables) DTZ(p Position) (int, bool) {
	if !p.legal() {
		return 0, false
	}
	return t.dtz(&p)
}

var zeroingDTZ = [5]int{-1, -101, 0, 101, 1}

func (t *Tables) captureWDL(p *Position, alpha, beta int) (int, bool) {
	var buffer [64]move
	for _, m := range p.moves(buffer[:0], true) {
		child, legal := p.play(m)
		if !legal {
			continue
		}
		v, ok := t.captureWDL(&child, -beta, -alpha)
		if !ok {
			return 0, false
		}
		if -v >= beta {
			return -v, true
		}
		alpha = max(alpha, -v)
	}
	v, status := t.probeTable(p, 0, false)
	return max(alpha, v), status != 0
}

// Status 2 means that a zeroing capture attains this result.
func (t *Tables) wdl(p *Position) (int, int) {
	bestCapture, bestEP := -3, -3
	var buffer [64]move
	for _, m := range p.moves(buffer[:0], true) {
		child, legal := p.play(m)
		if !legal {
			continue
		}
		childWDL, ok := t.captureWDL(&child, -2, -bestCapture)
		if !ok {
			return 0, 0
		}
		v := -childWDL
		if v == 2 {
			return 2, 2
		}
		if m.ep {
			bestEP = max(bestEP, v)
		} else {
			bestCapture = max(bestCapture, v)
		}
	}
	v, status := t.probeTable(p, 0, false)
	if status == 0 {
		return 0, 0
	}
	if bestEP > bestCapture {
		if bestEP > v {
			return bestEP, 2
		}
		bestCapture = bestEP
	}
	if bestCapture >= v {
		if bestCapture > 0 {
			return bestCapture, 2
		}
		return bestCapture, 1
	}
	// The table sees a stalemate when en passant is the only legal move.
	if bestEP > -3 && v == 0 && !p.inCheck(p.turn()) && !p.hasLegalMove(false) {
		return bestEP, 2
	}
	return v, 1
}

func (t *Tables) dtz(p *Position) (int, bool) {
	wdl, status := t.wdl(p)
	if status == 0 {
		return 0, false
	}
	if wdl == 0 || status == 2 {
		return zeroingDTZ[wdl+2], true
	}
	var buffer [256]move
	var moves []move
	if wdl > 0 && p.Pieces[p.turn()+Pawn] != 0 {
		moves = p.moves(buffer[:0], false)
		for _, m := range moves {
			if m.piece&7 != Pawn || m.capture != 0 {
				continue
			}
			child, legal := p.play(m)
			if !legal {
				continue
			}
			v, status := t.wdl(&child)
			if status == 0 {
				return 0, false
			}
			if -v == wdl {
				return zeroingDTZ[wdl+2], true
			}
		}
	}
	distance, status := t.probeTable(p, wdl, true)
	if status >= 0 {
		if wdl < 0 {
			distance = -distance
		}
		return zeroingDTZ[wdl+2] + distance, status != 0
	}

	// DTZ stores one side per subtable. Resolve the other side by searching
	// non-zeroing moves, whose children have the stored side to move.
	best := zeroingDTZ[wdl+2]
	if wdl > 0 {
		best = 1<<31 - 1
	}
	if moves == nil {
		moves = p.moves(buffer[:0], false)
	}
	for _, m := range moves {
		if m.capture != 0 || m.piece&7 == Pawn {
			continue
		}
		child, legal := p.play(m)
		if !legal {
			continue
		}
		value, ok := t.dtz(&child)
		if !ok {
			return 0, false
		}
		v := -value
		if v == 1 && child.Checkmate() {
			return 1, true
		}
		if wdl < 0 {
			best = min(best, v-1)
		} else if v > 0 {
			best = min(best, v+1)
		}
	}
	return best, best != 1<<31-1
}

// RootDTZ evaluates the position after a root move from the mover's
// perspective, adjusting the distance for the root move itself.
func (t *Tables) RootDTZ(child Position) (int, bool) {
	if child.Rule50 == 0 {
		wdl, ok := t.WDL(child)
		return zeroingDTZ[2-wdl], ok
	}
	dtz, ok := t.DTZ(child)
	dtz = -dtz
	switch {
	case dtz == 1 && child.Checkmate():
		return 1, ok
	case dtz > 0:
		dtz++
	case dtz < 0:
		dtz--
	}
	return dtz, ok
}
