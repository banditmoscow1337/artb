#include "textflag.h"

// func loadLoadFence()
TEXT ·loadLoadFence(SB), NOSPLIT, $0-0
	// FENCE R, R (pred=R=0x2, succ=R=0x2, opcode=MISC-MEM=0x0f).
	// Encoded with WORD so it assembles on Go 1.24+ as well as Go 1.27+.
	WORD $0x0220000f
	RET
