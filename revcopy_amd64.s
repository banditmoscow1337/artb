#include "textflag.h"

// func reverseCopy8(dst, src unsafe.Pointer, n int)
TEXT ·reverseCopy8(SB), NOSPLIT, $0-24
	MOVQ dst+0(FP), DI
	MOVQ src+8(FP), SI
	MOVQ n+16(FP), CX
	TESTQ CX, CX
	JLE  done
	LEAQ (SI)(CX*8), SI

	CMPQ CX, $4
	JL   tail1

loop4:
	SUBQ $32, SI
	MOVQ 24(SI), AX
	MOVQ 16(SI), BX
	MOVQ 8(SI), DX
	MOVQ (SI), R8
	MOVQ AX, (DI)
	MOVQ BX, 8(DI)
	MOVQ DX, 16(DI)
	MOVQ R8, 24(DI)
	ADDQ $32, DI
	SUBQ $4, CX
	CMPQ CX, $4
	JGE  loop4

tail1:
	TESTQ CX, CX
	JZ   done
tail1_loop:
	SUBQ $8, SI
	MOVQ (SI), AX
	MOVQ AX, (DI)
	ADDQ $8, DI
	DECQ CX
	JNZ  tail1_loop

done:
	RET
