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

import (
	"fmt"
	"runtime"
	"sync/atomic"

	"gvisor.dev/gvisor/pkg/abi/linux"
	"gvisor.dev/gvisor/pkg/atomicbitops"
	"gvisor.dev/gvisor/pkg/cpuid"
	"gvisor.dev/gvisor/pkg/hostarch"
	"gvisor.dev/gvisor/pkg/hvf"
	"gvisor.dev/gvisor/pkg/log"
	"gvisor.dev/gvisor/pkg/sentry/arch"
	"gvisor.dev/gvisor/pkg/sentry/platform"
)

// vcpu is a vCPU and the pool thread that owns it.
type vcpu struct {
	p  *HVF
	v  *hvf.VCPU
	id uint64
	// pooled is true for a vCPU of the pool.
	pooled bool
	// tid is the ID of the thread that owns the vCPU, for a vCPU that is
	// not in the pool. It is 0 until the vCPU exists.
	tid atomicbitops.Uint64

	// curAS is the address space that the vCPU runs, or nil.
	curAS atomic.Pointer[addressSpace]
	// inGuest is true from just before hv_vcpu_run until it returns.
	inGuest atomicbitops.Bool
	// runs is incremented each time hv_vcpu_run returns.
	runs atomicbitops.Uint64

	// busy is 1 from when a Switch claims the vCPU until the vCPU thread
	// releases it. mbox is 1 while req has a request that the vCPU thread
	// has not taken. sleeping is 1 while the vCPU thread blocks on mbox.
	// They are accessed atomically.
	busy, mbox, sleeping uint32
	// req is the request in mbox.
	req *switchRequest

	// The following fields are used only by the pool thread.

	// ttbr0 is the value of TTBR0_EL1.
	ttbr0 uint64
	// batch holds the register accesses for the next call out of Go.
	batch *hvf.Batch
	// state is the state page of the vCPU, and stateVA is its guest
	// address.
	state   *guestState
	stateVA uint64
	// seen has, for each ASID, the generation of the address space with
	// that ASID for which the TLB of the vCPU is valid, or 0.
	seen [maxASID + 1]uint64
	// lastASID and lastGen are the ID and generation of the address space
	// without an ASID that the TLB of the vCPU is valid for.
	lastASID, lastGen uint64
	// vtimerOffset is the vtimer offset of the vCPU. See vtimer_darwin_arm64.go.
	vtimerOffset uint64
}

// loop creates the vCPU on a locked thread, sends the result to errs, and
// then runs switch requests.
func (v *vcpu) loop(errs chan<- error) {
	runtime.LockOSThread()
	v.pooled = true
	err := v.create()
	errs <- err
	if err != nil {
		return
	}
	for {
		r := v.next()
		r.c.running.Store(v)
		v.curAS.Store(r.as)
		r.at, r.err = v.switchTo(r.c, r.as, r.ac)
		v.curAS.Store(nil)
		r.c.running.Store(nil)
		// Free the vCPU first, so that the next Switch of the same task
		// can take it again.
		v.p.release(v)
		r.complete()
	}
}

// create creates the vCPU on the calling thread, which must be locked.
func (v *vcpu) create() error {
	var err error
	if v.v, err = hvf.NewVCPU(); err != nil {
		return err
	}
	v.id = v.v.ID()
	v.batch = v.v.NewBatch()
	return v.init()
}

// threadVCPU returns the vCPU that the calling thread owns. It creates the
// vCPU if the thread has none and a vCPU is left. It returns nil if the
// thread has no vCPU. last is the vCPU that the caller used before, or nil.
//
// Preconditions: The calling goroutine is locked to its thread.
func (p *HVF) threadVCPU(last *vcpu) *vcpu {
	tid := threadID()
	if last != nil && last.tid.Load() == tid {
		return last
	}
	n := min(int(p.ownedNext.Load()), len(p.owned))
	for _, v := range p.owned[:n] {
		if v.tid.Load() == tid {
			return v
		}
	}
	if n == len(p.owned) {
		return nil
	}
	i := int(p.ownedNext.Add(1)) - 1
	if i >= len(p.owned) {
		return nil
	}
	v := p.owned[i]
	if err := v.create(); err != nil {
		// No thread gets a new vCPU after this. The Switches of such
		// threads go to the pool.
		log.Warningf("hvf: creating a vCPU for a thread: %v", err)
		p.ownedNext.Store(int32(len(p.owned)))
		return nil
	}
	v.tid.Store(tid)
	return v
}

// init sets the system registers that do not change.
func (v *vcpu) init() error {
	if hostarch.NumMemoryTypes != 3 {
		panic("additional memory types must be configured in MAIR")
	}
	mair := uint64(mairNormal)<<(8*hostarch.MemoryTypeWriteBack) |
		uint64(mairNormalNC)<<(8*hostarch.MemoryTypeWriteCombine) |
		uint64(mairDeviceNGnRnE)<<(8*hostarch.MemoryTypeUncached)
	regs := []struct {
		r   hvf.SysReg
		val uint64
	}{
		{hvf.SysRegMAIREL1, mair},
		{hvf.SysRegTCREL1, tcrEL1},
		{hvf.SysRegTTBR1EL1, v.p.kernel.TTBR1_EL1(false, 0)},
		{hvf.SysRegTTBR0EL1, 0},
		{hvf.SysRegVBAREL1, stubVA},
		{hvf.SysRegCPACREL1, cpacrEL1},
		{hvf.SysRegCNTKCTLEL1, cntkctlEL1},
		{hvf.SysRegCNTVCTLEL0, 0},
		{hvf.SysRegMDSCREL1, 0},
		{hvf.SysRegTPIDRROEL0, 0},
		{hvf.SysRegSPEL1, v.stateVA},
		// The MMU goes on last, when the tables are set.
		{hvf.SysRegSCTLREL1, sctlrEL1},
	}
	for _, r := range regs {
		if err := v.v.SetSysReg(r.r, r.val); err != nil {
			return fmt.Errorf("setting system register %#x: %w", r.r, err)
		}
	}
	if err := v.v.SetVTimerMask(true); err != nil {
		return fmt.Errorf("masking the vtimer: %w", err)
	}
	v.vtimerOffset = v.p.vtimerOffset.Load()
	if err := v.v.SetVTimerOffset(v.vtimerOffset); err != nil {
		return fmt.Errorf("setting the vtimer offset: %w", err)
	}
	// Force a TLB flush on the first entry.
	v.lastASID = 0
	return nil
}

// must panics if err is not nil. Register access fails only for an invalid
// register or a vCPU on another thread, which are bugs.
func must(err error) {
	if err != nil {
		panic(fmt.Sprintf("hvf: vCPU register access: %v", err))
	}
}

func (v *vcpu) reg(r hvf.Reg) uint64 {
	val, err := v.v.Reg(r)
	must(err)
	return val
}

func (v *vcpu) sysReg(r hvf.SysReg) uint64 {
	val, err := v.v.SysReg(r)
	must(err)
	return val
}

// loadPage copies the application state from ac to the state page, and
// makes the next entry start at the restore routine.
func (v *vcpu) loadPage(ac *arch.Context64) {
	st := v.state
	regs := &ac.StateData().Regs
	st.regs = regs.PtraceRegs
	st.regs.Pstate &^= pstateModeMask | pstateDAIF
	st.tpidr = regs.TPIDR_EL0
	copy(st.fp[:], *ac.FloatingPointData())
	st.flush = 0
	v.enterAtRestore()
}

// enterAtRestore makes the next entry start at the restore routine.
func (v *vcpu) enterAtRestore() {
	v.batch.SetReg(hvf.RegPC, stubVA+uint64(restoreOffset))
	v.batch.SetReg(hvf.RegCPSR, pstateEL1h)
}

// doBatch runs v.batch and empties it.
func (v *vcpu) doBatch() {
	must(v.batch.Do())
	v.batch.Reset()
}

// saveState saves the application state from the vCPU registers into ac.
// The vCPU must be at EL0.
func (v *vcpu) saveState(ac *arch.Context64) {
	b := v.batch
	regs := &ac.StateData().Regs
	for i := range regs.Regs {
		b.Reg(hvf.RegX0+hvf.Reg(i), &regs.Regs[i])
	}
	b.Reg(hvf.RegPC, &regs.Pc)
	b.Reg(hvf.RegCPSR, &regs.Pstate)
	b.SysReg(hvf.SysRegSPEL0, &regs.Sp)
	b.SysReg(hvf.SysRegTPIDREL0, &regs.TPIDR_EL0)
	fpsr, fpcr, q := fpState(*ac.FloatingPointData())
	b.Reg(hvf.RegFPSR, fpsr)
	b.Reg(hvf.RegFPCR, fpcr)
	for i := range q {
		b.SIMDFPReg(i, &q[i])
	}
	v.doBatch()
}

// appWhere tells where the application state is during a switchTo.
type appWhere int

const (
	// appInPage: the application state is in the Context64 and in the
	// state page. The vCPU is at the restore routine or in it.
	appInPage appWhere = iota
	// appInVCPU: the application state is in the vCPU registers. The vCPU
	// is at EL0.
	appInVCPU
	// appSaving: the vCPU is in an EL0 vector or in the save routine. The
	// application state is in part in the vCPU registers and in part in
	// the state page.
	appSaving
)

// where returns where the application state is after an exit that is not
// the HVC of the save routine.
func (v *vcpu) where() appWhere {
	pc, pstate := v.reg(hvf.RegPC), v.reg(hvf.RegCPSR)
	if pstate&pstateModeMask == 0 {
		return appInVCPU
	}
	off := pc - stubVA
	switch {
	case off >= uint64(restoreOffset) && off < uint64(stubEndOffset):
		// The restore routine only reads the state page. Start it again.
		v.enterAtRestore()
		return appInPage
	case off >= saveOffset && off < uint64(restoreOffset),
		off >= vectorEL0Sync*vectorSize && off < (vectorEL0SError+1)*vectorSize:
		return appSaving
	}
	panic(fmt.Sprintf("hvf: exit at EL1: PC %#x, PSTATE %#x, ESR %#x, ELR %#x, FAR %#x, SPSR %#x", pc, pstate, v.sysReg(hvf.SysRegESREL1), v.sysReg(hvf.SysRegELREL1), v.sysReg(hvf.SysRegFAREL1), v.sysReg(hvf.SysRegSPSREL1)))
}

// stale returns true if the TLB of the vCPU can have entries that are not
// valid for as at generation gen.
func (v *vcpu) stale(as *addressSpace, gen uint64) bool {
	if as.asid != 0 {
		return v.seen[as.asid] != gen
	}
	return v.lastASID != as.id || v.lastGen != gen
}

// switchTo runs the application state ac in as until an exception that the
// Sentry must handle.
func (v *vcpu) switchTo(c *context, as *addressSpace, ac *arch.Context64) (hostarch.AccessType, error) {
	if ttbr0 := as.pt.TTBR0_EL1(false, as.asid); ttbr0 != v.ttbr0 {
		v.batch.SetSysReg(hvf.SysRegTTBR0EL1, ttbr0)
		v.ttbr0 = ttbr0
	}
	v.loadPage(ac)
	where := appInPage
	// flushing is true while the restore routine has a TLB flush to do
	// for flushASID and flushGen.
	flushing := false
	var flushGen uint64
	// restored records that the vCPU left the restore routine.
	restored := func() {
		if flushing {
			if as.asid != 0 {
				v.seen[as.asid] = flushGen
			} else {
				v.lastASID, v.lastGen = as.id, flushGen
			}
			flushing = false
		}
	}
	unknownExits := 0
	for {
		if where != appSaving && c.kicked.Swap(false) {
			v.doBatch()
			if where == appInVCPU {
				v.saveState(ac)
			}
			return hostarch.NoAccess, platform.ErrContextInterrupt
		}
		v.inGuest.Store(true)
		if gen := as.gen.Load(); where != appSaving && v.stale(as, gen) {
			if where == appInVCPU {
				// The restore routine makes the TLB flush.
				v.saveState(ac)
				v.loadPage(ac)
				where = appInPage
			}
			v.state.flush = flushAll
			if as.asid != 0 {
				v.state.flush = uint64(as.asid) << 48
			}
			flushing, flushGen = true, gen
		}
		if o := v.p.vtimerOffset.Load(); o != v.vtimerOffset {
			must(v.v.SetVTimerOffset(o))
			v.vtimerOffset = o
		}
		v.doBatch()
		err := v.v.Run()
		v.inGuest.Store(false)
		v.runs.Add(1)
		if err != nil {
			return hostarch.NoAccess, fmt.Errorf("hv_vcpu_run: %w", err)
		}

		e := v.v.Exit()
		if e.Reason != hvf.ExitUnknown {
			unknownExits = 0
		}
		switch e.Reason {
		case hvf.ExitCanceled, hvf.ExitVTimerActivated, hvf.ExitUnknown:
			if e.Reason == hvf.ExitUnknown {
				// Hypervisor.framework does not document when it
				// returns this reason. The vCPU state is not changed,
				// so enter the guest again.
				unknownExits++
				log.Debugf("hvf: unknown exit %d: syndrome %#x, VA %#x, IPA %#x", unknownExits, e.Syndrome, e.VirtualAddress, e.PhysicalAddress)
				if unknownExits > maxUnknownExits {
					return hostarch.NoAccess, fmt.Errorf("hvf: %d unknown exits in a row", unknownExits)
				}
			}
			if where = v.where(); where != appInPage {
				restored()
			}
		case hvf.ExitException:
			switch e.EC() {
			case hvf.ECHVC64:
				if imm := e.ISS() & 0xffff; imm != hvcSaved {
					panic(fmt.Sprintf("hvf: guest exception at EL1: vector %d, ESR %#x, ELR %#x, FAR %#x, SPSR %#x", int(imm)-hvcVectorBase, v.sysReg(hvf.SysRegESREL1), v.sysReg(hvf.SysRegELREL1), v.sysReg(hvf.SysRegFAREL1), v.sysReg(hvf.SysRegSPSREL1)))
				}
				restored()
				return v.vector(c, ac)
			case hvf.ECDataAbortLower, hvf.ECInstAbortLower:
				// A stage-2 fault.
				ok, err := v.p.registry.Refault(e.PhysicalAddress)
				if err != nil {
					return hostarch.NoAccess, err
				}
				if where = v.where(); where != appInPage {
					restored()
				}
				if !ok {
					if where != appInVCPU {
						panic(fmt.Sprintf("hvf: stage-2 fault at EL1: IPA %#x, syndrome %#x", e.PhysicalAddress, e.Syndrome))
					}
					// The application touched memory whose host mapping
					// is gone.
					v.saveState(ac)
					c.info = signalInfo(linux.SIGBUS, busAdrErr, uint64(hostarch.UntaggedUserAddr(hostarch.Addr(e.VirtualAddress))))
					return hostarch.NoAccess, platform.ErrContextSignal
				}
			default:
				return hostarch.NoAccess, fmt.Errorf("hvf: unexpected exit: syndrome %#x (EC %#x), VA %#x, IPA %#x", e.Syndrome, e.EC(), e.VirtualAddress, e.PhysicalAddress)
			}
		default:
			return hostarch.NoAccess, fmt.Errorf("hvf: unexpected exit reason %d", e.Reason)
		}
	}
}

// maxUnknownExits is the number of unknown exits in a row after which
// switchTo fails.
const maxUnknownExits = 100

// Signal codes, from <asm-generic/siginfo.h>.
const (
	segvMapErr = 1
	segvAccErr = 2
	busAdrAln  = 1
	busAdrErr  = 2
	busObjErr  = 3
	illIllOpc  = 1
)

// ESR_EL1 values.
const (
	esrECShift = 26
	esrECMask  = 0x3f
	esrFSCMask = 0x3f

	ecUnknown    = 0x00
	ecSVC64      = 0x15
	ecSysReg     = 0x18
	ecIABTLower  = 0x20
	ecPCAlign    = 0x22
	ecDABTLower  = 0x24
	ecSPAlign    = 0x26
	ecFPExc64    = 0x2c
	ecBRK64      = 0x3c
	ecSoftStep   = 0x32
	ecBreakpoint = 0x30
	ecWatchpoint = 0x34
)

// vector handles an exception from EL0 that the save routine saved in the
// state page.
func (v *vcpu) vector(c *context, ac *arch.Context64) (hostarch.AccessType, error) {
	st := v.state
	regs := &ac.StateData().Regs
	regs.PtraceRegs = st.regs
	regs.TPIDR_EL0 = st.tpidr
	copy(*ac.FloatingPointData(), st.fp[:])
	esr, far, elr := st.esr, st.far, regs.Pc
	switch st.vec {
	case vectorEL0Sync:
	case vectorEL0IRQ, vectorEL0FIQ:
		return hostarch.NoAccess, platform.ErrContextInterrupt
	default:
		// vectorEL0SError.
		c.info = signalInfo(linux.SIGBUS, busObjErr, 0)
		return hostarch.NoAccess, platform.ErrContextSignal
	}
	addr := uint64(hostarch.UntaggedUserAddr(hostarch.Addr(far)))
	switch ec := (esr >> esrECShift) & esrECMask; ec {
	case ecSVC64:
		return hostarch.NoAccess, nil
	case ecDABTLower, ecIABTLower:
		code := int32(segvAccErr)
		if fsc := esr & esrFSCMask; fsc >= 0x4 && fsc <= 0x7 {
			code = segvMapErr
		}
		c.info = signalInfo(linux.SIGSEGV, code, addr)
		return hostarch.ESRAccessType(esr), platform.ErrContextSignal
	case ecPCAlign, ecSPAlign:
		c.info = signalInfo(linux.SIGBUS, busAdrAln, addr)
	case ecFPExc64:
		c.info = signalInfo(linux.SIGFPE, 0, elr)
	case ecBRK64, ecBreakpoint, ecSoftStep, ecWatchpoint:
		c.info = signalInfo(linux.SIGTRAP, linux.TRAP_BRKPT, elr)
	case ecSysReg:
		if emulateMRS(esr, regs) {
			// The Sentry enters the application again with the
			// changed state.
			return hostarch.NoAccess, platform.ErrContextInterrupt
		}
		c.info = signalInfo(linux.SIGILL, illIllOpc, elr)
	default:
		// Including ecUnknown (an undefined instruction).
		c.info = signalInfo(linux.SIGILL, illIllOpc, elr)
	}
	return hostarch.NoAccess, platform.ErrContextSignal
}

// ISS fields of ESR_EL1 for ecSysReg (a trapped MSR, MRS or system
// instruction).
const (
	issSysRegRead     = 1 << 0
	issSysRegCRmShift = 1
	issSysRegRtShift  = 5
	issSysRegCRnShift = 10
	issSysRegOp1Shift = 14
	issSysRegOp2Shift = 17
	issSysRegOp0Shift = 20
)

// emulateMRS emulates an MRS instruction at EL0 that reads an ID register,
// as Linux does (arch/arm64/kernel/cpufeature.c, do_emulate_mrs). On success
// it writes the value to the target register in regs and moves the PC to the
// next instruction.
func emulateMRS(esr uint64, regs *arch.Registers) bool {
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
		regs.Regs[rt] = val
	}
	regs.Pc += 4
	return true
}
