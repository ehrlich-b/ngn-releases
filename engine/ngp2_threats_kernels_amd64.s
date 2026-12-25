//go:build amd64 && amd64.v3 && !purego && !race

#include "textflag.h"

// Each lane block loads its parent once. The same registers receive the
// piece, pawn-pair and sign-extended threat rows before the child is stored.
#define LOAD16() \
	VMOVDQU 0(SI)(BX*2), Y0; \
	VMOVDQU 32(SI)(BX*2), Y1; \
	VMOVDQU 64(SI)(BX*2), Y2; \
	VMOVDQU 96(SI)(BX*2), Y3; \
	VMOVDQU 128(SI)(BX*2), Y4; \
	VMOVDQU 160(SI)(BX*2), Y5; \
	VMOVDQU 192(SI)(BX*2), Y6; \
	VMOVDQU 224(SI)(BX*2), Y7

#define STORE16() \
	VMOVDQU Y0, 0(DI)(BX*2); \
	VMOVDQU Y1, 32(DI)(BX*2); \
	VMOVDQU Y2, 64(DI)(BX*2); \
	VMOVDQU Y3, 96(DI)(BX*2); \
	VMOVDQU Y4, 128(DI)(BX*2); \
	VMOVDQU Y5, 160(DI)(BX*2); \
	VMOVDQU Y6, 192(DI)(BX*2); \
	VMOVDQU Y7, 224(DI)(BX*2)

#define WORD16(op) \
	op 0(AX)(BX*2), Y0, Y0; \
	op 32(AX)(BX*2), Y1, Y1; \
	op 64(AX)(BX*2), Y2, Y2; \
	op 96(AX)(BX*2), Y3, Y3; \
	op 128(AX)(BX*2), Y4, Y4; \
	op 160(AX)(BX*2), Y5, Y5; \
	op 192(AX)(BX*2), Y6, Y6; \
	op 224(AX)(BX*2), Y7, Y7

#define BYTE16(op) \
	VPMOVSXBW 0(AX)(BX*1), Y12; \
	VPMOVSXBW 16(AX)(BX*1), Y13; \
	VPMOVSXBW 32(AX)(BX*1), Y14; \
	VPMOVSXBW 48(AX)(BX*1), Y15; \
	op Y12, Y0, Y0; \
	op Y13, Y1, Y1; \
	op Y14, Y2, Y2; \
	op Y15, Y3, Y3; \
	VPMOVSXBW 64(AX)(BX*1), Y12; \
	VPMOVSXBW 80(AX)(BX*1), Y13; \
	VPMOVSXBW 96(AX)(BX*1), Y14; \
	VPMOVSXBW 112(AX)(BX*1), Y15; \
	op Y12, Y4, Y4; \
	op Y13, Y5, Y5; \
	op Y14, Y6, Y6; \
	op Y15, Y7, Y7

#define LOAD32() \
	VMOVDQU 0(SI)(BX*4), Y0; \
	VMOVDQU 32(SI)(BX*4), Y1; \
	VMOVDQU 64(SI)(BX*4), Y2; \
	VMOVDQU 96(SI)(BX*4), Y3; \
	VMOVDQU 128(SI)(BX*4), Y4; \
	VMOVDQU 160(SI)(BX*4), Y5; \
	VMOVDQU 192(SI)(BX*4), Y6; \
	VMOVDQU 224(SI)(BX*4), Y7

#define STORE32() \
	VMOVDQU Y0, 0(DI)(BX*4); \
	VMOVDQU Y1, 32(DI)(BX*4); \
	VMOVDQU Y2, 64(DI)(BX*4); \
	VMOVDQU Y3, 96(DI)(BX*4); \
	VMOVDQU Y4, 128(DI)(BX*4); \
	VMOVDQU Y5, 160(DI)(BX*4); \
	VMOVDQU Y6, 192(DI)(BX*4); \
	VMOVDQU Y7, 224(DI)(BX*4)

#define WORD32(op) \
	VPMOVSXWD 0(AX)(BX*2), Y8; \
	op Y8, Y0, Y0; \
	VPMOVSXWD 16(AX)(BX*2), Y9; \
	op Y9, Y1, Y1; \
	VPMOVSXWD 32(AX)(BX*2), Y10; \
	op Y10, Y2, Y2; \
	VPMOVSXWD 48(AX)(BX*2), Y11; \
	op Y11, Y3, Y3; \
	VPMOVSXWD 64(AX)(BX*2), Y8; \
	op Y8, Y4, Y4; \
	VPMOVSXWD 80(AX)(BX*2), Y9; \
	op Y9, Y5, Y5; \
	VPMOVSXWD 96(AX)(BX*2), Y10; \
	op Y10, Y6, Y6; \
	VPMOVSXWD 112(AX)(BX*2), Y11; \
	op Y11, Y7, Y7

#define BYTE32(op) \
	VPMOVSXBD 0(AX)(BX*1), Y8; \
	op Y8, Y0, Y0; \
	VPMOVSXBD 8(AX)(BX*1), Y9; \
	op Y9, Y1, Y1; \
	VPMOVSXBD 16(AX)(BX*1), Y10; \
	op Y10, Y2, Y2; \
	VPMOVSXBD 24(AX)(BX*1), Y11; \
	op Y11, Y3, Y3; \
	VPMOVSXBD 32(AX)(BX*1), Y8; \
	op Y8, Y4, Y4; \
	VPMOVSXBD 40(AX)(BX*1), Y9; \
	op Y9, Y5, Y5; \
	VPMOVSXBD 48(AX)(BX*1), Y10; \
	op Y10, Y6, Y6; \
	VPMOVSXBD 56(AX)(BX*1), Y11; \
	op Y11, Y7, Y7

#define ROWS(reg, end, label, next, update, op) \
	MOVQ reg, CX; \
	CMPQ CX, end; \
	JE next; \
label: \
	MOVQ (CX), AX; \
	update(op); \
	ADDQ $8, CX; \
	CMPQ CX, end; \
	JB label

TEXT ·pp3wideThreatApply(SB), NOSPLIT, $0-152
	MOVQ dst_base+0(FP), DI
	MOVQ base_base+24(FP), SI
	MOVQ wordRemove_base+48(FP), R8
	MOVQ wordRemove_len+56(FP), R9
	LEAQ (R8)(R9*8), R9
	MOVQ wordAdd_base+72(FP), R10
	MOVQ wordAdd_len+80(FP), R11
	LEAQ (R10)(R11*8), R11
	MOVQ removed_base+96(FP), R12
	MOVQ removed_len+104(FP), R13
	LEAQ (R12)(R13*8), R13
	MOVQ added_len+128(FP), R15
	MOVQ added_base+120(FP), AX
	LEAQ (AX)(R15*8), R15
	XORQ BX, BX
block16:
	LOAD16()
	ROWS(R8, R9, subWord16, addWords16, WORD16, VPSUBW)
addWords16:
	ROWS(R10, R11, addWord16, subBytes16, WORD16, VPADDW)
subBytes16:
	ROWS(R12, R13, subByte16, addBytes16, BYTE16, VPSUBW)
addBytes16:
	ROWS(added_base+120(FP), R15, addByte16, store16, BYTE16, VPADDW)
store16:
	STORE16()
	ADDQ $128, BX
	CMPQ BX, dst_len+8(FP)
	JB block16
	VZEROUPPER
	RET

#define LOAD512() \
	VMOVDQU64 0(SI)(BX*2), Z0; \
	VMOVDQU64 64(SI)(BX*2), Z1; \
	VMOVDQU64 128(SI)(BX*2), Z2; \
	VMOVDQU64 192(SI)(BX*2), Z3; \
	VMOVDQU64 256(SI)(BX*2), Z4; \
	VMOVDQU64 320(SI)(BX*2), Z5; \
	VMOVDQU64 384(SI)(BX*2), Z6; \
	VMOVDQU64 448(SI)(BX*2), Z7; \
	VMOVDQU64 512(SI)(BX*2), Z8; \
	VMOVDQU64 576(SI)(BX*2), Z9; \
	VMOVDQU64 640(SI)(BX*2), Z10; \
	VMOVDQU64 704(SI)(BX*2), Z11; \
	VMOVDQU64 768(SI)(BX*2), Z12; \
	VMOVDQU64 832(SI)(BX*2), Z13; \
	VMOVDQU64 896(SI)(BX*2), Z14; \
	VMOVDQU64 960(SI)(BX*2), Z15; \
	VMOVDQU64 1024(SI)(BX*2), Z16; \
	VMOVDQU64 1088(SI)(BX*2), Z17; \
	VMOVDQU64 1152(SI)(BX*2), Z18; \
	VMOVDQU64 1216(SI)(BX*2), Z19; \
	VMOVDQU64 1280(SI)(BX*2), Z20; \
	VMOVDQU64 1344(SI)(BX*2), Z21; \
	VMOVDQU64 1408(SI)(BX*2), Z22; \
	VMOVDQU64 1472(SI)(BX*2), Z23

#define STORE512() \
	VMOVDQU64 Z0, 0(DI)(BX*2); \
	VMOVDQU64 Z1, 64(DI)(BX*2); \
	VMOVDQU64 Z2, 128(DI)(BX*2); \
	VMOVDQU64 Z3, 192(DI)(BX*2); \
	VMOVDQU64 Z4, 256(DI)(BX*2); \
	VMOVDQU64 Z5, 320(DI)(BX*2); \
	VMOVDQU64 Z6, 384(DI)(BX*2); \
	VMOVDQU64 Z7, 448(DI)(BX*2); \
	VMOVDQU64 Z8, 512(DI)(BX*2); \
	VMOVDQU64 Z9, 576(DI)(BX*2); \
	VMOVDQU64 Z10, 640(DI)(BX*2); \
	VMOVDQU64 Z11, 704(DI)(BX*2); \
	VMOVDQU64 Z12, 768(DI)(BX*2); \
	VMOVDQU64 Z13, 832(DI)(BX*2); \
	VMOVDQU64 Z14, 896(DI)(BX*2); \
	VMOVDQU64 Z15, 960(DI)(BX*2); \
	VMOVDQU64 Z16, 1024(DI)(BX*2); \
	VMOVDQU64 Z17, 1088(DI)(BX*2); \
	VMOVDQU64 Z18, 1152(DI)(BX*2); \
	VMOVDQU64 Z19, 1216(DI)(BX*2); \
	VMOVDQU64 Z20, 1280(DI)(BX*2); \
	VMOVDQU64 Z21, 1344(DI)(BX*2); \
	VMOVDQU64 Z22, 1408(DI)(BX*2); \
	VMOVDQU64 Z23, 1472(DI)(BX*2)

#define WORD512(op) \
	op 0(AX)(BX*2), Z0, Z0; \
	op 64(AX)(BX*2), Z1, Z1; \
	op 128(AX)(BX*2), Z2, Z2; \
	op 192(AX)(BX*2), Z3, Z3; \
	op 256(AX)(BX*2), Z4, Z4; \
	op 320(AX)(BX*2), Z5, Z5; \
	op 384(AX)(BX*2), Z6, Z6; \
	op 448(AX)(BX*2), Z7, Z7; \
	op 512(AX)(BX*2), Z8, Z8; \
	op 576(AX)(BX*2), Z9, Z9; \
	op 640(AX)(BX*2), Z10, Z10; \
	op 704(AX)(BX*2), Z11, Z11; \
	op 768(AX)(BX*2), Z12, Z12; \
	op 832(AX)(BX*2), Z13, Z13; \
	op 896(AX)(BX*2), Z14, Z14; \
	op 960(AX)(BX*2), Z15, Z15; \
	op 1024(AX)(BX*2), Z16, Z16; \
	op 1088(AX)(BX*2), Z17, Z17; \
	op 1152(AX)(BX*2), Z18, Z18; \
	op 1216(AX)(BX*2), Z19, Z19; \
	op 1280(AX)(BX*2), Z20, Z20; \
	op 1344(AX)(BX*2), Z21, Z21; \
	op 1408(AX)(BX*2), Z22, Z22; \
	op 1472(AX)(BX*2), Z23, Z23

#define BYTE512(op) \
	VPMOVSXBW 0(AX)(BX*1), Z24; \
	VPMOVSXBW 32(AX)(BX*1), Z25; \
	VPMOVSXBW 64(AX)(BX*1), Z26; \
	VPMOVSXBW 96(AX)(BX*1), Z27; \
	op Z24, Z0, Z0; \
	op Z25, Z1, Z1; \
	op Z26, Z2, Z2; \
	op Z27, Z3, Z3; \
	VPMOVSXBW 128(AX)(BX*1), Z24; \
	VPMOVSXBW 160(AX)(BX*1), Z25; \
	VPMOVSXBW 192(AX)(BX*1), Z26; \
	VPMOVSXBW 224(AX)(BX*1), Z27; \
	op Z24, Z4, Z4; \
	op Z25, Z5, Z5; \
	op Z26, Z6, Z6; \
	op Z27, Z7, Z7; \
	VPMOVSXBW 256(AX)(BX*1), Z24; \
	VPMOVSXBW 288(AX)(BX*1), Z25; \
	VPMOVSXBW 320(AX)(BX*1), Z26; \
	VPMOVSXBW 352(AX)(BX*1), Z27; \
	op Z24, Z8, Z8; \
	op Z25, Z9, Z9; \
	op Z26, Z10, Z10; \
	op Z27, Z11, Z11; \
	VPMOVSXBW 384(AX)(BX*1), Z24; \
	VPMOVSXBW 416(AX)(BX*1), Z25; \
	VPMOVSXBW 448(AX)(BX*1), Z26; \
	VPMOVSXBW 480(AX)(BX*1), Z27; \
	op Z24, Z12, Z12; \
	op Z25, Z13, Z13; \
	op Z26, Z14, Z14; \
	op Z27, Z15, Z15; \
	VPMOVSXBW 512(AX)(BX*1), Z24; \
	VPMOVSXBW 544(AX)(BX*1), Z25; \
	VPMOVSXBW 576(AX)(BX*1), Z26; \
	VPMOVSXBW 608(AX)(BX*1), Z27; \
	op Z24, Z16, Z16; \
	op Z25, Z17, Z17; \
	op Z26, Z18, Z18; \
	op Z27, Z19, Z19; \
	VPMOVSXBW 640(AX)(BX*1), Z24; \
	VPMOVSXBW 672(AX)(BX*1), Z25; \
	VPMOVSXBW 704(AX)(BX*1), Z26; \
	VPMOVSXBW 736(AX)(BX*1), Z27; \
	op Z24, Z20, Z20; \
	op Z25, Z21, Z21; \
	op Z26, Z22, Z22; \
	op Z27, Z23, Z23

// All 768 lanes stay in registers, so each row is read once from start to end.
// Needs AVX-512F and AVX-512BW. The width is a multiple of 768.
TEXT ·pp3wideThreatApplyAVX512(SB), NOSPLIT, $0-152
	MOVQ dst_base+0(FP), DI
	MOVQ base_base+24(FP), SI
	MOVQ wordRemove_base+48(FP), R8
	MOVQ wordRemove_len+56(FP), R9
	LEAQ (R8)(R9*8), R9
	MOVQ wordAdd_base+72(FP), R10
	MOVQ wordAdd_len+80(FP), R11
	LEAQ (R10)(R11*8), R11
	MOVQ removed_base+96(FP), R12
	MOVQ removed_len+104(FP), R13
	LEAQ (R12)(R13*8), R13
	MOVQ added_len+128(FP), R15
	MOVQ added_base+120(FP), AX
	LEAQ (AX)(R15*8), R15
	XORQ BX, BX
block512:
	LOAD512()
	ROWS(R8, R9, subWord512, addWords512, WORD512, VPSUBW)
addWords512:
	ROWS(R10, R11, addWord512, subBytes512, WORD512, VPADDW)
subBytes512:
	ROWS(R12, R13, subByte512, addBytes512, BYTE512, VPSUBW)
addBytes512:
	ROWS(added_base+120(FP), R15, addByte512, store512, BYTE512, VPADDW)
store512:
	STORE512()
	ADDQ $768, BX
	CMPQ BX, dst_len+8(FP)
	JB block512
	VZEROUPPER
	RET

TEXT ·pp3wideThreatApply32AVX2(SB), NOSPLIT, $0-152
	MOVQ dst_base+0(FP), DI
	MOVQ base_base+24(FP), SI
	MOVQ wordRemove_base+48(FP), R8
	MOVQ wordRemove_len+56(FP), R9
	LEAQ (R8)(R9*8), R9
	MOVQ wordAdd_base+72(FP), R10
	MOVQ wordAdd_len+80(FP), R11
	LEAQ (R10)(R11*8), R11
	MOVQ removed_base+96(FP), R12
	MOVQ removed_len+104(FP), R13
	LEAQ (R12)(R13*8), R13
	MOVQ added_len+128(FP), R15
	MOVQ added_base+120(FP), AX
	LEAQ (AX)(R15*8), R15
	XORQ BX, BX
block32:
	LOAD32()
	ROWS(R8, R9, subWord32, addWords32, WORD32, VPSUBD)
addWords32:
	ROWS(R10, R11, addWord32, subBytes32, WORD32, VPADDD)
subBytes32:
	CMPQ BX, width+144(FP)
	JAE store32
	ROWS(R12, R13, subByte32, addBytes32, BYTE32, VPSUBD)
addBytes32:
	ROWS(added_base+120(FP), R15, addByte32, store32, BYTE32, VPADDD)
store32:
	STORE32()
	ADDQ $64, BX
	CMPQ BX, dst_len+8(FP)
	JB block32
	VZEROUPPER
	RET
