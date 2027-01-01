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
	"math/bits"
	"os"
	"sync/atomic"

	"golang.org/x/sys/unix"
	"gvisor.dev/gvisor/pkg/hvf"
	"gvisor.dev/gvisor/pkg/sync"
)

// Signals.
//
// A signal for a thread is a bit in pending. The thread gets it at its
// next exit: postSignal makes the vCPU exit, and stops a wait in the host.
// To start a handler, the host writes the Linux signal frame to the stack
// of the thread and changes the registers of the vCPU. rt_sigreturn loads
// the registers from the frame.

const (
	lSIGILL   = 4
	lSIGTRAP  = 5
	lSIGBUS   = 7
	lSIGSEGV  = 11
	lSIGCHLD  = 17
	lSIGURG   = 23
	lSIGWINCH = 28

	lSaNodefer  = 0x40000000
	lSaOnstack  = 0x08000000
	lSaRestorer = 0x04000000
	lSsDisable  = 2
)

// sigaction is struct sigaction of Linux on arm64.
type sigaction struct {
	handler, flags, restorer, mask uint64
}

var (
	sigMu      sync.Mutex
	sigactions [65]sigaction

	signalsSent, signalsDelivered, faultsDelivered atomic.Uint64
)

// The frame that a handler gets is struct rt_sigframe of Linux on arm64:
// siginfo (128 bytes), then ucontext. These are the byte offsets of the
// fields that the host uses.
const (
	frSigno        = 0
	frCode         = 8
	frAddr         = 16 // Or the PID and UID of the sender.
	frStackSP      = 144
	frStackFlags   = 152
	frStackSize    = 160
	frSigmask      = 168
	frFaultAddress = 304
	frRegs         = 312
	frSP           = 560
	frPC           = 568
	frPstate       = 576
	// struct fpsimd_context, in the reserved space.
	frFPMagic = 592 // Magic and size.
	frFPSR    = 600 // FPSR and FPCR.
	frVregs   = 608
	// frameUsed is the size of the part of the frame that has data.
	frameUsed = frVregs + 32*16 + 16
	frameSize = frameWords * 8

	fpsimdMagic = 0x46508001
	fpsimdSize  = 528

	// pstateEL1h is EL1 with SP_EL1 and all interrupts masked.
	pstateEL1h = 0x3c5
)

func (t *gthread) sigReady() bool {
	return t.pending.Load()&^t.mask.Load() != 0
}

func postSignal(target *gthread, sig int) {
	signalsSent.Add(1)
	target.pending.Or(1 << (sig - 1))
	hvf.ExitVCPUs(target.vcpu.ID())
	// Stop a wait of the thread.
	target.parker.unpark()
	if kq := target.waitKq.Load(); kq != 0 {
		ke := [1]hostKevent{{filter: evfiltUser, fflags: unix.NOTE_TRIGGER}}
		hostKeventCall(int(kq-1), ke[:], nil, nil)
	}
	pthreadKill(target.pthread, int(unix.SIGUSR1))
}

type intrState int

const (
	// intrClean: a handler can start.
	intrClean intrState = iota
	// intrWait: before the HVC of a vector. The vCPU exits again at once.
	intrWait
	// intrInject: in an application, or in code that enters or leaves
	// one.
	intrInject
)

// interruptedState gets the state of the program at the last exit. With
// intrClean, pc and cpsr have the state to return to.
func (t *gthread) interruptedState() (st intrState, pc, cpsr uint64) {
	at := t.reg(hvf.RegPC)
	cpsr = t.reg(hvf.RegCPSR)
	if cpsr&0xf != 5 {
		return intrInject, 0, 0
	}
	if at < sysVA {
		return intrClean, at, cpsr
	}
	if at-stubVA < stubFlush {
		return intrClean, at, cpsr
	}
	// The program can have its own vectors. The vectors for EL1 have the
	// code of this layer: "hvc; eret".
	if at-t.sysreg(hvf.SysRegVBAREL1) >= 0x400 {
		return intrInject, 0, 0
	}
	if at&0x7f != 4 {
		return intrWait, 0, 0
	}
	// At the ERET of a vector: the state is in ELR_EL1 and SPSR_EL1.
	pc = t.sysreg(hvf.SysRegELREL1)
	cpsr = t.sysreg(hvf.SysRegSPSREL1)
	if cpsr&0xf == 5 && pc < sysVA {
		return intrClean, pc, cpsr
	}
	return intrInject, 0, 0
}

// guestPstate returns the value for the CPSR of a vCPU from v, a value that
// the program gives: the flags, the interrupt masks and the other bits
// that the program can have, at EL0 or EL1 and AArch64.
func guestPstate(v uint64) uint64 {
	const keep = 0xf<<28 | 0xf<<22 | 1<<12 | 3<<10 | 0xf<<6
	mode := v & 0xf
	if mode != 0 && mode != 4 && mode != pstateEL1h&0xf {
		mode = pstateEL1h & 0xf
	}
	return v&keep | mode
}

// deliver starts the handler of sig in thread t. pc and cpsr are the state
// to return to. It returns false if the signal has no handler and is
// ignored.
func (t *gthread) deliver(sig, code int, addr, pc, cpsr uint64, sync bool) bool {
	sigMu.Lock()
	act := sigactions[sig]
	sigMu.Unlock()
	if act.handler == 1 || (act.handler == 0 && (sig == lSIGURG || sig == lSIGCHLD || sig == lSIGWINCH)) {
		if !sync {
			return false
		}
		act.handler = 0
	}
	sp := t.sysreg(hvf.SysRegSPEL1)
	top := sp
	if act.flags&lSaOnstack != 0 && t.altSize != 0 && t.altFlags&lSsDisable == 0 && !(sp > t.altSP && sp-t.altSP <= t.altSize) {
		top = t.altSP + t.altSize
	}
	frame := (top - frameSize) &^ 0xf
	f := &t.frame
	clear(f[:frameUsed/8])
	f[frSigno/8] = uint64(uint32(sig))
	f[frCode/8] = uint64(uint32(code))
	f[frAddr/8] = 1 // Sender: PID 1, UID 0.
	if sync {
		f[frAddr/8] = addr
		f[frFaultAddress/8] = addr
	}
	f[frStackSP/8] = t.altSP
	f[frStackFlags/8] = uint64(t.altFlags)
	f[frStackSize/8] = t.altSize
	f[frSigmask/8] = t.mask.Load()
	b := t.batch
	b.Reset()
	for i := 0; i < 31; i++ {
		b.Reg(hvf.RegX0+hvf.Reg(i), &f[frRegs/8+i])
	}
	b.Reg(hvf.RegFPSR, &t.scratch[0])
	b.Reg(hvf.RegFPCR, &t.scratch[1])
	for i := 0; i < 32; i++ {
		b.SIMDFPReg(i, frameVreg(f, frVregs+16*i))
	}
	must(b.Do())
	b.Reset()
	f[frSP/8] = sp
	f[frPC/8] = pc
	f[frPstate/8] = cpsr
	f[frFPMagic/8] = fpsimdMagic | fpsimdSize<<32
	f[frFPSR/8] = uint64(uint32(t.scratch[0])) | t.scratch[1]<<32
	if act.handler == 0 || !copyOut(frame, frameBytes(f, frameUsed)) {
		why := "no handler"
		if act.handler != 0 {
			why = "no stack for the frame"
		}
		fmt.Fprintf(os.Stderr, "thread %d: signal %d and %s: code %d, address %#x, PC %#x, SP %#x, LR %#x\n",
			t.tid, sig, why, code, addr, pc, sp, f[frRegs/8+30])
		printStats()
		os.Exit(128 + sig)
	}

	mask := t.mask.Load() | act.mask
	if act.flags&lSaNodefer == 0 {
		mask |= 1 << (sig - 1)
	}
	t.mask.Store(mask)
	lr := uint64(stubVA + stubSigret)
	if act.flags&lSaRestorer != 0 {
		lr = act.restorer
	}
	b.SetReg(hvf.RegX0, uint64(sig))
	b.SetReg(hvf.RegX0+1, frame)
	b.SetReg(hvf.RegX0+2, frame+128) // The ucontext.
	b.SetReg(hvf.RegLR, lr)
	b.SetSysReg(hvf.SysRegSPEL1, frame)
	b.SetReg(hvf.RegPC, act.handler)
	b.SetReg(hvf.RegCPSR, guestPstate(cpsr))
	must(b.Do())
	b.Reset()
	if sync {
		faultsDelivered.Add(1)
	} else {
		signalsDelivered.Add(1)
	}
	return true
}

// sigreturn loads the state that the frame at SP has.
func (t *gthread) sigreturn() {
	f := &t.frame
	if !copyIn(t.sysreg(hvf.SysRegSPEL1), frameBytes(f, frameUsed)) {
		die("rt_sigreturn: no frame")
	}
	t.mask.Store(f[frSigmask/8])
	b := t.batch
	b.Reset()
	for i := 0; i < 31; i++ {
		b.SetReg(hvf.RegX0+hvf.Reg(i), f[frRegs/8+i])
	}
	b.SetSysReg(hvf.SysRegSPEL1, f[frSP/8])
	b.SetReg(hvf.RegPC, f[frPC/8])
	// The program can change the flags only.
	b.SetReg(hvf.RegCPSR, f[frPstate/8]&0xf0000000|pstateEL1h)
	if uint32(f[frFPMagic/8]) == fpsimdMagic {
		b.SetReg(hvf.RegFPSR, uint64(uint32(f[frFPSR/8])))
		b.SetReg(hvf.RegFPCR, f[frFPSR/8]>>32)
		for i := 0; i < 32; i++ {
			b.SetSIMDFPReg(i, frameVreg(f, frVregs+16*i))
		}
	}
	must(b.Do())
	b.Reset()
}

// deliverPending starts the handler of a pending signal, if the thread can
// get one now. If the thread is in an application, it makes a virtual IRQ
// pending: the vectors of the program get it, and the program comes back
// to its EL1 code.
func (t *gthread) deliverPending() {
	for {
		ready := t.pending.Load() &^ t.mask.Load()
		if ready == 0 {
			return
		}
		st, pc, cpsr := t.interruptedState()
		if st == intrInject {
			must(t.vcpu.SetPendingInterrupt(hvf.InterruptIRQ, true))
			t.irq = true
			irqsInjected.Add(1)
		}
		if st != intrClean {
			return
		}
		sig := bits.TrailingZeros64(ready) + 1
		t.pending.And(^(uint64(1) << (sig - 1)))
		const siTkill = -6
		if t.deliver(sig, siTkill, 0, pc, cpsr, false) {
			return
		}
	}
}
