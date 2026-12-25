//go:build amd64 && !purego && !race

package engine

import (
	"os"
	"unsafe"
)

const ngp2AVX2Build = true

const (
	ngp2WideAVX2 = iota
	ngp2CompactAVX2
	ngp2CompactAVXVNNI // 256-bit dot products on processors without AVX-512.
	ngp2CompactVNNI
)

var ngp2UseAVXVNNI = os.Getenv("NGN_FORCE_AVX2") != "1" && ngnn7HasAVX2 && ngp2HasAVXVNNI()

func ngp2HasAVXVNNI() bool

//go:noescape
func ngp2HeadSIMD(h *ngp2Head, us, them unsafe.Pointer, width int, l1Out *[ngp2L1 - 1]byte, mode uint8) int64

func ngp2Positional(h *ngp2Head, us, them []int32, l1Out *[ngp2L1 - 1]byte) int64 {
	if ngnn7HasAVX2 {
		return ngp2HeadSIMD(h, unsafe.Pointer(&us[0]), unsafe.Pointer(&them[0]), len(us), l1Out, ngp2WideAVX2)
	}
	return ngp2PositionalGo(h, us, them, l1Out)
}

func ngp2PositionalCompact(h *ngp2Head, us, them []int16, l1Out *[ngp2L1 - 1]byte) int64 {
	if ngnn7HasAVX2 {
		mode := uint8(ngp2CompactAVX2)
		if ngnn7UseAVX512VNNI && h.affine == nil {
			mode = ngp2CompactVNNI
		} else if ngp2UseAVXVNNI {
			mode = ngp2CompactAVXVNNI
		}
		return ngp2HeadSIMD(h, unsafe.Pointer(&us[0]), unsafe.Pointer(&them[0]), len(us), l1Out, mode)
	}
	return ngp2PositionalCompactGo(h, us, them, l1Out)
}
