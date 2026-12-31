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

// Binary kernel is a test program of the el1go probe. It runs at guest EL1.
// It makes page tables for an application, runs the application at EL0, and
// handles the system calls of the application with no exit to the host.
//
// The probe maps guest RAM at IPA 0 with an identity stage-1 map, so the
// address of memory in this program is also its physical address.
//
// Address spaces (4 KiB granule, 36 bits in each half):
//   - TTBR1: all of the RAM at upperBase | address, for EL1 only. The
//     vectors, the enter routine and the cpuState are used at these
//     addresses, which are valid with the page tables of the application.
//   - TTBR0, in this program: all of the RAM at its address, for EL1 only.
//   - TTBR0, in the application: only the pages of the application.
package main

import (
	"fmt"
	"os"
	"runtime"
	"syscall"
	"time"
	"unsafe"
)

const (
	pageSize  = 4096
	upperBase = 0xfffffff000000000

	// Page table bits.
	descTable = 3
	descBlock = 1
	descPage  = 3
	attrAF    = 1 << 10
	attrSH    = 3 << 8
	attrNG    = 1 << 11
	attrUser  = 1 << 6 // AP[1]: EL0 access.
	attrRO    = 1 << 7 // AP[2]: read-only.
	attrPXN   = 1 << 53
	attrUXN   = 1 << 54

	// TCR_EL1: T0SZ and T1SZ 28, 4 KiB granules, write-back inner-shareable
	// table walks, 36-bit IPA.
	tcr = 28 | 1<<8 | 1<<10 | 3<<12 |
		28<<16 | 1<<24 | 1<<26 | 3<<28 | 2<<30 |
		1<<32

	appASID = 1

	// Application layout.
	appCode = 0x400000
	appData = 0x600000
)

// cpuState is the memory that the enter and exit routines use. SP_EL1 points
// to it while the application runs. The offsets are in el1_arm64.s and in
// the routines.
type cpuState struct {
	regs    [31]uint64 // 0x000: X0 to X30 of the application.
	sp      uint64     // 0x0f8
	pc      uint64     // 0x100
	pstate  uint64     // 0x108
	esr     uint64     // 0x110
	far     uint64     // 0x118
	appTTBR uint64     // 0x120
	kTTBR   uint64     // 0x128
	kSP     uint64     // 0x130
	kG      uint64     // 0x138
	kFP     uint64     // 0x140
	kLR     uint64     // 0x148
}

func setSysRegs(tcr, ttbr0, ttbr1, vbar uintptr)
func enterApp(tramp, cpu uintptr)

// alloc returns n zero pages that the garbage collector does not move or
// free.
func alloc(n int) uintptr {
	// The host sets the access in stage 2 from the protection. Code pages
	// of the vectors and of the application need PROT_EXEC.
	b, err := syscall.Mmap(-1, 0, n*pageSize, syscall.PROT_READ|syscall.PROT_WRITE|syscall.PROT_EXEC, syscall.MAP_ANON|syscall.MAP_PRIVATE)
	if err != nil {
		panic(err)
	}
	return uintptr(unsafe.Pointer(&b[0]))
}

func table(addr uintptr) *[512]uint64 {
	return (*[512]uint64)(unsafe.Pointer(addr))
}

// Instruction encoders. Memory operands use SP as the base register.
func stp(a, b, off uint32) uint32 { return 0xa9000000 | (off/8)<<15 | b<<10 | 31<<5 | a }
func ldp(a, b, off uint32) uint32 { return 0xa9400000 | (off/8)<<15 | b<<10 | 31<<5 | a }
func str(a, off uint32) uint32    { return 0xf9000000 | (off/8)<<10 | 31<<5 | a }
func ldr(a, off uint32) uint32    { return 0xf9400000 | (off/8)<<10 | 31<<5 | a }
func mrs(t, reg uint32) uint32    { return 0xd5200000 | reg | t }
func msr(reg, t uint32) uint32    { return 0xd5000000 | reg | t }
func hvc(imm uint32) uint32       { return 0xd4000002 | imm<<5 }

const (
	sysSPEL0   = 3<<19 | 0<<16 | 4<<12 | 1<<8 | 0<<5
	sysELREL1  = 3<<19 | 0<<16 | 4<<12 | 0<<8 | 1<<5
	sysSPSREL1 = 3<<19 | 0<<16 | 4<<12 | 0<<8 | 0<<5
	sysESREL1  = 3<<19 | 0<<16 | 5<<12 | 2<<8 | 0<<5
	sysFAREL1  = 3<<19 | 0<<16 | 6<<12 | 0<<8 | 0<<5
	sysTTBR0   = 3<<19 | 0<<16 | 2<<12 | 0<<8 | 0<<5

	insnISB  = 0xd5033fdf
	insnERET = 0xd69f03e0
	insnRET  = 0xd65f03c0
	movSPX0  = 0x9100001f // mov sp, x0
	movSPX1  = 0x9100003f // mov sp, x1
)

// buildStub writes the vectors and the enter routine to the page at addr,
// and returns the offset of the enter routine.
func buildStub(addr uintptr) uintptr {
	code := (*[pageSize / 4]uint32)(unsafe.Pointer(addr))
	for n := uint32(0); n < 16; n++ {
		// The probe handles these exits. Vector 4 is a system call of
		// this program: the host does it, and ERET returns.
		code[n*32] = hvc(0x100 + n)
		code[n*32+1] = insnERET
	}
	// Vector 8: a synchronous exception from EL0. Save the application
	// registers, go back to the page tables and the registers of this
	// program, and return to the caller of enterApp.
	v := []uint32{stp(0, 1, 0)}
	for r := uint32(2); r < 30; r += 2 {
		v = append(v, stp(r, r+1, r*8))
	}
	v = append(v,
		str(30, 0xf0),
		mrs(0, sysSPEL0), str(0, 0xf8),
		mrs(0, sysELREL1), mrs(1, sysSPSREL1), stp(0, 1, 0x100),
		mrs(0, sysESREL1), mrs(1, sysFAREL1), stp(0, 1, 0x110),
		ldr(0, 0x128), msr(sysTTBR0, 0), insnISB,
		ldp(29, 30, 0x140),
		ldr(28, 0x138),
		ldr(1, 0x130), movSPX1,
		insnRET,
	)
	if len(v) > 32 {
		panic("vector too long")
	}
	copy(code[8*32:], v)

	// The enter routine. X0 is the upper address of the cpuState.
	const enter = 0x800
	e := []uint32{
		movSPX0,
		ldr(1, 0x120), msr(sysTTBR0, 1), insnISB,
		ldp(1, 2, 0x100), msr(sysELREL1, 1), msr(sysSPSREL1, 2),
		ldr(1, 0xf8), msr(sysSPEL0, 1),
	}
	for r := uint32(2); r < 30; r += 2 {
		e = append(e, ldp(r, r+1, r*8))
	}
	e = append(e, ldr(30, 0xf0), ldp(0, 1, 0), insnERET)
	copy(code[enter/4:], e)
	return enter
}

// mapPage maps the page at phys to va in the application page tables with
// root l1.
func mapPage(l1 uintptr, va, phys uintptr, attrs uint64) {
	next := func(t *[512]uint64, i uintptr) *[512]uint64 {
		if t[i] == 0 {
			t[i] = uint64(alloc(1)) | descTable
		}
		return table(uintptr(t[i] &^ 0xfff))
	}
	l2 := next(table(l1), va>>30&0x3f)
	l3 := next(l2, va>>21&0x1ff)
	l3[va>>12&0x1ff] = uint64(phys) | attrs | attrAF | attrSH | attrNG | descPage
}

// The application: N system calls, a load from an address given in X20, and
// an exit.
var appProgram = []uint32{
	0xd2801588, // 0x00: mov x8, #172      (getpid)
	0xd4000001, // 0x04: svc #0
	0xf1000673, // 0x08: subs x19, x19, #1
	0x54ffffa1, // 0x0c: b.ne 0x00
	0xf9000aa0, // 0x10: str x0, [x21, #16]
	0xf9400281, // 0x14: ldr x1, [x20]
	0xd2800ba8, // 0x18: mov x8, #93       (exit)
	0xd4000001, // 0x1c: svc #0
}

func main() {
	runtime.LockOSThread()

	// Page tables of this program and of the upper half: 64 blocks of
	// 1 GiB each.
	kernelL1, upperL1 := alloc(1), alloc(1)
	for i := uint64(0); i < 64; i++ {
		table(kernelL1)[i] = i<<30 | attrAF | attrSH | attrNG | attrUXN | descBlock
		table(upperL1)[i] = i<<30 | attrAF | attrSH | attrUXN | descBlock
	}
	stub := alloc(1)
	enter := buildStub(stub)
	setSysRegs(tcr, kernelL1, upperL1, upperBase|stub)
	fmt.Printf("kernel: own page tables and vectors are set; a system call of this program still works\n")

	// The application.
	appL1 := alloc(1)
	code, data := alloc(1), alloc(1)
	copy((*[pageSize / 4]uint32)(unsafe.Pointer(code))[:], appProgram)
	mapPage(appL1, appCode, code, attrUser|attrRO|attrPXN)
	mapPage(appL1, appData, data, attrUser|attrPXN|attrUXN)

	cpu := (*cpuState)(unsafe.Pointer(alloc(1)))
	cpu.appTTBR = uint64(appL1) | appASID<<48
	cpu.kTTBR = uint64(kernelL1)
	secret := alloc(1)
	*(*uint64)(unsafe.Pointer(secret)) = 0x5ec4e7

	run := func(n uint64, probe uintptr) (calls uint64) {
		cpu.regs = [31]uint64{}
		cpu.regs[19], cpu.regs[20], cpu.regs[21] = n, uint64(probe), appData
		cpu.pc, cpu.sp, cpu.pstate = appCode, appData+pageSize, 0
		for {
			enterApp(upperBase|stub+enter, uintptr(unsafe.Pointer(cpu)))
			switch ec := cpu.esr >> 26; {
			case ec == 0x15 && cpu.regs[8] == 172:
				cpu.regs[0] = 42
				calls++
			case ec == 0x15 && cpu.regs[8] == 93:
				return calls
			default:
				fmt.Printf("app: exception class %#x at PC %#x, fault address %#x\n", ec, cpu.pc, cpu.far)
				return calls
			}
		}
	}

	// The application runs, and its system calls come to this program.
	calls := run(1000, appData)
	got := *(*uint64)(unsafe.Pointer(data + 16))
	fmt.Printf("app: %d system calls handled at EL1; the application stored the result %d in its memory\n", calls, got)
	if calls != 1000 || got != 42 {
		fmt.Println("FAIL")
		os.Exit(1)
	}

	// The application cannot read the memory of this program.
	fmt.Printf("app reads kernel memory at %#x:\n  ", secret)
	run(1, secret)
	fmt.Printf("app reads the upper address %#x:\n  ", uint64(upperBase|secret))
	run(1, upperBase|secret)

	// The cost of a system call of the application.
	for i := 0; i < 3; i++ {
		const n = 5000000
		start := time.Now()
		calls = run(n, appData)
		d := time.Since(start)
		fmt.Printf("app: %d system calls in %v: %.1f ns for each\n", calls, d, float64(d.Nanoseconds())/float64(calls))
	}
	fmt.Println("done")
}
