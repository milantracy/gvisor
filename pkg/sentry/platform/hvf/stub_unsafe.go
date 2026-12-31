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

package hvf

import (
	"unsafe"

	"gvisor.dev/gvisor/pkg/abi/linux"
)

// state is the memory that the stub code uses for one context. SP_EL1
// points to it while the application runs. Its page is also in the upper
// half, because the stub code uses it with the application page tables.
type state struct {
	regs    linux.PtraceRegs // 0x000: X0 to X30, SP, PC, PSTATE.
	tpidr   uint64           // 0x110
	esr     uint64           // 0x118
	far     uint64           // 0x120
	vec     uint64           // 0x128
	appTTBR uint64           // 0x130
	kTTBR   uint64           // 0x138
	kSP     uint64           // 0x140: registers of the Go code.
	kG      uint64           // 0x148
	kFP     uint64           // 0x150
	kLR     uint64           // 0x158
	fp      uintptr          // 0x160: the floating-point state of the application.
	intr    uint32           // 0x168: not zero: do not enter the application.
	tid     uint32           // 0x16c: the thread that is in the application, or 0.
}

// Offsets in state.
const (
	offSP      = 0x0f8
	offPC      = 0x100
	offTPIDR   = 0x110
	offESR     = 0x118
	offVec     = 0x128
	offAppTTBR = 0x130
	offKTTBR   = 0x138
	offKSP     = 0x140
	offKG      = 0x148
	offKFP     = 0x150
	offFP      = 0x160
	offIntr    = 0x168
	offTID     = 0x16c
)

func init() {
	var s state
	if unsafe.Offsetof(s.tpidr) != offTPIDR || unsafe.Offsetof(s.vec) != offVec ||
		unsafe.Offsetof(s.kSP) != offKSP || unsafe.Offsetof(s.fp) != offFP ||
		unsafe.Offsetof(s.tid) != offTID {
		panic("hvf: the offsets of state are wrong")
	}
}

// Values of state.vec.
const (
	vecSync        = 0 // Synchronous exception from EL0.
	vecIRQ         = 1
	vecFIQ         = 2
	vecSError      = 3
	vecInterrupted = 4 // The stub code did not enter the application.
)

// pstateNZCV has the condition flags of PSTATE.
const pstateNZCV = 0xf0000000

// System registers, as the fields of MRS and MSR.
const (
	sysSPEL0   = 3<<19 | 0<<16 | 4<<12 | 1<<8 | 0<<5
	sysELREL1  = 3<<19 | 0<<16 | 4<<12 | 0<<8 | 1<<5
	sysSPSREL1 = 3<<19 | 0<<16 | 4<<12 | 0<<8 | 0<<5
	sysESREL1  = 3<<19 | 0<<16 | 5<<12 | 2<<8 | 0<<5
	sysFAREL1  = 3<<19 | 0<<16 | 6<<12 | 0<<8 | 0<<5
	sysTTBR0   = 3<<19 | 0<<16 | 2<<12 | 0<<8 | 0<<5
	sysTPIDR0  = 3<<19 | 3<<16 | 13<<12 | 0<<8 | 2<<5
	sysTPIDR1  = 3<<19 | 0<<16 | 13<<12 | 0<<8 | 4<<5
	sysFPCR    = 3<<19 | 3<<16 | 4<<12 | 4<<8 | 0<<5
	sysFPSR    = 3<<19 | 3<<16 | 4<<12 | 4<<8 | 1<<5
)

const (
	regSP      = 31 // As a base register.
	regZR      = 31 // As a data register.
	insnISB    = 0xd5033fdf
	insnDMB    = 0xd5033bbf // dmb ish
	insnERET   = 0xd69f03e0
	insnRET    = 0xd65f03c0
	insnMovSP0 = 0x9100001f // mov sp, x0
	insnMovSP1 = 0x9100003f // mov sp, x1
)

func insnSTP(a, b, base, off uint32) uint32  { return 0xa9000000 | (off/8)<<15 | b<<10 | base<<5 | a }
func insnLDP(a, b, base, off uint32) uint32  { return 0xa9400000 | (off/8)<<15 | b<<10 | base<<5 | a }
func insnSTR(t, base, off uint32) uint32     { return 0xf9000000 | (off/8)<<10 | base<<5 | t }
func insnLDR(t, base, off uint32) uint32     { return 0xf9400000 | (off/8)<<10 | base<<5 | t }
func insnSTRW(t, base, off uint32) uint32    { return 0xb9000000 | (off/4)<<10 | base<<5 | t }
func insnLDRW(t, base, off uint32) uint32    { return 0xb9400000 | (off/4)<<10 | base<<5 | t }
func insnSTPQ(a, b, base, off uint32) uint32 { return 0xad000000 | (off/16)<<15 | b<<10 | base<<5 | a }
func insnLDPQ(a, b, base, off uint32) uint32 { return 0xad400000 | (off/16)<<15 | b<<10 | base<<5 | a }
func insnMRS(t, reg uint32) uint32           { return 0xd5200000 | reg | t }
func insnMSR(reg, t uint32) uint32           { return 0xd5000000 | reg | t }
func insnMOVZ(d, imm uint32) uint32          { return 0xd2800000 | imm<<5 | d }
func insnHVC(imm uint32) uint32              { return 0xd4000002 | imm<<5 }

// insnB returns a branch from the instruction at index from to the
// instruction at index to.
func insnB(from, to int) uint32 { return 0x14000000 | uint32(to-from)&0x3ffffff }

// insnCBNZW returns "cbnz w<t>" from index from to index to.
func insnCBNZW(t uint32, from, to int) uint32 {
	return 0x35000000 | (uint32(to-from)&0x7ffff)<<5 | t
}

const (
	vectorSize  = 0x80
	vectorCount = 16

	// hvcVectorBase is the immediate of the HVC in vector 0. The host
	// layer handles the exceptions of EL1 code: vector 4 is a system call
	// or a fault of the Sentry.
	hvcVectorBase = 0x100
)

// writeStub writes the vectors and the code that enters and leaves the
// application to page. It returns the offset of the enter code, which gets
// the address of the state in X0.
func writeStub(page []byte) uintptr {
	code := unsafe.Slice((*uint32)(unsafe.Pointer(&page[0])), len(page)/4)
	save := vectorCount * vectorSize / 4
	for n := 0; n < vectorCount; n++ {
		at := n * vectorSize / 4
		if n >= 8 && n < 12 {
			// From EL0: keep X0 and X1, and go to the save code with
			// the vector number.
			code[at] = insnSTP(0, 1, regSP, 0)
			code[at+1] = insnMOVZ(0, uint32(n-8))
			code[at+2] = insnB(at+2, save)
			continue
		}
		code[at] = insnHVC(hvcVectorBase + uint32(n))
		code[at+1] = insnERET
	}

	// The save code. X0 is the vector number.
	c := make([]uint32, 0, 256)
	for r := uint32(2); r < 30; r += 2 {
		c = append(c, insnSTP(r, r+1, regSP, r*8))
	}
	c = append(c,
		insnSTR(30, regSP, 30*8),
		insnSTR(0, regSP, offVec),
		insnMRS(0, sysSPEL0), insnSTR(0, regSP, offSP),
		insnMRS(0, sysELREL1), insnMRS(1, sysSPSREL1), insnSTP(0, 1, regSP, offPC),
		insnMRS(0, sysTPIDR0), insnSTR(0, regSP, offTPIDR),
		insnMRS(0, sysESREL1), insnMRS(1, sysFAREL1), insnSTP(0, 1, regSP, offESR),
		// The page tables of the Sentry.
		insnLDR(0, regSP, offKTTBR), insnMSR(sysTTBR0, 0), insnISB,
		// The floating-point state is in memory of the Sentry.
		insnLDR(1, regSP, offFP),
		insnMRS(2, sysFPSR), insnMRS(3, sysFPCR), insnSTP(2, 3, 1, 0),
	)
	for r := uint32(0); r < 32; r += 2 {
		c = append(c, insnSTPQ(r, r+1, 1, 16+r*16))
	}
	// Go code needs the default FPCR.
	c = append(c, insnMSR(sysFPCR, regZR))
	// The tail: go back to the Go code that called enterApp.
	tail := save + len(c)
	c = append(c,
		insnSTRW(regZR, regSP, offTID),
		insnLDP(29, 30, regSP, offKFP),
		insnLDR(28, regSP, offKG),
		insnLDR(1, regSP, offKSP), insnMovSP1,
		insnRET,
	)
	// An interrupt came before the application started.
	interrupted := save + len(c)
	c = append(c, insnMOVZ(1, vecInterrupted), insnSTR(1, regSP, offVec))
	c = append(c, insnB(save+len(c), tail))

	// The enter code. X0 is the address of the state.
	enter := save + len(c)
	c = append(c,
		insnMovSP0,
		insnMRS(1, sysTPIDR1), insnSTRW(1, regSP, offTID),
		insnDMB,
		insnLDRW(1, regSP, offIntr),
	)
	c = append(c, insnCBNZW(1, save+len(c), interrupted))
	c = append(c,
		insnLDR(1, regSP, offFP),
		insnLDP(2, 3, 1, 0), insnMSR(sysFPSR, 2), insnMSR(sysFPCR, 3),
	)
	for r := uint32(0); r < 32; r += 2 {
		c = append(c, insnLDPQ(r, r+1, 1, 16+r*16))
	}
	c = append(c,
		insnLDR(1, regSP, offTPIDR), insnMSR(sysTPIDR0, 1),
		insnLDP(1, 2, regSP, offPC), insnMSR(sysELREL1, 1), insnMSR(sysSPSREL1, 2),
		insnLDR(1, regSP, offSP), insnMSR(sysSPEL0, 1),
		// The page tables of the application.
		insnLDR(1, regSP, offAppTTBR), insnMSR(sysTTBR0, 1), insnISB,
	)
	for r := uint32(2); r < 30; r += 2 {
		c = append(c, insnLDP(r, r+1, regSP, r*8))
	}
	c = append(c, insnLDR(30, regSP, 30*8), insnLDP(0, 1, regSP, 0), insnERET)
	if save+len(c) > len(code) {
		panic("hvf: the stub code is too long")
	}
	copy(code[save:], c)
	return uintptr(enter * 4)
}
