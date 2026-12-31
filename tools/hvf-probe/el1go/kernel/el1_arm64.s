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

// Offsets in cpuState. See main.go.
#define CPU_KSP 0x130
#define CPU_KG  0x138
#define CPU_KFP 0x140
#define CPU_KLR 0x148

// func setSysRegs(tcr, ttbr0, ttbr1, vbar uintptr)
TEXT ·setSysRegs(SB),NOSPLIT,$0-32
	MOVD tcr+0(FP), R0
	MSR R0, TCR_EL1
	MOVD ttbr0+8(FP), R0
	MSR R0, TTBR0_EL1
	MOVD ttbr1+16(FP), R0
	MSR R0, TTBR1_EL1
	MOVD vbar+24(FP), R0
	MSR R0, VBAR_EL1
	ISB $15
	WORD $0xd508871f // tlbi vmalle1
	WORD $0xd5033f9f // dsb sy
	ISB $15
	RET

// func enterApp(tramp, cpu uintptr)
//
// enterApp saves the registers that Go code needs, and jumps to the enter
// routine at tramp with the upper address of cpu in R0. The exit routine
// returns to the caller of enterApp.
TEXT ·enterApp(SB),NOSPLIT,$0-16
	MOVD tramp+0(FP), R1
	MOVD cpu+8(FP), R0
	MOVD RSP, R2
	MOVD R2, CPU_KSP(R0)
	MOVD g, CPU_KG(R0)
	MOVD R29, CPU_KFP(R0)
	MOVD R30, CPU_KLR(R0)
	ORR $0xfffffff000000000, R0
	JMP (R1)
