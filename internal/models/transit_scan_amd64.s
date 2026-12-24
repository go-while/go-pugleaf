//go:build amd64 && !purego

#include "textflag.h"

// Return the length in lines of the prefix with 128 bytes and CRLF,
// no leading dot, extra trailing CR, embedded LF or NUL. The caller
// restricts p to whole 130-byte candidates.
TEXT ·binaryRunAVX2(SB),NOSPLIT,$0-32
	MOVQ p_base+0(FP), SI
	MOVQ p_len+8(FP), DX
	XORQ AX, AX
	MOVL $0x0a0a0a0a, CX
	VMOVD CX, X0
	VPBROADCASTD X0, Y0
	VPXOR Y1, Y1, Y1
loop:
	CMPQ DX, $130
	JL done
	CMPW 128(SI), $0x0a0d
	JNE done
	CMPB 127(SI), $13
	JE done
	CMPB (SI), $46
	JE done
	VMOVDQU (SI), Y2
	VMOVDQU 32(SI), Y3
	VMOVDQU 64(SI), Y4
	VMOVDQU 96(SI), Y5
	VPCMPEQB Y0, Y2, Y6
	VPCMPEQB Y0, Y3, Y7
	VPCMPEQB Y0, Y4, Y8
	VPCMPEQB Y0, Y5, Y9
	// The unsigned minimum is zero iff any input byte is zero.
	VPMINUB Y2, Y3, Y2
	VPMINUB Y4, Y5, Y4
	VPOR Y6, Y7, Y6
	VPOR Y8, Y9, Y8
	VPMINUB Y2, Y4, Y2
	VPOR Y6, Y8, Y6
	VPCMPEQB Y1, Y2, Y2
	VPOR Y6, Y2, Y2
	VPTEST Y2, Y2
	JNZ done
	INCQ AX
	ADDQ $130, SI
	SUBQ $130, DX
	JMP loop
done:
	VZEROUPPER
	MOVQ AX, ret+24(FP)
	RET
