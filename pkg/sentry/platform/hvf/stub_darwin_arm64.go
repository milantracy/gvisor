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

package hvf

import "gvisor.dev/gvisor/pkg/abi/linux"

// Guest EL1 code. The stub page has the exception vector table at offset 0,
// then the save routine and the restore routine.
//
// Each vCPU has a state page (guestState). SP_EL1 of the vCPU points to it.
// An exception from EL0 saves the application state to the state page and
// exits to the host with HVC. When the host enters the vCPU again, the
// restore routine loads the application state from the state page and
// returns to EL0. The host accesses the state as memory.
const (
	// vectorCount is the number of exception vectors.
	vectorCount = 16
	// vectorSize is the size of each vector slot.
	vectorSize = 0x80
	// hvcVectorBase is the HVC immediate of vector 0, for the vectors that
	// do not save the application state.
	hvcVectorBase = 0x100
	// hvcSaved is the HVC immediate of the save routine.
	hvcSaved = 0x120
	// saveOffset is the offset of the save routine.
	saveOffset = vectorCount * vectorSize

	// vectorEL0Sync is the vector of synchronous exceptions from EL0
	// (AArch64).
	vectorEL0Sync = 8
	// vectorEL0IRQ, vectorEL0FIQ and vectorEL0SError are the other EL0
	// vectors.
	vectorEL0IRQ    = 9
	vectorEL0FIQ    = 10
	vectorEL0SError = 11
)

// guestState is the layout of a state page.
type guestState struct {
	// regs is X0 to X30, SP_EL0, PC and PSTATE.
	regs linux.PtraceRegs
	// tpidr is TPIDR_EL0.
	tpidr uint64
	// esr, far and vec are ESR_EL1, FAR_EL1 and the vector of the
	// exception. The save routine sets them.
	esr, far, vec uint64
	// flush tells the restore routine to flush the TLB: flushNone,
	// flushAll, or an ASID in bits 48 and up, to flush the entries of that
	// ASID.
	flush uint64
	_     uint64
	// fp is FPSR, FPCR, and Q0 to Q31.
	fp [fpSize]byte
}

// Offsets in guestState.
const (
	stateSP    = 31 * 8
	statePC    = 32 * 8
	stateTPIDR = 34 * 8
	stateFAR   = 36 * 8
	stateVec   = 37 * 8
	stateFlush = 38 * 8
	stateFP    = 40 * 8
	stateQ     = stateFP + 16
	fpSize     = 16 + 32*16
)

// Values of guestState.flush.
const (
	flushNone = 0
	flushAll  = 1
)

// Instructions.
const (
	insnHVC           = 0xd4000002 // hvc #0; the immediate is bits [20:5].
	insnTLBIVMALLE1IS = 0xd508831f
	insnTLBIASIDE1IS  = 0xd5088340 // tlbi aside1is, x0
	insnICIALLUIS     = 0xd508711f
	insnDSBISH        = 0xd5033b9f
	insnISB           = 0xd5033fdf
	insnERET          = 0xd69f03e0
)

// System registers: op0, op1, CRn, CRm, op2 in the bits of MRS and MSR.
const (
	sysSPEL0    = 3<<19 | 0<<16 | 4<<12 | 1<<8 | 0<<5
	sysELREL1   = 3<<19 | 0<<16 | 4<<12 | 0<<8 | 1<<5
	sysSPSREL1  = 3<<19 | 0<<16 | 4<<12 | 0<<8 | 0<<5
	sysTPIDREL0 = 3<<19 | 3<<16 | 13<<12 | 0<<8 | 2<<5
	sysESREL1   = 3<<19 | 0<<16 | 5<<12 | 2<<8 | 0<<5
	sysFAREL1   = 3<<19 | 0<<16 | 6<<12 | 0<<8 | 0<<5
	sysFPCR     = 3<<19 | 3<<16 | 4<<12 | 4<<8 | 0<<5
	sysFPSR     = 3<<19 | 3<<16 | 4<<12 | 4<<8 | 1<<5
)

// Instruction encoders. Memory operands use SP as the base register.
func insnSTP(a, b, off uint32) uint32  { return 0xa9000000 | (off/8)<<15 | b<<10 | 31<<5 | a }
func insnLDP(a, b, off uint32) uint32  { return 0xa9400000 | (off/8)<<15 | b<<10 | 31<<5 | a }
func insnSTR(a, off uint32) uint32     { return 0xf9000000 | (off/8)<<10 | 31<<5 | a }
func insnLDR(a, off uint32) uint32     { return 0xf9400000 | (off/8)<<10 | 31<<5 | a }
func insnSTPQ(a, b, off uint32) uint32 { return 0xad000000 | (off/16)<<15 | b<<10 | 31<<5 | a }
func insnLDPQ(a, b, off uint32) uint32 { return 0xad400000 | (off/16)<<15 | b<<10 | 31<<5 | a }
func insnMRS(t, reg uint32) uint32     { return 0xd5200000 | reg | t }
func insnMSR(reg, t uint32) uint32     { return 0xd5000000 | reg | t }
func insnMOVZ(d, imm uint32) uint32    { return 0xd2800000 | imm<<5 | d }

// insnB returns a branch from offset from to offset to.
func insnB(from, to int) uint32 {
	return 0x14000000 | uint32((to-from)/4)&0x3ffffff
}

// insnCBZ returns "cbz x<t>, to" at offset from.
func insnCBZ(t uint32, from, to int) uint32 {
	return 0xb4000000 | (uint32((to-from)/4)&0x7ffff)<<5 | t
}

// insnTBNZ returns "tbnz x<t>, #bit, to" at offset from, for bit < 32.
func insnTBNZ(t, bit uint32, from, to int) uint32 {
	return 0x37000000 | bit<<19 | (uint32((to-from)/4)&0x3fff)<<5 | t
}

// stubCode returns the instructions of the stub page, and the offsets of
// the restore routine and of the instruction after it.
func stubCode() (code []uint32, restoreOffset, endOffset int) {
	code = make([]uint32, saveOffset/4)
	for n := 0; n < vectorCount; n++ {
		slot := n * vectorSize
		if n < vectorEL0Sync || n > vectorEL0SError {
			code[slot/4] = insnHVC | uint32(hvcVectorBase+n)<<5
			continue
		}
		code[slot/4] = insnSTP(0, 1, 0)
		code[slot/4+1] = insnMOVZ(0, uint32(n))
		code[slot/4+2] = insnB(slot+8, saveOffset)
	}

	// The save routine. X0 and X1 are saved, and X0 is the vector.
	for r := uint32(2); r < 30; r += 2 {
		code = append(code, insnSTP(r, r+1, r*8))
	}
	code = append(code,
		insnSTR(30, 30*8),
		insnSTR(0, stateVec),
		insnMRS(0, sysSPEL0),
		insnSTR(0, stateSP),
		insnMRS(0, sysELREL1),
		insnMRS(1, sysSPSREL1),
		insnSTP(0, 1, statePC),
		insnMRS(0, sysTPIDREL0),
		insnMRS(1, sysESREL1),
		insnSTP(0, 1, stateTPIDR),
		insnMRS(0, sysFAREL1),
		insnSTR(0, stateFAR),
		insnMRS(0, sysFPSR),
		insnMRS(1, sysFPCR),
		insnSTP(0, 1, stateFP),
	)
	for q := uint32(0); q < 32; q += 2 {
		code = append(code, insnSTPQ(q, q+1, stateQ+q*16))
	}
	code = append(code, insnHVC|hvcSaved<<5)

	// The restore routine.
	restoreOffset = len(code) * 4
	code = append(code, insnLDR(0, stateFlush))
	code = append(code, insnCBZ(0, len(code)*4, len(code)*4+8*4))
	code = append(code, insnTBNZ(0, 0, len(code)*4, len(code)*4+3*4))
	code = append(code, insnTLBIASIDE1IS)
	code = append(code, insnB(len(code)*4, len(code)*4+2*4))
	code = append(code,
		insnTLBIVMALLE1IS,
		insnICIALLUIS,
		insnDSBISH,
		insnISB,
	)
	for q := uint32(0); q < 32; q += 2 {
		code = append(code, insnLDPQ(q, q+1, stateQ+q*16))
	}
	code = append(code,
		insnLDP(0, 1, stateFP),
		insnMSR(sysFPSR, 0),
		insnMSR(sysFPCR, 1),
		insnLDP(0, 1, stateTPIDR),
		insnMSR(sysTPIDREL0, 0),
		insnLDP(0, 1, statePC),
		insnMSR(sysELREL1, 0),
		insnMSR(sysSPSREL1, 1),
		insnLDR(0, stateSP),
		insnMSR(sysSPEL0, 0),
	)
	for r := uint32(2); r < 30; r += 2 {
		code = append(code, insnLDP(r, r+1, r*8))
	}
	code = append(code,
		insnLDR(30, 30*8),
		insnLDP(0, 1, 0),
		insnERET,
	)
	return code, restoreOffset, len(code) * 4
}

// stubInsns is the stub page. restoreOffset and stubEndOffset are the
// offsets of the restore routine and of its end.
var stubInsns, restoreOffset, stubEndOffset = stubCode()

// Processor state.
const (
	// pstateEL1h is EL1 with SP_EL1 and DAIF masked.
	pstateEL1h = 0x3c5
	// pstateModeMask is the mode (M[4:0]) of PSTATE.
	pstateModeMask = 0x1f
	// pstateDAIF is the interrupt mask bits of PSTATE.
	pstateDAIF = 0xf << 6
)

// System register values.
const (
	// sctlrEL1: MMU, caches, EL0 access to DC ZVA, CTR_EL0 and cache
	// maintenance, no trap of WFI/WFE, EL0 stack alignment check, and the
	// RES1 bits of ARMv8.0.
	sctlrEL1 = 0x30d00800 |
		1<<0 | // M
		1<<2 | // C
		1<<4 | // SA0
		1<<12 | // I
		1<<14 | // DZE
		1<<15 | // UCT
		1<<16 | // nTWI
		1<<18 | // nTWE
		1<<26 // UCI

	// tcrEL1: 48-bit VA in both halves, 16K granules, write-back
	// inner-shareable table walks, 40-bit IPA, 8-bit ASID, top byte
	// ignored for TTBR0 (as on Linux).
	tcrEL1 = 16<<0 | // T0SZ
		1<<8 | 1<<10 | 3<<12 | // IRGN0, ORGN0, SH0
		2<<14 | // TG0 = 16K
		16<<16 | // T1SZ
		1<<24 | 1<<26 | 3<<28 | // IRGN1, ORGN1, SH1
		1<<30 | // TG1 = 16K
		2<<32 | // IPS = 40 bits
		1<<37 // TBI0

	// cpacrEL1 does not trap FP and SIMD.
	cpacrEL1 = 3 << 20

	// cntkctlEL1 lets EL0 read the virtual counter (vDSO).
	cntkctlEL1 = 1 << 1
)

// MAIR attributes, by hostarch.MemoryType.
const (
	mairNormal       = 0xff
	mairNormalNC     = 0x44
	mairDeviceNGnRnE = 0x00
)
