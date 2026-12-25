//go:build amd64 && amd64.v3 && !purego && !race

#include "textflag.h"
#include "go_asm.h"

// Stack layout, as offsets from SP. The two views start at fromView and
// toView; each has the masks below, one bit per slot.
#define board 0
#define occ 0
#define in 8
#define slide 16
#define king 24
#define mark 32
#define fromView 64
#define toView 104
#define lines0 144
#define lines1 152
#define flip0 160
#define flip1 168
#define weights 176
#define width 184
#define toOut 192
#define toIn 200
#define goneOut 208
#define goneIn 216
#define blocked 224
#define beyond 232
#define opened 240
#define beyondFrom 248
#define fromIn 256

// Bits of one 32-byte half of a view, shifted into place and merged.
#define HALF2(half, view, merge) \
	VPSHUFB half(DI), Y0, Y4; \
	VPSHUFB half+64(DI), Y1, Y5; \
	VPSHUFB half+128(DI), Y2, Y6; \
	VPSHUFB half+192(DI), Y3, Y7; \
	VPOR Y4, Y5, Y4; \
	VPOR Y6, Y7, Y6; \
	VPOR Y4, Y6, Y4; \
	VPMOVMSKB Y4, R9; \
	VPADDB Y4, Y4, Y5; \
	VPMOVMSKB Y5, R10; \
	VPCMPEQB Y4, Y15, Y5; \
	VPMOVMSKB Y5, R11; \
	VPAND threatGeometry_attack+half(R8), Y4, Y5; \
	VPCMPEQB Y5, Y15, Y5; \
	VPMOVMSKB Y5, R12; \
	VPCMPEQB half(SI), Y14, Y5; \
	VPMOVMSKB Y5, R13; \
	merge(view)

#define LOW(view) \
	MOVQ R9, AX; \
	MOVQ R10, BX; \
	MOVQ R11, CX; \
	MOVQ R12, DX; \
	MOVQ R13, R15

#define HIGH(view) \
	SHLQ $32, R9; \
	SHLQ $32, R10; \
	SHLQ $32, R11; \
	SHLQ $32, R12; \
	SHLQ $32, R13; \
	ORQ R9, AX; \
	ORQ R10, BX; \
	ORQ R11, CX; \
	ORQ R12, DX; \
	ORQ R13, R15; \
	NOTQ CX; \
	NOTQ DX; \
	MOVQ CX, view+occ(SP); \
	MOVQ DX, view+in(SP); \
	MOVQ AX, view+slide(SP); \
	MOVQ BX, view+king(SP); \
	MOVQ R15, view+mark(SP)

// SI is the slot squares of the center, DI its shuffles, and Y14 holds the
// other square of the move.
#define VIEW2(center, other, view) \
	MOVQ center(R14), SI; \
	SHLQ $6, SI; \
	LEAQ threatGeometry_shuffle(R8)(SI*4), DI; \
	LEAQ threatGeometry_square(R8)(SI*1), SI; \
	VPBROADCASTB other(R14), Y14; \
	HALF2(0, view, LOW); \
	HALF2(32, view, HIGH)

#define VIEW512(center, other, view) \
	MOVQ center(R14), SI; \
	SHLQ $6, SI; \
	VMOVDQU64 threatGeometry_square(R8)(SI*1), Z1; \
	VPBROADCASTB other(R14), Z2; \
	VPMOVB2M Z1, K1; \
	KNOTQ K1, K1; \
	VPERMB.Z Z0, Z1, K1, Z3; \
	VPTESTMB Z3, Z3, K2; \
	VPTESTMB threatGeometry_attack(R8), Z3, K3; \
	VPMOVB2M Z3, K4; \
	VPTESTMB Z4, Z3, K5; \
	VPCMPEQB Z1, Z2, K6; \
	KMOVQ K2, view+occ(SP); \
	KMOVQ K3, view+in(SP); \
	KMOVQ K4, view+slide(SP); \
	KMOVQ K5, view+king(SP); \
	KMOVQ K6, view+mark(SP)

// Keep the nearest blocker of every ray and all knight slots. Each ray is one
// byte with its knight slot on top, so setting that bit gives every byte a
// lowest set bit, and no carry leaves a byte. R12 is the high bit of every
// byte and R13 the low bit.
#define NEAREST(blockers, dst) \
	MOVQ blockers, dst; \
	ORQ R12, dst; \
	MOVQ dst, R15; \
	NOTQ R15; \
	ADDQ R13, R15; \
	ANDQ R15, dst; \
	ORQ R12, dst; \
	ANDQ blockers, dst

// Append the row of one edge in one view. CX and DX are the attacker's and
// victim's squares, BX the attacker times 64 and DI the victim. The pointer
// is always stored; the count moves only if the row exists.
#define ROW(flip, lines, list, count) \
	MOVQ CX, R14; \
	XORQ flip(SP), R14; \
	ADDQ BX, R14; \
	SHLQ $6, R14; \
	ADDQ lines(SP), R14; \
	MOVQ DX, R13; \
	XORQ flip(SP), R13; \
	BZHIQ R13, threatLine_attacks(R14), R15; \
	POPCNTQ R15, R15; \
	ADDL threatLine_victims(R14)(DI*4), R15; \
	MOVWLZX R15, R14; \
	SHRL $16, R15; \
	IMULQ width(SP), R14; \
	ADDQ weights(SP), R14; \
	MOVQ R14, list(R8)(count*8); \
	CMPL R13, R15; \
	ADCQ $0, count

#define REMOVE() \
	ROW(flip0, lines0, pp3wideThreatRows_remove, R9); \
	ROW(flip1, lines1, pp3wideThreatRows__size+pp3wideThreatRows_remove, R10)

#define ADD() \
	ROW(flip0, lines0, pp3wideThreatRows_add, R11); \
	ROW(flip1, lines1, pp3wideThreatRows__size+pp3wideThreatRows_add, SI)

// Edges from the center: CX and BX stay fixed.
#define OUTGOING(loop, done, emit) \
	TESTQ AX, AX; \
	JZ done; \
loop: \
	TZCNTQ AX, DX; \
	MOVBLZX (R12)(DX*1), DX; \
	MOVBLZX board(SP)(DX*1), DI; \
	emit(); \
	BLSRQ AX, AX; \
	JNZ loop; \
done:

// Edges to the center: DX and DI stay fixed.
#define INCOMING(loop, done, emit) \
	TESTQ AX, AX; \
	JZ done; \
loop: \
	TZCNTQ AX, CX; \
	MOVBLZX (R12)(CX*1), CX; \
	MOVBLZX board(SP)(CX*1), BX; \
	SHLQ $6, BX; \
	emit(); \
	BLSRQ AX, AX; \
	JNZ loop; \
done:

// Edges across the center. The slider's byte selects its victim's byte.
#define ACROSS(seen, loop, done, emit) \
	TESTQ AX, AX; \
	JZ done; \
loop: \
	TZCNTQ AX, CX; \
	MOVQ CX, R15; \
	ANDQ $56, R15; \
	SHRXQ R15, seen(SP), DX; \
	TZCNTQ DX, DX; \
	XORQ $32, R15; \
	ADDQ R15, DX; \
	MOVBLZX (R12)(DX*1), DX; \
	MOVBLZX board(SP)(DX*1), DI; \
	MOVBLZX (R12)(CX*1), CX; \
	MOVBLZX board(SP)(CX*1), BX; \
	SHLQ $6, BX; \
	emit(); \
	BLSRQ AX, AX; \
	JNZ loop; \
done:

// near holds the nearest pieces when both changed squares block. Produce the
// sliders (sl) with a victim opposite, and the victims rotated by four rays
// to the slider's own byte (se).
// A byte of the rotated victims is nonzero exactly when adding 0x7f sets its
// high bit, and that bit spreads to the whole byte.
#define PIERCE(near, view, sl, se) \
	MOVQ view+mark(SP), DX; \
	ANDNQ near, DX, near; \
	MOVQ near, sl; \
	ANDQ view+in(SP), sl; \
	ANDQ view+slide(SP), sl; \
	MOVQ view+king(SP), DX; \
	ANDNQ near, DX, se; \
	ANDNQ se, R12, se; \
	ROLQ $32, se; \
	MOVQ R12, DX; \
	SUBQ R13, DX; \
	ADDQ se, DX; \
	ANDQ R12, DX; \
	MOVQ DX, R15; \
	SHRQ $7, R15; \
	ADDQ DX, DX; \
	SUBQ R15, DX; \
	ANDQ DX, sl

// func threatMoveRows(m *threatMove, vbmi bool)
TEXT ·threatMoveRows(SB), NOSPLIT, $264-9
	MOVQ m+0(FP), R14
	MOVQ threatMove_geometry(R14), R8
	MOVQ threatMove_board(R14), AX
	CMPB vbmi+8(FP), $0
	JNE wide
	VMOVDQU (AX), Y0
	VMOVDQU 32(AX), Y2
	VMOVDQU Y0, board(SP)
	VMOVDQU Y2, board+32(SP)
	VPXOR Y15, Y15, Y15
	VMOVDQU threatGeometry_class(R8), Y4
	VPSHUFB Y0, Y4, Y0
	VPSHUFB Y2, Y4, Y2
	VPERM2I128 $0x11, Y0, Y0, Y1
	VPERM2I128 $0x00, Y0, Y0, Y0
	VPERM2I128 $0x11, Y2, Y2, Y3
	VPERM2I128 $0x00, Y2, Y2, Y2
	VIEW2(threatMove_from, threatMove_to, fromView)
	VIEW2(threatMove_to, threatMove_from, toView)
	JMP edges

wide:
	VMOVDQU64 (AX), Z0
	VMOVDQU64 Z0, board(SP)
	VBROADCASTI32X4 threatGeometry_class(R8), Z4
	VPSHUFB Z0, Z4, Z0
	MOVL $const_threatClassKing, BX
	VPBROADCASTB BX, Z4
	VIEW512(threatMove_from, threatMove_to, fromView)
	VIEW512(threatMove_to, threatMove_from, toView)

edges:
	VZEROUPPER
	MOVQ threatMove_lines(R14), AX
	MOVQ AX, lines0(SP)
	ADDQ $(13*64*64), AX
	MOVQ AX, lines1(SP)
	MOVQ threatMove_flips(R14), AX
	MOVQ threatMove_flips+8(R14), BX
	MOVQ AX, flip0(SP)
	MOVQ BX, flip1(SP)
	MOVQ threatMove_weights(R14), AX
	MOVQ threatMove_width(R14), BX
	MOVQ AX, weights(SP)
	MOVQ BX, width(SP)
	MOVQ $0x8080808080808080, R12
	MOVQ $0x0101010101010101, R13

	// The destination after the move: the source is open.
	MOVQ toView+occ(SP), AX
	MOVQ toView+mark(SP), BX
	ANDNQ AX, BX, CX
	NEAREST(CX, DX)
	MOVQ threatMove_placed(R14), DI
	MOVQ toView+king(SP), CX
	ANDNQ DX, CX, CX
	ANDQ threatGeometry_reach(R8)(DI*8), CX
	MOVQ CX, toOut(SP)
	ANDQ toView+in(SP), DX
	ANDQ threatGeometry_target(R8)(DI*8), DX
	MOVQ DX, toIn(SP)

	// The destination before the move: the source blocks.
	NEAREST(AX, SI)
	ANDNQ SI, BX, SI
	MOVQ threatMove_victim(R14), DI
	MOVQ toView+king(SP), CX
	ANDNQ SI, CX, CX
	ANDQ threatGeometry_reach(R8)(DI*8), CX
	MOVQ CX, goneOut(SP)
	MOVQ SI, CX
	ANDQ toView+in(SP), CX
	ANDQ threatGeometry_target(R8)(DI*8), CX
	MOVQ CX, goneIn(SP)
	PIERCE(SI, toView, R9, R10)
	XORL CX, CX
	TESTQ DI, DI
	CMOVQNE CX, R9
	MOVQ R9, blocked(SP)
	MOVQ R10, beyond(SP)

	// The source with the destination blocking.
	MOVQ fromView+occ(SP), AX
	MOVQ AX, BX
	ORQ fromView+mark(SP), BX
	NEAREST(BX, SI)
	PIERCE(SI, fromView, R9, R10)
	MOVQ R9, opened(SP)
	MOVQ R10, beyondFrom(SP)

	// The source before the move.
	NEAREST(AX, DX)
	MOVQ threatMove_mover(R14), BX
	MOVQ fromView+in(SP), CX
	ANDQ DX, CX
	ANDQ threatGeometry_target(R8)(BX*8), CX
	MOVQ CX, fromIn(SP)
	MOVQ fromView+king(SP), AX
	ANDNQ DX, AX, AX
	ANDQ threatGeometry_reach(R8)(BX*8), AX

	MOVQ threatMove_from(R14), CX
	MOVQ CX, R12
	SHLQ $6, R12
	LEAQ threatGeometry_square(R8)(R12*1), R12
	MOVQ R8, toView(SP)
	MOVQ R14, fromView(SP)
	MOVQ threatMove_rows(R14), R8
	XORL R9, R9
	XORL R10, R10
	XORL R11, R11
	XORL SI, SI
	SHLQ $6, BX
	OUTGOING(fromOutLoop, fromOutDone, REMOVE)
	MOVQ fromView(SP), R14
	MOVQ fromIn(SP), AX
	MOVQ threatMove_from(R14), DX
	MOVQ threatMove_mover(R14), DI
	INCOMING(fromInLoop, fromInDone, REMOVE)
	MOVQ opened(SP), AX
	ACROSS(beyondFrom, openedLoop, openedDone, ADD)
	MOVQ fromView(SP), R14
	MOVQ toView(SP), R13
	MOVQ threatMove_to(R14), CX
	MOVQ CX, R12
	SHLQ $6, R12
	LEAQ threatGeometry_square(R13)(R12*1), R12
	MOVQ threatMove_placed(R14), BX
	SHLQ $6, BX
	MOVQ toOut(SP), AX
	OUTGOING(toOutLoop, toOutDone, ADD)
	MOVQ fromView(SP), R14
	MOVQ threatMove_to(R14), DX
	MOVQ threatMove_placed(R14), DI
	MOVQ toIn(SP), AX
	INCOMING(toInLoop, toInDone, ADD)
	MOVQ blocked(SP), AX
	ACROSS(beyond, blockedLoop, blockedDone, REMOVE)
	MOVQ fromView(SP), R14
	CMPQ threatMove_victim(R14), $0
	JEQ finish
	MOVQ threatMove_to(R14), CX
	MOVQ threatMove_victim(R14), BX
	SHLQ $6, BX
	MOVQ goneOut(SP), AX
	OUTGOING(goneOutLoop, goneOutDone, REMOVE)
	MOVQ fromView(SP), R14
	MOVQ threatMove_to(R14), DX
	MOVQ threatMove_victim(R14), DI
	MOVQ goneIn(SP), AX
	INCOMING(goneInLoop, goneInDone, REMOVE)
finish:
	MOVQ R9, pp3wideThreatRows_removed(R8)
	MOVQ R10, pp3wideThreatRows__size+pp3wideThreatRows_removed(R8)
	MOVQ R11, pp3wideThreatRows_added(R8)
	MOVQ SI, pp3wideThreatRows__size+pp3wideThreatRows_added(R8)
	RET

// AVX512_VBMI is CPUID leaf 7, ECX bit 1.
TEXT ·threatHasVBMI(SB), NOSPLIT, $0-1
	MOVL $7, AX
	XORL CX, CX
	CPUID
	SHRL $1, CX
	ANDL $1, CX
	MOVB CX, ret+0(FP)
	RET

// func ngp2MovePSQT(dst, src, remove0, remove1, add0, add1 *[8]int32)
TEXT ·ngp2MovePSQT(SB), NOSPLIT, $0-48
	MOVQ dst+0(FP), DI
	MOVQ src+8(FP), SI
	MOVQ remove0+16(FP), AX
	MOVQ remove1+24(FP), BX
	MOVQ add0+32(FP), CX
	MOVQ add1+40(FP), DX
	VMOVDQU (SI), Y0
	VPSUBD (AX), Y0, Y0
	VPSUBD (BX), Y0, Y0
	VPADDD (CX), Y0, Y0
	VPADDD (DX), Y0, Y0
	VMOVDQU Y0, (DI)
	VZEROUPPER
	RET
