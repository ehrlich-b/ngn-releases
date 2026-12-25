//go:build !amd64 || !amd64.v3 || purego || race

package engine

type threatGeometry struct{}

func threatGeometryTable() *threatGeometry { return nil }

func (r *threatPairRows) delta(before, after *Bitboard, changed uint64, _ Move, flips *[2]int) {
	r.deltaGo(before, after, changed, flips)
}
