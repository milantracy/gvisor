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

//go:build darwin && arm64

package hvfhost

import (
	"fmt"
	"os"
	"runtime"
	"runtime/debug"
	"sync/atomic"

	"gvisor.dev/gvisor/pkg/hvf"
	"gvisor.dev/gvisor/pkg/sync"
)

// gthread is a thread of the program. Its goroutine is locked to a host
// thread, which has the vCPU.
type gthread struct {
	tid  uint64
	vcpu *hvf.VCPU
	// pthread is the host thread.
	pthread uintptr

	// The registers of a new thread.
	x                   [31]uint64
	pc, cpsr, sp, tpidr uint64

	// Signals. Only the thread changes mask.
	mask           atomic.Uint64
	pending        atomic.Uint64
	altSP, altSize uint64
	altFlags       uint32
	// irq is set if a virtual IRQ is pending for the next run.
	irq bool
	// ramFaults is the number of stage-2 faults in the RAM with no cause
	// found, in a row.
	ramFaults int
	// waitKq is the kqueue that the thread waits on in epoll_pwait or
	// ppoll, plus 1. 0: none.
	waitKq atomic.Int32
	parker parker

	// The futex wait of the thread. futexKey and futexNext are guarded by
	// futexMu.
	futexKey   uint64
	futexNext  *gthread
	futexWoken atomic.Bool

	// The state of the system call in progress: ESR_EL1, X8 and X0 to X5.
	// runBatch runs the vCPU and then reads them. retBatch sets X0 first.
	esr1     uint64
	nr       uint64
	args     [6]uint64
	runBatch *hvf.Batch
	retBatch *hvf.Batch

	// Buffers for system calls.
	batch   *hvf.Batch
	scratch [2]uint64
	iov     [maxIOV]iovec
	vec     [maxIOV][2]uint64
	kev     [maxEvents]hostKevent
	control [controlSize]byte
	noData  [1]byte
	bounce  []byte
	frame   [frameWords]uint64
}

const maxThreads = 4096

var (
	// threadsMu guards threads, tidUsed and tidLast.
	threadsMu sync.Mutex
	threads   [maxThreads]*gthread

	// tidUsed[n] is true if a thread has the ID n. tidLast is the ID
	// that tidAlloc gave last.
	tidUsed [maxThreads]bool
	tidLast uint64

	threadsMade                                                   atomic.Uint64
	exitsTotal, demandFaults, flushes, irqsInjected, unknownTotal atomic.Uint64
	sysCount, sysUnknown                                          [maxSysno]atomic.Uint64
)

func newThread() *gthread {
	return &gthread{}
}

// tidAlloc returns an ID for a new thread, or 0 if the program has
// maxThreads-1 threads. It starts after the ID that it gave last, so a
// new thread does not get the ID of a thread that stopped a short time
// before.
func tidAlloc() uint64 {
	threadsMu.Lock()
	defer threadsMu.Unlock()
	for i := uint64(1); i < maxThreads; i++ {
		tid := (tidLast+i-1)%(maxThreads-1) + 1
		if !tidUsed[tid] {
			tidUsed[tid] = true
			tidLast = tid
			return tid
		}
	}
	return 0
}

func must(err error) {
	if err != nil {
		_, file, line, _ := runtime.Caller(1)
		fmt.Fprintf(os.Stderr, "gvisor_hvf_host: %s:%d: Hypervisor.framework: %v\n", file, line, err)
		os.Exit(1)
	}
}

func die(what string) {
	fmt.Fprintf(os.Stderr, "gvisor_hvf_host: %s\n", what)
	printStats()
	os.Exit(3)
}

func (t *gthread) reg(r hvf.Reg) uint64 {
	v, err := t.vcpu.Reg(r)
	must(err)
	return v
}

func (t *gthread) setReg(r hvf.Reg, v uint64) {
	must(t.vcpu.SetReg(r, v))
}

func (t *gthread) sysreg(r hvf.SysReg) uint64 {
	v, err := t.vcpu.SysReg(r)
	must(err)
	return v
}

func (t *gthread) setSysreg(r hvf.SysReg, v uint64) {
	must(t.vcpu.SetSysReg(r, v))
}

// System registers that package hvf has no names for.
const (
	sysRegMDCCINTEL1 hvf.SysReg = 0x8010
	sysRegAFSR1EL1   hvf.SysReg = 0xc289
	sysRegCSSELREL1  hvf.SysReg = 0xd000
	// The first of the debug registers: DBGBVR0_EL1, DBGBCR0_EL1,
	// DBGWVR0_EL1 and DBGWCR0_EL1 have the values 0x8004 to 0x8007, and
	// the registers of the next breakpoint or watchpoint are 8 after.
	sysRegDBGBVR0EL1 hvf.SysReg = 0x8004
)

// The pointer authentication keys.
var sysRegKeys = [...]hvf.SysReg{0xc108, 0xc109, 0xc10a, 0xc10b, 0xc110, 0xc111, 0xc112, 0xc113, 0xc118, 0xc119}

// vcpuSetup gives the vCPU of t the state of a new thread.
func (t *gthread) vcpuSetup() {
	v := t.vcpu
	const (
		// SCTLR_EL1: the RES1 bits (11, 20, 22, 23, 28, 29), M, C and I.
		// As Linux does, EL0 can read CTR_EL0 (UCT), use DC ZVA (DZE) and
		// use the cache instructions (UCI).
		sctlr = 0x30D00800 | 1<<0 | 1<<2 | 1<<12 | 1<<14 | 1<<15 | 1<<26
		// TCR_EL1: TTBR0 has 48 bits and TTBR1 has 36 bits. 4 KiB
		// granules, 36-bit IPA. As Linux does, the top byte of a TTBR0
		// address is not a part of the address (TBI0).
		tcr = 16 | 1<<8 | 1<<10 | 3<<12 | 28<<16 | 1<<24 | 1<<26 | 3<<28 | 2<<30 | 1<<32 | 1<<37
	)
	for _, r := range [...]struct {
		reg hvf.SysReg
		val uint64
	}{
		{hvf.SysRegSCTLREL1, sctlr},
		{hvf.SysRegCPACREL1, 3 << 20}, // FPEN=0b11: no FP/SIMD trap.
		{hvf.SysRegTTBR0EL1, ptRoot},
		{hvf.SysRegTTBR1EL1, sysRoot},
		{hvf.SysRegTCREL1, tcr},
		// All memory types are normal memory.
		{hvf.SysRegMAIREL1, ^uint64(0)},
		{hvf.SysRegAMAIREL1, 0},
		{hvf.SysRegVBAREL1, sysVA},
		{hvf.SysRegSPEL0, 0},
		{hvf.SysRegSPEL1, t.sp},
		{hvf.SysRegELREL1, 0},
		{hvf.SysRegSPSREL1, 0},
		{hvf.SysRegESREL1, 0},
		{hvf.SysRegFAREL1, 0},
		{hvf.SysRegPAREL1, 0},
		{hvf.SysRegAFSR0EL1, 0},
		{sysRegAFSR1EL1, 0},
		{hvf.SysRegCONTEXTIDREL1, 0},
		// The program can read its thread ID from TPIDR_EL1.
		{hvf.SysRegTPIDREL1, t.tid},
		{hvf.SysRegTPIDREL0, t.tpidr},
		{hvf.SysRegTPIDRROEL0, 0},
		{hvf.SysRegCNTKCTLEL1, 0},
		{hvf.SysRegCNTVCTLEL0, 0}, // The virtual timer is off.
		{hvf.SysRegCNTVCVALEL0, 0},
		{sysRegCSSELREL1, 0},
		{hvf.SysRegMDSCREL1, 0},
		{sysRegMDCCINTEL1, 0},
	} {
		must(v.SetSysReg(r.reg, r.val))
	}
	for _, r := range sysRegKeys {
		must(v.SetSysReg(r, 0))
	}
	// Hardware breakpoints and watchpoints: clear each one that the CPU
	// has. The call fails for the others.
	for n := 0; n < 16; n++ {
		for k := 0; k < 4; k++ {
			v.SetSysReg(sysRegDBGBVR0EL1+hvf.SysReg(n*8+k), 0)
		}
	}
	b := t.batch
	b.Reset()
	for i := 0; i < 31; i++ {
		b.SetReg(hvf.RegX0+hvf.Reg(i), t.x[i])
	}
	var zero [16]byte
	for i := 0; i < 32; i++ {
		b.SetSIMDFPReg(i, &zero)
	}
	b.SetReg(hvf.RegFPCR, 0)
	b.SetReg(hvf.RegFPSR, 0)
	b.SetReg(hvf.RegCPSR, t.cpsr)
	b.SetReg(hvf.RegPC, t.pc)
	must(b.Do())
	b.Reset()
	must(v.SetVTimerMask(true))
	must(v.SetTrapDebugExceptions(false))
}

// run is the goroutine of the thread.
func (t *gthread) run() {
	runtime.LockOSThread()
	// A fault of this process in memory of the program is a panic, which
	// catchFault takes.
	debug.SetPanicOnFault(true)
	setInteractiveQoS()
	v, err := hvf.NewVCPU()
	must(err)
	t.vcpu = v
	t.pthread = pthreadSelf()
	t.batch = v.NewBatch()
	t.vcpuSetup()
	// One call out of Go does a full turn: it gives the result of the last
	// system call, runs the vCPU, and reads the next system call. The
	// values that it reads have a function only after an exit for HVC.
	t.runBatch, t.retBatch = v.NewBatch(), v.NewBatch()
	t.retBatch.SetReg(hvf.RegX0, 0)
	for _, b := range [...]*hvf.Batch{t.runBatch, t.retBatch} {
		b.Run()
		b.SysReg(hvf.SysRegESREL1, &t.esr1)
		b.Reg(hvf.RegX0+8, &t.nr)
		for i := range t.args {
			b.Reg(hvf.RegX0+hvf.Reg(i), &t.args[i])
		}
	}
	threadsMu.Lock()
	threads[t.tid] = t
	threadsMu.Unlock()

	ex := v.Exit()
	unknownExits := 0
	// ret is the result of a system call that X0 does not have yet, if
	// haveRet is true.
	var ret uint64
	haveRet := false
	for {
		if t.pending.Load() != 0 {
			// The frame of a signal has the result of the system call.
			if haveRet {
				t.setReg(hvf.RegX0, ret)
				haveRet = false
			}
			t.deliverPending()
		}
		if haveRet {
			t.retBatch.SetValue(0, ret)
			must(t.retBatch.DoBlocking())
			haveRet = false
		} else {
			must(t.runBatch.DoBlocking())
		}
		exitsTotal.Add(1)
		if t.irq {
			must(v.SetPendingInterrupt(hvf.InterruptIRQ, false))
			t.irq = false
		}
		switch ex.Reason {
		case hvf.ExitVTimerActivated, hvf.ExitCanceled:
			continue
		case hvf.ExitUnknown:
			// Hypervisor.framework gives this exit, which has no
			// documentation, when the host must read a page of a file.
			// The next run continues.
			unknownExits++
			if unknownExits <= 1000 {
				unknownTotal.Add(1)
				continue
			}
			t.unexpectedExit()
		case hvf.ExitException:
		default:
			t.unexpectedExit()
		}
		unknownExits = 0
		esr := ex.Syndrome
		ec := ex.EC()
		if ec == hvf.ECDataAbortLower || ec == hvf.ECInstAbortLower {
			if t.stage2Fault(ex) {
				continue
			}
			t.unexpectedExit()
		}
		if ec != hvf.ECHVC64 || esr&0xffff != hvcSync {
			t.unexpectedExit()
		}
		switch ec1 := t.esr1 >> 26 & 0x3f; ec1 {
		case 0x15: // SVC: a system call.
		case 0x25, 0x21:
			// A page fault of the program.
			far := t.sysreg(hvf.SysRegFAREL1)
			code, stale := handleFault(far, ec1 == 0x25 && t.esr1&(1<<6) != 0, ec1 == 0x21)
			if code == 0 {
				if stale {
					mmMu.Lock()
					guestFlush(t)
					mmMu.Unlock()
				}
				continue // The ERET of the vector does the access again.
			}
			t.deliver(lSIGSEGV, code, far, t.sysreg(hvf.SysRegELREL1), t.sysreg(hvf.SysRegSPSREL1), true)
			continue
		default:
			// An exception of the program that is not a system call.
			sig := lSIGILL
			switch ec1 {
			case 0x3c:
				sig = lSIGTRAP
			case 0x22, 0x26:
				sig = lSIGBUS
			}
			t.deliver(sig, 1, t.sysreg(hvf.SysRegFAREL1), t.sysreg(hvf.SysRegELREL1), t.sysreg(hvf.SysRegSPSREL1), true)
			continue
		}
		nr := t.nr
		if nr < maxSysno {
			sysCount[nr].Add(1)
		}
		switch nr {
		case sysExit:
			tracef("[%d] exit\n", t.tid)
			threadsMu.Lock()
			threads[t.tid] = nil
			tidUsed[t.tid] = false
			threadsMu.Unlock()
			must(v.Destroy())
			// The goroutine ends with its thread locked, so the host
			// thread ends.
			return
		case sysRtSigreturn:
			t.sigreturn()
			continue
		}
		r := t.doSyscall(nr, &t.args)
		if trace != nil {
			a := &t.args
			tracef("[%d] syscall %d(%#x, %#x, %#x, %#x, %#x, %#x) = %d\n", t.tid, nr, a[0], a[1], a[2], a[3], a[4], a[5], r)
		}
		// The next run gives the result. The vCPU continues at the ERET
		// after the HVC.
		ret, haveRet = uint64(r), true
	}
}

// stage2Fault does a stage-2 fault. It returns false if the fault has no
// cause that it knows.
func (t *gthread) stage2Fault(ex *hvf.Exit) bool {
	ipa := ex.PhysicalAddress
	switch {
	case ipa < ramSize:
		// The host page went back to the host. A second thread can have
		// the same fault at the same time. The counter stops a loop if
		// the fault has another cause.
		if ramRestore(ipa) {
			t.ramFaults = 0
			return true
		}
		t.ramFaults++
		return t.ramFaults < 64
	case ipa < windowEnd:
		// The program used a page of a mapping of a host file that the
		// file does not have, because the page is after the end of the
		// file. Linux gives SIGBUS.
		pc, cpsr := t.reg(hvf.RegPC), t.reg(hvf.RegCPSR)
		switch cpsr & 0xf {
		case 5:
			// From EL1: the signal goes to the handler of the program.
			const busAdrerr = 2
			t.deliver(lSIGBUS, busAdrerr, ex.VirtualAddress, pc, cpsr, true)
			return true
		case 0:
			// From EL0: the program gets a synchronous external abort
			// from a lower exception level, as from a processor that
			// cannot read the memory.
			const (
				il            = 1 << 25
				wnr           = 1 << 6
				externalAbort = 0x10
			)
			t.setSysreg(hvf.SysRegELREL1, pc)
			t.setSysreg(hvf.SysRegSPSREL1, cpsr)
			t.setSysreg(hvf.SysRegFAREL1, ex.VirtualAddress)
			t.setSysreg(hvf.SysRegESREL1, uint64(ex.EC())<<26|il|ex.Syndrome&wnr|externalAbort)
			t.setReg(hvf.RegPC, t.sysreg(hvf.SysRegVBAREL1)+0x400)
			t.setReg(hvf.RegCPSR, pstateEL1h)
			return true
		}
	}
	return false
}

func (t *gthread) unexpectedExit() {
	ex := t.vcpu.Exit()
	fmt.Fprintf(os.Stderr, "thread %d: unexpected exit: reason %d, syndrome %#x, VA %#x, IPA %#x, PC %#x; "+
		"ESR_EL1 %#x, ELR_EL1 %#x, FAR_EL1 %#x, SP_EL1 %#x\n",
		t.tid, ex.Reason, ex.Syndrome, ex.VirtualAddress, ex.PhysicalAddress, t.reg(hvf.RegPC),
		t.sysreg(hvf.SysRegESREL1), t.sysreg(hvf.SysRegELREL1), t.sysreg(hvf.SysRegFAREL1), t.sysreg(hvf.SysRegSPEL1))
	printStats()
	os.Exit(3)
}
