//go:build !amd64 || !amd64.v3 || purego || race

package engine

const pp3wideThreatAVX2 = false

func applyPP3WideThreat16(dst, base []int16, wordRemove, wordAdd []*int16, removed, added []*int8, width int) {
	pp3wideThreatApplyGo(dst, base, wordRemove, wordAdd, removed, added, width)
}

func pp3wideThreatApplyWide(dst, base []int32, wordRemove, wordAdd []*int16, removed, added []*int8, width int) {
	pp3wideThreatApplyGo(dst, base, wordRemove, wordAdd, removed, added, width)
}

func ngp2MovePSQT(dst, src, remove0, remove1, add0, add1 *[ngp2Buckets]int32) {
	ngp2MovePSQTGo(dst, src, remove0, remove1, add0, add1)
}
