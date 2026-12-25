//go:build !amd64 || purego || race

package engine

const ngp2AVX2Build = false

func ngp2Positional(h *ngp2Head, us, them []int32, l1Out *[ngp2L1 - 1]byte) int64 {
	return ngp2PositionalGo(h, us, them, l1Out)
}

func ngp2PositionalCompact(h *ngp2Head, us, them []int16, l1Out *[ngp2L1 - 1]byte) int64 {
	return ngp2PositionalCompactGo(h, us, them, l1Out)
}
