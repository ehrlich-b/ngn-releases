package engine

var ngp2KB16 = [64]byte{
	0, 1, 2, 3, 3, 2, 1, 0, 4, 5, 6, 7, 7, 6, 5, 4,
	8, 8, 9, 9, 9, 9, 8, 8, 10, 10, 11, 11, 11, 11, 10, 10,
	12, 12, 13, 13, 13, 13, 12, 12, 12, 12, 13, 13, 13, 13, 12, 12,
	14, 14, 15, 15, 15, 15, 14, 14, 14, 14, 15, 15, 15, 15, 14, 14,
}

func (n *NGNN1Network) fileThreats() *pp3wideThreatWeights {
	if n.ngp2 == nil {
		return nil
	}
	return n.ngp2.fileThreats
}

type ngp2ThreatProof struct {
	margins      [][]int64
	margin       int64
	bucket, lane int
}

// At most one occupied victim contributes on a ray. For leapers, each
// destination is its own group. Zero is always a candidate in each group.
func (n *NGNN1Network) threatProof() *ngp2ThreatProof {
	h := n.hidden
	rows, table := threatRows(), n.fileThreats()
	totals := make([]ngp2Bounds, ngnn1Features*h)
	bounds := make([]ngp2Bounds, h)
	for a := range rows {
		for s := range rows[a] {
			groups := map[[2]int][]int{}
			for d := range rows[a][s] {
				dx, dy := d%8-s%8, d/8-s/8
				if a%6 >= 2 {
					dx, dy = clampDirection(dx), clampDirection(dy)
				}
				key := [2]int{dx, dy}
				for _, row := range rows[a][s][d] {
					if row != 0 {
						groups[key] = append(groups[key], int(row-1))
					}
				}
			}
			offset := (64*a + s) * h
			for _, ids := range groups {
				clear(bounds)
				for _, id := range ids {
					for j, w := range table.weights[id*h:][:h] {
						bounds[j].low = min(bounds[j].low, int64(w))
						bounds[j].high = max(bounds[j].high, int64(w))
					}
				}
				for j, b := range bounds {
					totals[offset+j].low += b.low
					totals[offset+j].high += b.high
				}
			}
		}
	}
	base := make([]ngp2Bounds, h)
	for j, bias := range n.bias {
		base[j] = ngp2Bounds{int64(bias), int64(bias)}
	}
	for row := 0; row < pp3wideRows; row += 4 {
		clear(bounds)
		for i := 0; i < 4; i++ {
			for j, w := range n.pp3wideRow(row + i) {
				bounds[j].low = min(bounds[j].low, int64(w))
				bounds[j].high = max(bounds[j].high, int64(w))
			}
		}
		for j, b := range bounds {
			base[j].low += b.low
			base[j].high += b.high
		}
	}
	proof := &ngp2ThreatProof{margins: make([][]int64, n.kingBuckets), margin: 32767}
	sums := make([]ngp2Bounds, h)
	for kb := range proof.margins {
		copy(sums, base)
		for sq := 0; sq < 64; sq++ {
			clear(bounds)
			for a := 0; a < 12; a++ {
				source := a*64 + sq
				for j, w := range n.row(kb*ngnn1Features + source) {
					t := totals[source*h+j]
					bounds[j].low = min(bounds[j].low, int64(w)+t.low)
					bounds[j].high = max(bounds[j].high, int64(w)+t.high)
				}
			}
			for j, b := range bounds {
				sums[j].low += b.low
				sums[j].high += b.high
			}
		}
		proof.margins[kb] = make([]int64, h)
		for j, b := range sums {
			margin := min(32767-b.high, b.low+32768)
			proof.margins[kb][j] = margin
			if margin < proof.margin {
				proof.margin, proof.bucket, proof.lane = margin, kb, j
			}
		}
	}
	return proof
}

func clampDirection(x int) int { return max(-1, min(1, x)) }
