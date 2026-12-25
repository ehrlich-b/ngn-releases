//go:build amd64 && amd64.v3 && !purego && !race

package engine

const pp3wideThreatAVX2 = true

func applyPP3WideThreat16(dst, base []int16, wordRemove, wordAdd []*int16, removed, added []*int8, width int) {
	if len(dst)%128 != 0 || width != len(dst) {
		pp3wideThreatApplyGo(dst, base, wordRemove, wordAdd, removed, added, width)
		return
	}
	if ngnn16UseAVX512 && width%768 == 0 {
		pp3wideThreatApplyAVX512(dst, base, wordRemove, wordAdd, removed, added, width)
		return
	}
	pp3wideThreatApply(dst, base, wordRemove, wordAdd, removed, added, width)
}

//go:noescape
func pp3wideThreatApplyAVX512(dst, base []int16, wordRemove, wordAdd []*int16, removed, added []*int8, width int)

//go:noescape
func pp3wideThreatApply(dst, base []int16, wordRemove, wordAdd []*int16, removed, added []*int8, width int)

func pp3wideThreatApplyWide(dst, base []int32, wordRemove, wordAdd []*int16, removed, added []*int8, width int) {
	if len(dst)%64 != 0 || width%64 != 0 {
		pp3wideThreatApplyGo(dst, base, wordRemove, wordAdd, removed, added, width)
		return
	}
	pp3wideThreatApply32AVX2(dst, base, wordRemove, wordAdd, removed, added, width)
}

//go:noescape
func pp3wideThreatApply32AVX2(dst, base []int32, wordRemove, wordAdd []*int16, removed, added []*int8, width int)

//go:noescape
func ngp2MovePSQT(dst, src, remove0, remove1, add0, add1 *[ngp2Buckets]int32)
