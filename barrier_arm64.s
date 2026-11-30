#include "textflag.h"

// func validateLeafRun(checks *leafVersionCheck, count int) bool
TEXT ·validateLeafRun(SB), NOSPLIT, $0-17
	MOVD checks+0(FP), R0
	MOVD count+8(FP), R1
	// DMB ISHLD: order all prior payload loads before reading closing versions.
	DMB  $0x9
	CMP  $2, R1
	BLT  tail

loop2:
	LDP.P 32(R0), (R2, R3)   // R2 = checks[0].addr, R3 = checks[0].v1; R0 += 32
	LDP   -16(R0), (R4, R5)  // R4 = checks[1].addr, R5 = checks[1].v1
	MOVD  (R2), R6           // Load version 0
	MOVD  (R4), R7           // Load version 1 in parallel
	EOR   R3, R6, R6
	EOR   R5, R7, R7
	ORR   R6, R7, R6
	CBNZ  R6, fail
	SUB   $2, R1, R1
	CMP   $2, R1
	BGE   loop2

tail:
	CBZ   R1, ok
	LDP   (R0), (R2, R3)
	MOVD  (R2), R4
	CMP   R3, R4
	BNE   fail

ok:
	MOVD $1, R0
	MOVB R0, ret+16(FP)
	RET

fail:
	MOVB ZR, ret+16(FP)
	RET

// func loadLoadFence()
TEXT ·loadLoadFence(SB), NOSPLIT, $0-0
	DMB $0x9
	RET
