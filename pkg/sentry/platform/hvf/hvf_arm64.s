// Copyright 2026 The gVisor Authors.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

//go:build linux && arm64

#include "textflag.h"

// Offsets in state. See stub_unsafe.go.
#define STATE_KSP 0x140
#define STATE_KG  0x148
#define STATE_KFP 0x150
#define STATE_KLR 0x158

// func enterApp(enter, st, vbar uintptr)
//
// enterApp sets the vectors and the access of the application to the
// counters, saves the registers that Go code needs in the
// state at st, and jumps to the enter code with st in R0. The stub code
// returns to the caller of enterApp.
TEXT ·enterApp(SB),NOSPLIT,$0-24
	MOVD vbar+16(FP), R2
	MSR R2, VBAR_EL1
	// CNTKCTL_EL1: the application can read the counters (EL0PCTEN and
	// EL0VCTEN). The vDSO reads the virtual counter.
	MOVD $3, R2
	WORD $0xd518e102 // MSR R2, CNTKCTL_EL1
	ISB $15
	MOVD enter+0(FP), R1
	MOVD st+8(FP), R0
	MOVD RSP, R2
	MOVD R2, STATE_KSP(R0)
	MOVD g, STATE_KG(R0)
	MOVD R29, STATE_KFP(R0)
	MOVD R30, STATE_KLR(R0)
	JMP (R1)

// func readTTBR0() uint64
TEXT ·readTTBR0(SB),NOSPLIT,$0-8
	MRS TTBR0_EL1, R0
	MOVD R0, ret+0(FP)
	RET

// func flushASID(asid uint64)
//
// flushASID removes all entries of the ASID in bits 48 to 63 of asid from
// the TLB of all vCPUs.
TEXT ·flushASID(SB),NOSPLIT,$0-8
	MOVD asid+0(FP), R0
	WORD $0xd5088340 // tlbi aside1is, x0
	WORD $0xd5033b9f // dsb ish
	ISB $15
	RET
