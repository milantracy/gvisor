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
	"fmt"
	"sync/atomic"
	"unsafe"

	"golang.org/x/sys/unix"
	"gvisor.dev/gvisor/pkg/abi/linux"
	pkgcontext "gvisor.dev/gvisor/pkg/context"
	"gvisor.dev/gvisor/pkg/cpuid"
	"gvisor.dev/gvisor/pkg/hostarch"
	"gvisor.dev/gvisor/pkg/sentry/arch"
	"gvisor.dev/gvisor/pkg/sentry/platform"
	"gvisor.dev/gvisor/pkg/sentry/platform/interrupt"
)

//go:linkname entersyscall runtime.entersyscall
func entersyscall()

//go:linkname exitsyscall runtime.exitsyscall
func exitsyscall()

// Exception classes in ESR_EL1.
const (
	ecUnknown   = 0x00
	ecSVC       = 0x15
	ecSysReg    = 0x18
	ecInsnAbort = 0x20
	ecPCAlign   = 0x22
	ecDataAbort = 0x24
	ecSPAlign   = 0x26
	ecBRK       = 0x3c

	// esrWnR is set in ESR_EL1 if a data abort is from a write.
	esrWnR = 1 << 6

	// esrFaultStatus is the fault status code of an abort in ESR_EL1.
	esrFaultStatus = 0x3f
	// faultExternalAbort is the fault status code of a synchronous
	// external abort. The host layer gives it for a page of a host file
	// mapping that is after the end of the file.
	faultExternalAbort = 0x10

	// The fields of ESR_EL1 for ecSysReg (a trapped MSR, MRS or system
	// instruction).
	issSysRegRead     = 1 << 0
	issSysRegCRmShift = 1
	issSysRegRtShift  = 5
	issSysRegCRnShift = 10
	issSysRegOp1Shift = 14
	issSysRegOp2Shift = 17
	issSysRegOp0Shift = 20

	// The si_code values of SIGSEGV.
	segvMapErr = 1
	segvAccErr = 2
	busAdrErr  = 2
)

// context implements platform.Context.
type context struct {
	platform.NoCPUNumbers

	p  *HVF
	sp statePage

	interrupt interrupt.Forwarder
	info      linux.SignalInfo
}

// enter runs the application until its next exception. The Go runtime sees
// a system call, so that it does not wait for this goroutine when it must
// stop all goroutines.
//
//go:nosplit
func (c *context) enter() {
	entersyscall()
	enterApp(c.p.enter, c.sp.upper, c.p.vbar)
	exitsyscall()
}

// Switch implements platform.Context.Switch.
func (c *context) Switch(ctx pkgcontext.Context, mm platform.MemoryManager, ac *arch.Context64, _ int32) (*linux.SignalInfo, hostarch.AccessType, error) {
	as := mm.AddressSpace().(*addressSpace)
	if !c.interrupt.Enable() {
		return nil, hostarch.NoAccess, platform.ErrContextInterrupt
	}
	st := c.sp.st
	st.regs = ac.Regs.PtraceRegs
	// The application runs at EL0 with interrupts on. It keeps its
	// condition flags only.
	st.regs.Pstate &= pstateNZCV
	st.tpidr = ac.Regs.TPIDR_EL0
	st.fp = uintptr(unsafe.Pointer(ac.FloatingPointData().BytePointer()))
	st.appTTBR = as.ttbr
	if as.asid == maxASID {
		flushASID(maxASID << 48)
	}

	c.enter()

	c.interrupt.Disable()
	atomic.StoreUint32(&st.intr, 0)
	ac.Regs.PtraceRegs = st.regs
	ac.Regs.TPIDR_EL0 = st.tpidr

	switch st.vec {
	case vecSync:
		return c.sync(st, ac)
	case vecIRQ:
		// The host layer has a signal for this thread. A system call
		// lets the thread get it.
		unix.RawSyscall(unix.SYS_GETPID, 0, 0, 0)
		return nil, hostarch.NoAccess, platform.ErrContextInterrupt
	case vecInterrupted:
		return nil, hostarch.NoAccess, platform.ErrContextInterrupt
	default:
		panic(fmt.Sprintf("hvf: unexpected vector %d from the application, ESR %#x, PC %#x", st.vec, st.esr, st.regs.Pc))
	}
}

// sync handles a synchronous exception of the application.
func (c *context) sync(st *state, ac *arch.Context64) (*linux.SignalInfo, hostarch.AccessType, error) {
	switch ec := st.esr >> 26; ec {
	case ecSVC:
		return nil, hostarch.NoAccess, nil
	case ecDataAbort, ecInsnAbort:
		at := hostarch.AccessType{
			Read:    true,
			Write:   ec == ecDataAbort && st.esr&esrWnR != 0,
			Execute: ec == ecInsnAbort,
		}
		if st.esr&esrFaultStatus == faultExternalAbort {
			// The host layer cannot give the page: it is after the
			// end of a host file. The page tables are correct, so
			// this is not a fault for the memory manager.
			c.info = linux.SignalInfo{Signo: int32(linux.SIGBUS), Code: busAdrErr}
			c.info.SetAddr(st.far)
			return &c.info, hostarch.NoAccess, platform.ErrContextSignal
		}
		c.info = linux.SignalInfo{Signo: int32(linux.SIGSEGV), Code: segvMapErr}
		// Fault status 0b0001xx is a translation fault. The others are
		// faults of an entry that is there.
		if st.esr&0x3c != 0x04 {
			c.info.Code = segvAccErr
		}
		c.info.SetAddr(st.far)
		return &c.info, at, platform.ErrContextSignal
	case ecBRK:
		c.info = linux.SignalInfo{Signo: int32(linux.SIGTRAP), Code: linux.TRAP_BRKPT}
		c.info.SetAddr(st.regs.Pc)
		return &c.info, hostarch.NoAccess, platform.ErrContextSignal
	case ecPCAlign, ecSPAlign:
		c.info = linux.SignalInfo{Signo: int32(linux.SIGBUS), Code: 1 /* BUS_ADRALN */}
		c.info.SetAddr(st.far)
		return &c.info, hostarch.NoAccess, platform.ErrContextSignal
	default:
		if ec == ecSysReg && emulateMRS(st.esr, ac) {
			// The Sentry enters the application again with the
			// changed state.
			return nil, hostarch.NoAccess, platform.ErrContextInterrupt
		}
		c.info = linux.SignalInfo{Signo: int32(linux.SIGILL), Code: 1 /* ILL_ILLOPC */}
		c.info.SetAddr(st.regs.Pc)
		return &c.info, hostarch.NoAccess, platform.ErrContextSignal
	}
}

// emulateMRS emulates an MRS instruction of the application that reads an
// ID register. esr is the syndrome of the trap of the instruction. On
// success, emulateMRS writes the value to the target register and moves the
// PC to the next instruction.
func emulateMRS(esr uint64, ac *arch.Context64) bool {
	if esr&issSysRegRead == 0 {
		return false
	}
	r := cpuid.SysReg{
		Op0: uint8(esr>>issSysRegOp0Shift) & 0x3,
		Op1: uint8(esr>>issSysRegOp1Shift) & 0x7,
		CRn: uint8(esr>>issSysRegCRnShift) & 0xf,
		CRm: uint8(esr>>issSysRegCRmShift) & 0xf,
		Op2: uint8(esr>>issSysRegOp2Shift) & 0x7,
	}
	val, ok := cpuid.HostFeatureSet().IDRegister(r)
	if !ok {
		return false
	}
	if rt := (esr >> issSysRegRtShift) & 0x1f; rt != 31 {
		// Rt 31 is XZR.
		ac.Regs.Regs[rt] = val
	}
	ac.Regs.Pc += 4
	return true
}

// NotifyInterrupt implements interrupt.Receiver.NotifyInterrupt.
//
// The code that enters the application writes the thread ID and then reads
// intr. This function writes intr and then reads the thread ID. Thus one of
// the two sees the other.
func (c *context) NotifyInterrupt() {
	st := c.sp.st
	atomic.StoreUint32(&st.intr, 1)
	if tid := atomic.LoadUint32(&st.tid); tid != 0 {
		unix.Tgkill(c.p.pid, int(tid), unix.SIGURG)
	}
}

// Interrupt implements platform.Context.Interrupt.
func (c *context) Interrupt() { c.interrupt.NotifyInterrupt() }

// Preempt implements platform.Context.Preempt.
func (c *context) Preempt() { c.interrupt.Preempt() }

// Release implements platform.Context.Release.
func (c *context) Release() {
	c.p.mu.Lock()
	c.p.states = append(c.p.states, c.sp)
	c.p.mu.Unlock()
}

// PullFullState implements platform.Context.PullFullState.
func (*context) PullFullState(platform.AddressSpace, *arch.Context64) error { return nil }

// FullStateChanged implements platform.Context.FullStateChanged.
func (*context) FullStateChanged() {}

// PrepareSleep implements platform.Context.PrepareSleep.
func (*context) PrepareSleep() {}

// PrepareUninterruptibleSleep implements platform.Context.PrepareUninterruptibleSleep.
func (*context) PrepareUninterruptibleSleep() {}

// PrepareStop implements platform.Context.PrepareStop.
func (*context) PrepareStop() {}

// PrepareExecve implements platform.Context.PrepareExecve.
func (*context) PrepareExecve() {}

// PrepareExit implements platform.Context.PrepareExit.
func (*context) PrepareExit() {}
