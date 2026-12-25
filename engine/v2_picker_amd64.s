//go:build amd64 && !purego && !race

#include "textflag.h"

// func v2BestScoreAVX2(scores *int32, n int) int
// The last block is scores[n-8:n], overlapping the one before it, so nothing past n is read. The overlap cannot change
// the maximum, and by the time the search for it reaches the last block the overlapped lanes are known not to hold it.
TEXT ·v2BestScoreAVX2(SB), NOSPLIT, $0-24
	MOVQ    scores+0(FP), SI
	MOVQ    n+8(FP), DX
	SUBQ    $8, DX
	VMOVDQU (SI)(DX*4), Y0
	XORQ    AX, AX

maxLoop:
	CMPQ    AX, DX
	JGE     maxDone
	VPMAXSD (SI)(AX*4), Y0, Y0
	ADDQ    $8, AX
	JMP     maxLoop

maxDone:
	VEXTRACTI128 $1, Y0, X1
	VPMAXSD      X1, X0, X0
	VPSHUFD      $0x4e, X0, X1
	VPMAXSD      X1, X0, X0
	VPSHUFD      $0xb1, X0, X1
	VPMAXSD      X1, X0, X0
	VPBROADCASTD X0, Y0
	XORQ         AX, AX

findLoop:
	CMPQ      AX, DX
	JGE       last
	VPCMPEQD  (SI)(AX*4), Y0, Y1
	VMOVMSKPS Y1, BX
	TESTL     BX, BX
	JNZ       found
	ADDQ      $8, AX
	JMP       findLoop

last:
	MOVQ      DX, AX
	VPCMPEQD  (SI)(AX*4), Y0, Y1
	VMOVMSKPS Y1, BX

found:
	BSFL BX, BX
	ADDQ BX, AX
	MOVQ AX, ret+16(FP)
	VZEROUPPER
	RET
