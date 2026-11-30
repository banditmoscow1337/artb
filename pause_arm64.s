#include "textflag.h"

// func cpuPause(cycles uint32)
TEXT ·cpuPause(SB), NOSPLIT, $0-4
	MOVWU cycles+0(FP), R0
	CBZ   R0, done
loop:
	YIELD
	SUB   $1, R0, R0
	CBNZ  R0, loop
done:
	RET
