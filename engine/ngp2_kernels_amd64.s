//go:build amd64 && !purego && !race

#include "textflag.h"
#include "go_asm.h"

// Convert 16 wide accumulators to contiguous words. Signed packing can
// saturate here because its endpoints both lie outside the activation range.
#define FT_WORDS(offset, dst) \
	VMOVDQU offset(SI), dst; \
	VMOVDQU offset+32(SI), Y6; \
	VPACKSSDW Y6, dst, dst; \
	VPERMQ $0xd8, dst, dst; \
	VPMAXSW Y15, dst, dst; \
	VPMINSW Y14, dst, dst

#define FT_OTHER_WORDS(offset, dst) \
	VMOVDQU offset(SI)(R8*1), dst; \
	VMOVDQU offset+32(SI)(R8*1), Y6; \
	VPACKSSDW Y6, dst, dst; \
	VPERMQ $0xd8, dst, dst; \
	VPMAXSW Y15, dst, dst; \
	VPMINSW Y14, dst, dst

// Input bytes are at most 127, so even the worst signed pair
// (-128*127 + -128*127) fits in int16 without saturation.
#define ACCUMULATE(offset, dst) \
	VPMADDUBSW offset(SI), Y8, Y9; \
	VPMADDWD Y13, Y9, Y9; \
	VPADDD Y9, dst, dst

#define PACK16(first, second, dst) \
	VPACKSSDW second, first, dst; \
	VPERMQ $0xd8, dst, dst

#define CLIP_DWORDS(v, cap) \
	VPMAXSD Y15, v, v; \
	VPMINSD cap, v, v

// About three quarters of the four-byte input groups are live, so the first
// layer multiplies all of them. Listing the live ones cost more than it saved.
// SI points 128 bytes into four groups' weights to keep offsets in one byte.
#define AVX2_GROUP(group, low, high) \
	VPBROADCASTD 4*group(DI), Y8; \
	VPMADDUBSW (64*group-128)(SI), Y8, Y9; \
	VPMADDUBSW (64*group-96)(SI), Y8, Y10; \
	VPMADDWD Y13, Y9, Y9; \
	VPMADDWD Y13, Y10, Y10; \
	VPADDD Y9, low, low; \
	VPADDD Y10, high, high

// One load of four groups and a shuffle for each cost fewer load slots than
// four broadcasts from memory: a core may read only two 64-byte rows a cycle.
#define VNNI_FOUR(group, a, b, c, d) \
	VBROADCASTI32X4 4*group(DI), Z8; \
	VPSHUFD $0x00, Z8, Z9; \
	VPSHUFD $0x55, Z8, Z10; \
	VPSHUFD $0xaa, Z8, Z11; \
	VPSHUFD $0xff, Z8, Z12; \
	VPDPBUSD 64*group(SI), Z9, a; \
	VPDPBUSD 64*group+64(SI), Z10, b; \
	VPDPBUSD 64*group+128(SI), Z11, c; \
	VPDPBUSD 64*group+192(SI), Z12, d

// VPDPBUSD disp(SI), Y12, Yacc in the VEX form of AVX-VNNI. The assembler
// only has the AVX-512 encoding. The low macro takes accumulators 0 to 7 and
// the high one 8 to 15, less 8.
#define VEX_DOT_LOW(disp, acc) BYTE $0xc4; BYTE $0xe2; BYTE $0x1d; BYTE $0x50; BYTE $(0x86 + 8*acc); LONG $(disp)
#define VEX_DOT_HIGH(disp, acc) BYTE $0xc4; BYTE $0x62; BYTE $0x1d; BYTE $0x50; BYTE $(0x86 + 8*acc); LONG $(disp)

#define VEX_GROUP(group, dot, low, high) \
	VPBROADCASTD 4*group(DI), Y12; \
	dot(64*group, low); \
	dot(64*group+32, high)

TEXT ·ngp2HeadSIMD(SB), $2080-56
	MOVQ h+0(FP), R12
	MOVQ width+24(FP), R8
	LEAQ inputs-2080(SP), DI
	MOVQ us+8(FP), SI
	MOVL $254, AX
	VMOVD AX, X14
	VPBROADCASTW X14, Y14
	VPXOR Y15, Y15, Y15
	XORL R10, R10
	CMPB mode+40(FP), $const_ngp2CompactVNNI
	JE vnni_start
	CMPB mode+40(FP), $const_ngp2CompactAVX2
	JAE compact_start
	SHLQ $1, R8                     // H/2 times sizeof(int32).
	MOVQ R8, CX
activate:
	FT_WORDS(0, Y0)
	FT_OTHER_WORDS(0, Y1)
	FT_WORDS(64, Y2)
	FT_OTHER_WORDS(64, Y3)
	VPMULLW Y1, Y0, Y0
	VPMULLW Y3, Y2, Y2
	VPSRLW $9, Y0, Y0
	VPSRLW $9, Y2, Y2
	VPACKUSWB Y2, Y0, Y0
	VPERMQ $0xd8, Y0, Y0
	VMOVDQU Y0, (DI)
	ADDQ $32, DI
	ADDQ $128, SI
	SUBQ $128, CX
	JNZ activate
	TESTL R10, R10
	JNZ head
	INCL R10
	MOVQ them+16(FP), SI
	MOVQ R8, CX
	JMP activate

compact_start:
	MOVQ R8, CX                     // H/2 times sizeof(int16).
compact_activate:
	// The product's high half after a shift by 7 is the product shifted
	// right by 9. The second factor needs no lower clip: a negative product
	// stays negative or zero, and the unsigned pack below makes it zero.
	VPMAXSW (SI), Y15, Y0
	VPMAXSW 32(SI), Y15, Y2
	VPMINSW Y14, Y0, Y0
	VPMINSW Y14, Y2, Y2
	VPSLLW $7, Y0, Y0
	VPSLLW $7, Y2, Y2
	VPMINSW (SI)(R8*1), Y14, Y1
	VPMINSW 32(SI)(R8*1), Y14, Y3
	VPMULHW Y1, Y0, Y0
	VPMULHW Y3, Y2, Y2
	VPACKUSWB Y2, Y0, Y0
	VPERMQ $0xd8, Y0, Y0
	VMOVDQU Y0, (DI)
	ADDQ $32, DI
	ADDQ $64, SI
	SUBQ $64, CX
	JNZ compact_activate
	TESTL R10, R10
	JNZ head
	INCL R10
	MOVQ them+16(FP), SI
	JMP compact_start

head:
	LEAQ inputs-2080(SP), DI
	MOVQ ngp2Head_affine(R12), SI
	TESTQ SI, SI
	JNZ affine

	// Four chains take four groups at a time. They add modulo 2^32; the
	// loader bounds the complete biased sum.
	MOVQ width+24(FP), CX
	SHRQ $4, CX
	MOVQ ngp2Head_l1Weight(R12), SI
	SUBQ $-128, SI
	VMOVDQU ngp2Head_l1Bias(R12), Y0
	VMOVDQU ngp2Head_l1Bias+32(R12), Y1
	MOVL $1, AX
	VMOVD AX, X13
	VPBROADCASTW X13, Y13
	VPXOR Y2, Y2, Y2
	VPXOR Y3, Y3, Y3
	VPXOR Y4, Y4, Y4
	VPXOR Y5, Y5, Y5
	VPXOR Y6, Y6, Y6
	VPXOR Y7, Y7, Y7
	CMPB mode+40(FP), $const_ngp2CompactAVXVNNI
	JE vex_start
avx2_groups:
	AVX2_GROUP(0, Y0, Y1)
	AVX2_GROUP(1, Y2, Y3)
	AVX2_GROUP(2, Y4, Y5)
	AVX2_GROUP(3, Y6, Y7)
	ADDQ $16, DI
	ADDQ $256, SI
	DECQ CX
	JNZ avx2_groups
avx2_merge:
	VPADDD Y4, Y0, Y0
	VPADDD Y5, Y1, Y1
	VPADDD Y6, Y2, Y2
	VPADDD Y7, Y3, Y3
	VPADDD Y2, Y0, Y0
	VPADDD Y3, Y1, Y1
	JMP l1_done

	// Each chain waits for its own last product, so six chains keep both
	// multipliers busy where four do not.
vex_start:
	SUBQ $128, SI
	VPXOR Y8, Y8, Y8
	VPXOR Y9, Y9, Y9
	VPXOR Y10, Y10, Y10
	VPXOR Y11, Y11, Y11
	SUBQ $3, CX
	JB vex_rest
vex_twelve:
	VEX_GROUP(0, VEX_DOT_LOW, 0, 1)
	VEX_GROUP(1, VEX_DOT_LOW, 2, 3)
	VEX_GROUP(2, VEX_DOT_LOW, 4, 5)
	VEX_GROUP(3, VEX_DOT_LOW, 6, 7)
	VEX_GROUP(4, VEX_DOT_HIGH, 0, 1)
	VEX_GROUP(5, VEX_DOT_HIGH, 2, 3)
	VEX_GROUP(6, VEX_DOT_LOW, 0, 1)
	VEX_GROUP(7, VEX_DOT_LOW, 2, 3)
	VEX_GROUP(8, VEX_DOT_LOW, 4, 5)
	VEX_GROUP(9, VEX_DOT_LOW, 6, 7)
	VEX_GROUP(10, VEX_DOT_HIGH, 0, 1)
	VEX_GROUP(11, VEX_DOT_HIGH, 2, 3)
	ADDQ $48, DI
	ADDQ $768, SI
	SUBQ $3, CX
	JAE vex_twelve
vex_rest:
	ADDQ $3, CX
	JZ vex_merge
vex_four:
	VEX_GROUP(0, VEX_DOT_LOW, 0, 1)
	VEX_GROUP(1, VEX_DOT_LOW, 2, 3)
	VEX_GROUP(2, VEX_DOT_LOW, 4, 5)
	VEX_GROUP(3, VEX_DOT_LOW, 6, 7)
	ADDQ $16, DI
	ADDQ $256, SI
	DECQ CX
	JNZ vex_four
vex_merge:
	VPADDD Y8, Y0, Y0
	VPADDD Y9, Y1, Y1
	VPADDD Y10, Y2, Y2
	VPADDD Y11, Y3, Y3
	JMP avx2_merge

vnni_start:
	VPBROADCASTW X14, Z14
	MOVQ R8, CX
vnni_block:
	// R8 is the byte length of one half, a multiple of 64. Each
	// iteration consumes exactly 64 bytes from each half, including
	// the final 32 output bytes at widths that are not multiples of 128.
	VPMAXSW (SI), Z15, Z1
	VPMAXSW (SI)(R8*1), Z15, Z2
	VPMINSW Z14, Z1, Z1
	VPMINSW Z14, Z2, Z2
	VPMULLW Z2, Z1, Z1
	VPSRLW $9, Z1, Z1
	VPMOVUSWB Z1, Y1
	VMOVDQU Y1, (DI)
	ADDQ $32, DI
	ADDQ $64, SI
	SUBQ $64, CX
	JNZ vnni_block
	TESTL R10, R10
	JNZ vnni_groups_start
	INCL R10
	MOVQ them+16(FP), SI
	MOVQ R8, CX
	JMP vnni_block
vnni_groups_start:
	LEAQ inputs-2080(SP), DI
	MOVQ ngp2Head_l1Weight(R12), SI
	MOVQ width+24(FP), CX
	SHRQ $6, CX
	VMOVDQU32 ngp2Head_l1Bias(R12), Z0
	VPXORD Z1, Z1, Z1
	VPXORD Z2, Z2, Z2
	VPXORD Z3, Z3, Z3
	VPXORD Z4, Z4, Z4
	VPXORD Z5, Z5, Z5
	VPXORD Z6, Z6, Z6
	VPXORD Z7, Z7, Z7
vnni_groups:
	VNNI_FOUR(0, Z0, Z1, Z2, Z3)
	VNNI_FOUR(4, Z4, Z5, Z6, Z7)
	VNNI_FOUR(8, Z0, Z1, Z2, Z3)
	VNNI_FOUR(12, Z4, Z5, Z6, Z7)
	ADDQ $64, DI
	ADDQ $1024, SI
	DECQ CX
	JNZ vnni_groups
	// Dot products and the merge use modulo-2^32 addition. The loader
	// bounds the complete biased sum to int32 for every output lane.
	VPADDD Z1, Z0, Z0
	VPADDD Z3, Z2, Z2
	VPADDD Z5, Z4, Z4
	VPADDD Z7, Z6, Z6
	VPADDD Z2, Z0, Z0
	VPADDD Z6, Z4, Z4
	VPADDD Z4, Z0, Z0
	VEXTRACTI32X4 $3, Z0, X2
	VPEXTRD $3, X2, AX
	MOVLQSX AX, R11
	MOVLQSX ngp2Head_skipWeight(R12), AX
	IMULQ AX, R11
	SARQ $12, R11

	MOVL $8128, AX
	VMOVD AX, X14
	VPBROADCASTD X14, Z14
	VPMAXSD Z15, Z0, Z0
	VPMINSD Z14, Z0, Z0
	VPSRLD $6, Z0, Z2
	VPMULLD Z0, Z0, Z0
	VPSRLD $19, Z0, Z0
	VPMOVUSDB Z0, X0
	VPMOVUSDB Z2, X2
	JMP l1_activation_done

l1_done:
	VEXTRACTI128 $1, Y1, X2
	VPEXTRD $3, X2, AX
	MOVLQSX AX, R11
	MOVLQSX ngp2Head_skipWeight(R12), AX
	IMULQ AX, R11
	SARQ $12, R11

	MOVL $8128, AX
	VMOVD AX, X14
	VPBROADCASTD X14, Y14
	CLIP_DWORDS(Y0, Y14)
	CLIP_DWORDS(Y1, Y14)
	VPSRLD $6, Y0, Y2
	VPSRLD $6, Y1, Y3
	VPMULLD Y0, Y0, Y0
	VPMULLD Y1, Y1, Y1
	VPSRLD $19, Y0, Y0
	VPSRLD $19, Y1, Y1
	PACK16(Y0, Y1, Y0)
	PACK16(Y2, Y3, Y2)
	VEXTRACTI128 $1, Y0, X1
	VEXTRACTI128 $1, Y2, X3
	VPACKUSWB X1, X0, X0
	VPACKUSWB X3, X2, X2
l1_activation_done:
	// Clear lane 15 of each half. Its raw value was used only by the skip.
	VPSLLDQ $1, X0, X0
	VPSRLDQ $1, X0, X0
	VPSLLDQ $1, X2, X2
	VPSRLDQ $1, X2, X2
	MOVQ l1Out+32(FP), DI
	TESTQ DI, DI
	JZ l2_setup
	// Write exactly lanes 0 through 14 using overlapping eight-byte stores.
	VMOVQ X2, (DI)
	VPSRLDQ $7, X2, X3
	VMOVQ X3, 7(DI)

l2_setup:
	LEAQ ngp2Head_l2Weight(R12), SI
	CMPB mode+40(FP), $const_ngp2CompactVNNI
	JE vnni_l2
	VMOVDQU X0, dual-32(SP)
	VMOVDQU X2, dual-16(SP)
	LEAQ dual-32(SP), DI
	MOVL $8, CX
	VMOVDQU ngp2Head_l2Bias(R12), Y0
	VMOVDQU ngp2Head_l2Bias+32(R12), Y1
	VMOVDQU ngp2Head_l2Bias+64(R12), Y2
	VMOVDQU ngp2Head_l2Bias+96(R12), Y3
	CMPB mode+40(FP), $const_ngp2CompactAVXVNNI
	JNE l2
vex_l2:
	VPBROADCASTD (DI), Y12
	VEX_DOT_LOW(0, 0)
	VEX_DOT_LOW(32, 1)
	VEX_DOT_LOW(64, 2)
	VEX_DOT_LOW(96, 3)
	ADDQ $4, DI
	ADDQ $128, SI
	DECL CX
	JNZ vex_l2
	JMP l2_done
l2:
	VPBROADCASTD (DI), Y8
	ACCUMULATE(0, Y0)
	ACCUMULATE(32, Y1)
	ACCUMULATE(64, Y2)
	ACCUMULATE(96, Y3)
	ADDQ $4, DI
	ADDQ $128, SI
	DECL CX
	JNZ l2
	JMP l2_done

// Replicate the four dwords of each activation vector across a Z register.
// Shuffle each dword into all lanes for its weight group, without a spill.
#define VNNI_L2(src, shuffle, offset, low, high) \
	VPSHUFD shuffle, src, Z8; \
	VPDPBUSD offset(SI), Z8, low; \
	VPDPBUSD offset+64(SI), Z8, high

vnni_l2:
	VSHUFI32X4 $0, Z0, Z0, Z16
	VSHUFI32X4 $0, Z2, Z2, Z17
	VMOVDQU32 ngp2Head_l2Bias(R12), Z0
	VMOVDQU32 ngp2Head_l2Bias+64(R12), Z2
	VPXORD Z4, Z4, Z4
	VPXORD Z5, Z5, Z5
	VNNI_L2(Z16, $0x00, 0, Z0, Z2)
	VNNI_L2(Z16, $0x55, 128, Z4, Z5)
	VNNI_L2(Z16, $0xaa, 256, Z0, Z2)
	VNNI_L2(Z16, $0xff, 384, Z4, Z5)
	VNNI_L2(Z17, $0x00, 512, Z0, Z2)
	VNNI_L2(Z17, $0x55, 640, Z4, Z5)
	VNNI_L2(Z17, $0xaa, 768, Z0, Z2)
	VNNI_L2(Z17, $0xff, 896, Z4, Z5)
	VPADDD Z4, Z0, Z0
	VPADDD Z5, Z2, Z2

	MOVL $127, AX
	VMOVD AX, X14
	VPBROADCASTD X14, Z14
	VPSRAD $6, Z0, Z0
	VPSRAD $6, Z2, Z2
	VPMAXSD Z15, Z0, Z0
	VPMINSD Z14, Z0, Z0
	VPMAXSD Z15, Z2, Z2
	VPMINSD Z14, Z2, Z2
	VPMOVUSDB Z0, X0
	VPMOVUSDB Z2, X2
	VINSERTI128 $1, X2, Y0, Y0
	MOVL $1, AX
	VMOVD AX, X13
	VPBROADCASTW X13, Y13
	JMP l3

l2_done:
	MOVL $127, AX
	VMOVD AX, X14
	VPBROADCASTD X14, Y14
	VPSRAD $6, Y0, Y0
	VPSRAD $6, Y1, Y1
	VPSRAD $6, Y2, Y2
	VPSRAD $6, Y3, Y3
	CLIP_DWORDS(Y0, Y14)
	CLIP_DWORDS(Y1, Y14)
	CLIP_DWORDS(Y2, Y14)
	CLIP_DWORDS(Y3, Y14)
	PACK16(Y0, Y1, Y0)
	PACK16(Y2, Y3, Y2)
	VPACKUSWB Y2, Y0, Y0
	VPERMQ $0xd8, Y0, Y0
l3:
	VPMADDUBSW ngp2Head_outputWeight(R12), Y0, Y0
	VPMADDWD Y13, Y0, Y0
	JMP output

affine:
	// Each vector partial sum fits signed int32 even without the bias:
	// at H=2048 each lane adds at most 256 products of 126 * 32768.
	MOVQ width+24(FP), CX
	XORQ R11, R11
	VPXOR Y0, Y0, Y0
affine_block:
	VPMOVZXBW (DI), Y1
	VPMADDWD (SI), Y1, Y1
	VPADDD Y1, Y0, Y0
	ADDQ $16, DI
	ADDQ $32, SI
	SUBQ $16, CX
	JNZ affine_block

output:
	// For affine, reduction without the bias can overflow int32 even
	// when the biased result is valid. Adding the bias modulo 2^32
	// before sign extension recovers the exact validated result.
	VEXTRACTI128 $1, Y0, X1
	VPADDD X1, X0, X0
	VPHADDD X0, X0, X0
	VPHADDD X0, X0, X0
	VMOVD X0, AX
	ADDL ngp2Head_outputBias(R12), AX
	MOVLQSX AX, AX
	ADDQ R11, AX
	MOVQ AX, ret+48(FP)
	VZEROUPPER
	RET

// AVX-VNNI is CPUID leaf 7, subleaf 1, EAX bit 4.
TEXT ·ngp2HasAVXVNNI(SB), NOSPLIT, $0-1
	MOVL $7, AX
	XORL CX, CX
	CPUID
	TESTL AX, AX
	JZ absent
	MOVL $7, AX
	MOVL $1, CX
	CPUID
	SHRL $4, AX
	ANDL $1, AX
	MOVB AX, ret+0(FP)
	RET
absent:
	MOVB $0, ret+0(FP)
	RET
