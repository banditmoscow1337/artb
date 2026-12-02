#include "textflag.h"

// func reverseCopy8(dst, src unsafe.Pointer, n int)
TEXT ·reverseCopy8(SB), NOSPLIT, $0-24
	MOVD dst+0(FP), R0
	MOVD src+8(FP), R1
	MOVD n+16(FP), R2
	CMP  $0, R2
	BLE  done
	LSL  $3, R2, R7
	ADD  R7, R1, R1

	CMP  $4, R2
	BLT  tail2

loop4:
	SUB  $32, R1, R1
	LDP  16(R1), (R3, R4)    // R3 = src[k-2], R4 = src[k-1]
	LDP  (R1), (R5, R6)      // R5 = src[k-4], R6 = src[k-3]
	STP  (R4, R3), (R0)      // dst[0] = src[k-1], dst[1] = src[k-2]
	STP  (R6, R5), 16(R0)    // dst[2] = src[k-3], dst[3] = src[k-4]
	ADD  $32, R0, R0
	SUB  $4, R2, R2
	CMP  $4, R2
	BGE  loop4

tail2:
	CMP  $2, R2
	BLT  tail1
	SUB  $16, R1, R1
	LDP  (R1), (R3, R4)
	STP  (R4, R3), (R0)
	ADD  $16, R0, R0
	SUB  $2, R2, R2

tail1:
	CBZ  R2, done
	SUB  $8, R1, R1
	MOVD (R1), R3
	MOVD R3, (R0)

done:
	RET
