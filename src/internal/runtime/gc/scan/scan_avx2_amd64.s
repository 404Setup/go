// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

#include "go_asm.h"
#include "textflag.h"

// sizeClassToWords maps small size classes (1..26, <= 512 bytes) to object size in 8-byte words.
DATA ·sizeClassToWords+0(SB)/8, $0x0a08060403020100
DATA ·sizeClassToWords+8(SB)/8, $0x1a18161412100e0c
DATA ·sizeClassToWords+16(SB)/8, $0x34302c2824201e1c
DATA ·sizeClassToWords+24(SB)/8, $0x0000000000403c38
GLOBL ·sizeClassToWords(SB), RODATA|NOPTR, $32

// compress256Perm holds 16 32-byte VPERMD index vectors to pack 4 uint64 lanes
// according to a 4-bit mask m in [0..15].
DATA ·compress256Perm+0(SB)/8, $0x0000000100000000
DATA ·compress256Perm+8(SB)/8, $0x0000000100000000
DATA ·compress256Perm+16(SB)/8, $0x0000000100000000
DATA ·compress256Perm+24(SB)/8, $0x0000000100000000

// m = 1 (0001): lane 0
DATA ·compress256Perm+32(SB)/8, $0x0000000100000000
DATA ·compress256Perm+40(SB)/8, $0x0000000100000000
DATA ·compress256Perm+48(SB)/8, $0x0000000100000000
DATA ·compress256Perm+56(SB)/8, $0x0000000100000000

// m = 2 (0010): lane 1
DATA ·compress256Perm+64(SB)/8, $0x0000000300000002
DATA ·compress256Perm+72(SB)/8, $0x0000000100000000
DATA ·compress256Perm+80(SB)/8, $0x0000000100000000
DATA ·compress256Perm+88(SB)/8, $0x0000000100000000

// m = 3 (0011): lanes 0, 1
DATA ·compress256Perm+96(SB)/8, $0x0000000100000000
DATA ·compress256Perm+104(SB)/8, $0x0000000300000002
DATA ·compress256Perm+112(SB)/8, $0x0000000100000000
DATA ·compress256Perm+120(SB)/8, $0x0000000100000000

// m = 4 (0100): lane 2
DATA ·compress256Perm+128(SB)/8, $0x0000000500000004
DATA ·compress256Perm+136(SB)/8, $0x0000000100000000
DATA ·compress256Perm+144(SB)/8, $0x0000000100000000
DATA ·compress256Perm+152(SB)/8, $0x0000000100000000

// m = 5 (0101): lanes 0, 2
DATA ·compress256Perm+160(SB)/8, $0x0000000100000000
DATA ·compress256Perm+168(SB)/8, $0x0000000500000004
DATA ·compress256Perm+176(SB)/8, $0x0000000100000000
DATA ·compress256Perm+184(SB)/8, $0x0000000100000000

// m = 6 (0110): lanes 1, 2
DATA ·compress256Perm+192(SB)/8, $0x0000000300000002
DATA ·compress256Perm+200(SB)/8, $0x0000000500000004
DATA ·compress256Perm+208(SB)/8, $0x0000000100000000
DATA ·compress256Perm+216(SB)/8, $0x0000000100000000

// m = 7 (0111): lanes 0, 1, 2
DATA ·compress256Perm+224(SB)/8, $0x0000000100000000
DATA ·compress256Perm+232(SB)/8, $0x0000000300000002
DATA ·compress256Perm+240(SB)/8, $0x0000000500000004
DATA ·compress256Perm+248(SB)/8, $0x0000000100000000

// m = 8 (1000): lane 3
DATA ·compress256Perm+256(SB)/8, $0x0000000700000006
DATA ·compress256Perm+264(SB)/8, $0x0000000100000000
DATA ·compress256Perm+272(SB)/8, $0x0000000100000000
DATA ·compress256Perm+280(SB)/8, $0x0000000100000000

// m = 9 (1001): lanes 0, 3
DATA ·compress256Perm+288(SB)/8, $0x0000000100000000
DATA ·compress256Perm+296(SB)/8, $0x0000000700000006
DATA ·compress256Perm+304(SB)/8, $0x0000000100000000
DATA ·compress256Perm+312(SB)/8, $0x0000000100000000

// m = 10 (1010): lanes 1, 3
DATA ·compress256Perm+320(SB)/8, $0x0000000300000002
DATA ·compress256Perm+328(SB)/8, $0x0000000700000006
DATA ·compress256Perm+336(SB)/8, $0x0000000100000000
DATA ·compress256Perm+344(SB)/8, $0x0000000100000000

// m = 11 (1011): lanes 0, 1, 3
DATA ·compress256Perm+352(SB)/8, $0x0000000100000000
DATA ·compress256Perm+360(SB)/8, $0x0000000300000002
DATA ·compress256Perm+368(SB)/8, $0x0000000700000006
DATA ·compress256Perm+376(SB)/8, $0x0000000100000000

// m = 12 (1100): lanes 2, 3
DATA ·compress256Perm+384(SB)/8, $0x0000000500000004
DATA ·compress256Perm+392(SB)/8, $0x0000000700000006
DATA ·compress256Perm+400(SB)/8, $0x0000000100000000
DATA ·compress256Perm+408(SB)/8, $0x0000000100000000

// m = 13 (1101): lanes 0, 2, 3
DATA ·compress256Perm+416(SB)/8, $0x0000000100000000
DATA ·compress256Perm+424(SB)/8, $0x0000000500000004
DATA ·compress256Perm+432(SB)/8, $0x0000000700000006
DATA ·compress256Perm+440(SB)/8, $0x0000000100000000

// m = 14 (1110): lanes 1, 2, 3
DATA ·compress256Perm+448(SB)/8, $0x0000000300000002
DATA ·compress256Perm+456(SB)/8, $0x0000000500000004
DATA ·compress256Perm+464(SB)/8, $0x0000000700000006
DATA ·compress256Perm+472(SB)/8, $0x0000000100000000

// m = 15 (1111): lanes 0, 1, 2, 3
DATA ·compress256Perm+480(SB)/8, $0x0000000100000000
DATA ·compress256Perm+488(SB)/8, $0x0000000300000002
DATA ·compress256Perm+496(SB)/8, $0x0000000500000004
DATA ·compress256Perm+504(SB)/8, $0x0000000700000006
GLOBL ·compress256Perm(SB), RODATA|NOPTR, $512

// expandAVX2<> expands packed object marks at AX for sizeClass CX into 128-byte
// word mask at DI. Requires Y15 == 0 on entry. Clobbers R8..R14, BX, CX, DX, Y0..Y3.
TEXT expandAVX2<>(SB), NOSPLIT, $0-0
	LEAQ ·sizeClassToWords(SB), BX
	MOVBQZX (BX)(CX*1), R9 // R9 = f (words per object, 1..64)

	CMPQ R9, $2
	JE expand_2
	CMPQ R9, $3
	JE expand_3
	CMPQ R9, $4
	JE expand_4
	CMPQ R9, $6
	JE expand_6
	CMPQ R9, $8
	JE expand_8
	CMPQ R9, $16
	JE expand_16
	CMPQ R9, $32
	JE expand_32
	CMPQ R9, $64
	JE expand_64
	CMPQ R9, $1
	JE expand_1

	// General path for non-power-of-two expansion factors (f in 3..60).
	VMOVDQU Y15, 0(DI)
	VMOVDQU Y15, 32(DI)
	VMOVDQU Y15, 64(DI)
	VMOVDQU Y15, 96(DI)

	// R11 = elemMask = (1 << f) - 1
	MOVQ $1, R11
	MOVQ R9, CX
	SHLQ CL, R11
	DECQ R11

	XORQ R12, R12 // R12 = base object index (0, 64, 128, ...)
	XORQ BX, BX   // BX = word index in objMarks (0..5)
gen_word_loop:
	MOVQ R12, R10
	IMULQ R9, R10
	CMPQ R10, $1024
	JAE gen_done

	MOVQ (AX)(BX*8), R8
	TESTQ R8, R8
	JZ gen_next_word

gen_bit_loop:
	TZCNTQ R8, R10
	BLSRQ R8, R8
	ADDQ R12, R10   // objIdx
	IMULQ R9, R10   // bitPos = objIdx * f
	LEAQ (R10)(R9*1), R14
	CMPQ R14, $1024
	JA gen_done

	MOVQ R10, R13
	SHRQ $6, R13    // w = bitPos >> 6
	MOVQ R10, CX
	ANDQ $63, CX    // s = bitPos & 63

	MOVQ R11, R14
	SHLQ CL, R14
	ORQ R14, (DI)(R13*8)

	LEAQ (CX)(R9*1), R14
	CMPQ R14, $64
	JBE gen_bit_next

	MOVQ $64, R14
	SUBQ CX, R14
	MOVQ R14, CX    // 64 - s in [1..63]
	MOVQ R11, R14
	SHRQ CL, R14
	ORQ R14, 8(DI)(R13*8)

gen_bit_next:
	TESTQ R8, R8
	JNZ gen_bit_loop

gen_next_word:
	ADDQ $64, R12
	INCQ BX
	CMPQ BX, $6
	JB gen_word_loop
gen_done:
	RET

expand_1:
	VMOVDQU 0(AX), Y0
	VMOVDQU 32(AX), Y1
	VMOVDQU 64(AX), Y2
	VMOVDQU 96(AX), Y3
	VMOVDQU Y0, 0(DI)
	VMOVDQU Y1, 32(DI)
	VMOVDQU Y2, 64(DI)
	VMOVDQU Y3, 96(DI)
	RET

expand_2:
	MOVQ $0x5555555555555555, R10
	XORQ BX, BX
expand_2_loop:
	MOVLQZX (AX)(BX*4), R8
	PDEPQ R10, R8, R11
	LEAQ (R11)(R11*2), R11
	MOVQ R11, (DI)(BX*8)
	INCQ BX
	CMPQ BX, $16
	JB expand_2_loop
	RET

expand_3:
	// 24B objects (f = 3 words): 8 objects -> 24 bits (3 bytes).
	// 42 iterations handle 336 objects (1008 words = 126 bytes);
	// last 5 objects (objects 336..340, 15 words) fill bytes 126..127.
	MOVQ $0x0000000000249249, R10
	MOVQ DI, R13
	XORQ BX, BX
expand_3_loop:
	MOVBQZX (AX)(BX*1), R8
	PDEPQ R10, R8, R11
	MOVQ R11, R12
	SHLQ $3, R12
	SUBQ R11, R12
	MOVL R12, (R13)
	ADDQ $3, R13
	INCQ BX
	CMPQ BX, $42
	JB expand_3_loop
	// Last 5 objects (bits 0..4 of byte 42 -> 15 bits, bit 15 = 0).
	MOVBQZX 42(AX), R8
	ANDQ $0x1F, R8
	PDEPQ R10, R8, R11
	MOVQ R11, R12
	SHLQ $3, R12
	SUBQ R11, R12
	MOVW R12, (R13)
	RET

expand_4:
	MOVQ $0x1111111111111111, R10
	XORQ BX, BX
expand_4_loop:
	MOVWQZX (AX)(BX*2), R8
	PDEPQ R10, R8, R11
	MOVQ R11, R12
	SHLQ $4, R12
	SUBQ R11, R12
	MOVQ R12, (DI)(BX*8)
	INCQ BX
	CMPQ BX, $16
	JB expand_4_loop
	RET

expand_6:
	// 48B objects (f = 6 words): 4 objects -> 24 bits (3 bytes).
	// 42 iterations (21 bytes of objMarks) handle 168 objects (1008 words = 126 bytes);
	// last 2 objects (objects 168..169, 12 words) fill bytes 126..127.
	MOVQ $0x0000000000041041, R10
	MOVQ DI, R13
	XORQ BX, BX
expand_6_loop:
	MOVBQZX (AX)(BX*1), R8
	MOVQ R8, R14
	ANDQ $0xF, R14
	PDEPQ R10, R14, R11
	MOVQ R11, R12
	SHLQ $6, R12
	SUBQ R11, R12
	MOVL R12, (R13)
	SHRQ $4, R8
	PDEPQ R10, R8, R11
	MOVQ R11, R12
	SHLQ $6, R12
	SUBQ R11, R12
	MOVL R12, 3(R13)
	ADDQ $6, R13
	INCQ BX
	CMPQ BX, $21
	JB expand_6_loop
	// Last 2 objects (bits 0..1 of byte 21 -> 12 bits).
	MOVBQZX 21(AX), R8
	ANDQ $0x3, R8
	PDEPQ R10, R8, R11
	MOVQ R11, R12
	SHLQ $6, R12
	SUBQ R11, R12
	MOVW R12, (R13)
	RET

expand_8:
	MOVQ $0x0101010101010101, R10
	XORQ BX, BX
expand_8_loop:
	MOVBQZX (AX)(BX*1), R8
	PDEPQ R10, R8, R11
	MOVQ R11, R12
	SHLQ $8, R12
	SUBQ R11, R12
	MOVQ R12, (DI)(BX*8)
	INCQ BX
	CMPQ BX, $16
	JB expand_8_loop
	RET

expand_16:
	MOVQ $0x0001000100010001, R10
	MOVQ (AX), R8
	XORQ BX, BX
expand_16_loop:
	MOVQ R8, R12
	ANDQ $0xF, R12
	PDEPQ R10, R12, R11
	MOVQ R11, R12
	SHLQ $16, R12
	SUBQ R11, R12
	MOVQ R12, (DI)(BX*8)
	SHRQ $4, R8
	INCQ BX
	CMPQ BX, $16
	JB expand_16_loop
	RET

expand_32:
	MOVQ $0x0000000100000001, R10
	MOVQ (AX), R8
	XORQ BX, BX
expand_32_loop:
	MOVQ R8, R12
	ANDQ $0x3, R12
	PDEPQ R10, R12, R11
	MOVQ R11, R12
	SHLQ $32, R12
	SUBQ R11, R12
	MOVQ R12, (DI)(BX*8)
	SHRQ $2, R8
	INCQ BX
	CMPQ BX, $16
	JB expand_32_loop
	RET

expand_64:
	MOVQ (AX), R8
	XORQ BX, BX
expand_64_loop:
	MOVQ R8, R11
	ANDQ $1, R11
	NEGQ R11
	MOVQ R11, (DI)(BX*8)
	SHRQ $1, R8
	INCQ BX
	CMPQ BX, $16
	JB expand_64_loop
	RET

// Test-only entrypoint.
// func ExpandAVX2(sizeClass int, packed *gc.ObjMask, unpacked *gc.PtrMask)
TEXT ·ExpandAVX2(SB), NOSPLIT, $0-24
	VPXOR Y15, Y15, Y15
	MOVQ sizeClass+0(FP), CX
	MOVQ packed+8(FP), AX
	MOVQ unpacked+16(FP), DI
	CALL expandAVX2<>(SB)
	VZEROUPPER
	RET

// func scanSpanPackedAVX2(mem unsafe.Pointer, bufp *uintptr, objMarks *gc.ObjMask, sizeClass uintptr, ptrMask *gc.PtrMask) (count int32)
TEXT ·scanSpanPackedAVX2(SB), NOSPLIT, $128-44
	VPXOR Y15, Y15, Y15

	// Expand objMarks into 128-byte word mask at 0(SP).
	MOVQ objMarks+16(FP), AX
	MOVQ sizeClass+24(FP), CX
	LEAQ 0(SP), DI
	CALL expandAVX2<>(SB)

	// Intersect word mask with ptrMask and check if anything is left.
	MOVQ ptrMask+32(FP), AX
	VMOVDQU 0(SP), Y0
	VPAND 0(AX), Y0, Y0
	VMOVDQU Y0, 0(SP)

	VMOVDQU 32(SP), Y1
	VPAND 32(AX), Y1, Y1
	VMOVDQU Y1, 32(SP)

	VMOVDQU 64(SP), Y2
	VPAND 64(AX), Y2, Y2
	VMOVDQU Y2, 64(SP)

	VMOVDQU 96(SP), Y3
	VPAND 96(AX), Y3, Y3
	VMOVDQU Y3, 96(SP)

	VPOR Y0, Y1, Y0
	VPOR Y2, Y3, Y2
	VPOR Y0, Y2, Y0
	VPTEST Y0, Y0
	JZ done_zero

	MOVQ mem+0(FP), SI
	MOVQ bufp+8(FP), DI
	XORQ DX, DX // DX = output count
	LEAQ 0(SP), AX
	LEAQ 128(SP), BX
	LEAQ ·compress256Perm(SB), R14
	MOVQ $0xF, CX // constant 0xF for BMI2 SHLXQ/ANDQ

	PCALIGN $64
word_loop:
	MOVQ (AX), R8
	TESTQ R8, R8
	JZ next_word

nibble_loop:
	TZCNTQ R8, R9
	ANDQ $~3, R9         // nibble bit offset: 0, 4, 8, ..., 60
	SHRXQ R9, R8, R11
	ANDQ CX, R11         // R11 = 4-bit pointer mask for this 32B chunk

	// Clear this nibble from R8.
	SHLXQ R9, CX, R10
	ANDNQ R8, R10, R8

	// Load 4 words (32 bytes) from mem; VMOVDQU has zero penalty on 8KiB-aligned
	// spans and avoids #GP faults on non-32B-aligned buffers in tests.
	VMOVDQU (SI)(R9*8), Y0
	VPCMPEQQ Y15, Y0, Y1
	VMOVMSKPD Y1, R12    // 4-bit mask of zero lanes
	ANDNL R11, R12, R11  // R11 = non-nil pointer lanes
	TESTL R11, R11
	JZ check_r8

	POPCNTL R11, R13
	SHLQ $5, R11
	VMOVDQU (R14)(R11*1), Y2
	VPERMD Y0, Y2, Y0

	CMPQ DX, $1020
	JA tail_store
	VMOVDQU Y0, (DI)(DX*8)
	ADDQ R13, DX

check_r8:
	TESTQ R8, R8
	JNZ nibble_loop

next_word:
	ADDQ $512, SI
	ADDQ $8, AX
	CMPQ AX, BX
	JB word_loop

	MOVL DX, count+40(FP)
	VZEROUPPER
	RET

tail_store:
	// Rare path when DX > 1020: store R13 (1..4) qwords without writing past bufp[1023].
	VMOVQ X0, R10
	MOVQ R10, (DI)(DX*8)
	INCQ DX
	DECQ R13
	JZ check_r8
	VPEXTRQ $1, X0, R10
	MOVQ R10, (DI)(DX*8)
	INCQ DX
	DECQ R13
	JZ check_r8
	VEXTRACTI128 $1, Y0, X0
	VMOVQ X0, R10
	MOVQ R10, (DI)(DX*8)
	INCQ DX
	DECQ R13
	JZ check_r8
	VPEXTRQ $1, X0, R10
	MOVQ R10, (DI)(DX*8)
	INCQ DX
	JMP check_r8

done_zero:
	MOVL $0, count+40(FP)
	VZEROUPPER
	RET
