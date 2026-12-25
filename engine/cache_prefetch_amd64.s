//go:build amd64 && !purego && !race

#include "textflag.h"

TEXT ·prefetchTTCluster(SB), NOSPLIT, $0-8
	MOVQ cluster+0(FP), AX
	PREFETCHT0 (AX)
	RET

TEXT ·prefetchSearchEntries(SB), NOSPLIT, $0-16
	MOVQ cluster+0(FP), AX
	MOVQ eval+8(FP), CX
	PREFETCHT0 (AX)
	PREFETCHT0 (CX)
	RET
