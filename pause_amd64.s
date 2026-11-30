#include "textflag.h"

// func cpuPause(cycles uint32)
TEXT ·cpuPause(SB), NOSPLIT, $0-4
	MOVL  cycles+0(FP), AX
	TESTL AX, AX
	JZ    done
loop:
	PAUSE
	SUBL  $1, AX
	JNZ   loop
done:
	RET
