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
	"encoding/binary"
	"errors"
	"os"
	"testing"
	"time"

	"gvisor.dev/gvisor/pkg/abi/linux"
	pkgcontext "gvisor.dev/gvisor/pkg/context"
	"gvisor.dev/gvisor/pkg/cpuid"
	"gvisor.dev/gvisor/pkg/hostarch"
	"gvisor.dev/gvisor/pkg/hvf"
	"gvisor.dev/gvisor/pkg/hvf/hvftest"
	"gvisor.dev/gvisor/pkg/memutil"
	"gvisor.dev/gvisor/pkg/safemem"
	"gvisor.dev/gvisor/pkg/sentry/arch"
	"gvisor.dev/gvisor/pkg/sentry/memmap"
	"gvisor.dev/gvisor/pkg/sentry/pgalloc"
	"gvisor.dev/gvisor/pkg/sentry/platform"
	"gvisor.dev/gvisor/pkg/sentry/usage"
)

func TestMain(m *testing.M) {
	hvftest.Main(m)
}

// The test program, at codeAddr.
var program = []uint32{
	0xd2801588, // 0x00: movz x8, #172
	0xd4000001, // 0x04: svc #0
	0x9e660002, // 0x08: fmov x2, d0
	0xd53bd043, // 0x0c: mrs x3, tpidr_el0
	0xd4000001, // 0x10: svc #0
	0xf9000020, // 0x14: str x0, [x1]
	0xd4000001, // 0x18: svc #0
	0x14000000, // 0x1c: b .
	0xd4000001, // 0x20: svc #0
	0x17ffffff, // 0x24: b .-4
	0xd5380004, // 0x28: mrs x4, midr_el1
	0xd5380605, // 0x2c: mrs x5, id_aa64isar0_el1
	0xd538041f, // 0x30: mrs xzr, id_aa64pfr0_el1
	0xd4000001, // 0x34: svc #0
	0xd5380026, // 0x38: mrs x6, s3_0_c0_c0_1 (not emulated)
	0xf9400020, // 0x3c: ldr x0, [x1]
	0xd4000001, // 0x40: svc #0
}

const (
	codeAddr = 0x400000
	dataAddr = 0x10000000
)

// testMM is a platform.MemoryManager with only an address space.
type testMM struct {
	platform.MemoryManager
	as platform.AddressSpace
}

func (m *testMM) AddressSpace() platform.AddressSpace {
	return m.as
}

type testEnv struct {
	p   *HVF
	mf  *pgalloc.MemoryFile
	as  platform.AddressSpace
	mm  *testMM
	c   platform.Context
	ac  *arch.Context64
	ctx pkgcontext.Context
}

func newTestEnv(t testing.TB) *testEnv {
	t.Helper()
	p, err := New()
	if errors.Is(err, hvf.ErrDenied) {
		t.Skipf("New: %v", err)
	}
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	fd, err := memutil.CreateMemFD("hvf-test", 0)
	if err != nil {
		t.Fatalf("CreateMemFD: %v", err)
	}
	mf, err := pgalloc.NewMemoryFile(os.NewFile(uintptr(fd), "hvf-test"), pgalloc.MemoryFileOpts{})
	if err != nil {
		t.Fatalf("NewMemoryFile: %v", err)
	}
	t.Cleanup(func() { mf.Destroy() })
	as, err := p.NewAddressSpace(platform.AddressSpaceOptions{})
	if err != nil {
		t.Fatalf("NewAddressSpace: %v", err)
	}
	t.Cleanup(as.Release)
	ctx := pkgcontext.Background()
	e := &testEnv{p: p, mf: mf, as: as, mm: &testMM{as: as}, c: p.NewContext(ctx), ac: arch.New(arch.ARM64), ctx: ctx}

	code := make([]byte, 4*len(program))
	for i, insn := range program {
		binary.LittleEndian.PutUint32(code[4*i:], insn)
	}
	fr := e.allocate(t, code)
	if err := as.MapFile(codeAddr, mf, fr, hostarch.ReadExecute, false); err != nil {
		t.Fatalf("MapFile(code): %v", err)
	}
	return e
}

// allocate returns a page of mf that starts with data.
func (e *testEnv) allocate(t testing.TB, data []byte) memmap.FileRange {
	t.Helper()
	fr, err := e.mf.Allocate(hostarch.PageSize, pgalloc.AllocOpts{Kind: usage.Anonymous})
	if err != nil {
		t.Fatalf("Allocate: %v", err)
	}
	ims, err := e.mf.MapInternal(fr, hostarch.Write)
	if err != nil {
		t.Fatalf("MapInternal: %v", err)
	}
	if _, err := safemem.CopySeq(ims, safemem.BlockSeqOf(safemem.BlockFromSafeSlice(data))); err != nil {
		t.Fatalf("CopySeq: %v", err)
	}
	return fr
}

func (e *testEnv) regs() *arch.Registers {
	return &e.ac.StateData().Regs
}

func (e *testEnv) switchTo(t testing.TB) (*linux.SignalInfo, hostarch.AccessType, error) {
	t.Helper()
	return e.c.Switch(e.ctx, e.mm, e.ac, -1)
}

func (e *testEnv) wantSyscall(t *testing.T, pc uint64) {
	t.Helper()
	if _, _, err := e.switchTo(t); err != nil {
		t.Fatalf("Switch: %v, want a system call", err)
	}
	if got := e.regs().Pc; got != pc {
		t.Fatalf("PC after system call = %#x, want %#x", got, pc)
	}
}

// usePool makes the Switches of the test go to the pool.
func usePool(t testing.TB, p *HVF) {
	t.Helper()
	old := p.ownedNext.Swap(int32(len(p.owned)))
	owned := p.owned
	p.owned = nil
	t.Cleanup(func() {
		p.owned = owned
		p.ownedNext.Store(old)
	})
}

func TestProgram(t *testing.T) {
	testProgram(t, newTestEnv(t))
}

func TestProgramPool(t *testing.T) {
	e := newTestEnv(t)
	usePool(t, e.p)
	testProgram(t, e)
}

func testProgram(t *testing.T, e *testEnv) {
	regs := e.regs()

	// A system call.
	regs.Pc = codeAddr
	e.wantSyscall(t, codeAddr+0x8)
	if regs.Regs[8] != 172 {
		t.Errorf("X8 = %d, want 172", regs.Regs[8])
	}

	// FP and TLS state goes in and comes out.
	fpsr, fpcr, q := fpState(*e.ac.FloatingPointData())
	binary.LittleEndian.PutUint64(q[0][:], 0x1122334455667788)
	regs.TPIDR_EL0 = 0xabcd
	e.wantSyscall(t, codeAddr+0x14)
	if regs.Regs[2] != 0x1122334455667788 {
		t.Errorf("X2 = %#x, want D0 0x1122334455667788", regs.Regs[2])
	}
	if regs.Regs[3] != 0xabcd {
		t.Errorf("X3 = %#x, want TPIDR_EL0 0xabcd", regs.Regs[3])
	}

	// A store to unmapped memory faults.
	regs.Regs[0], regs.Regs[1] = 42, dataAddr
	info, at, err := e.switchTo(t)
	if err != platform.ErrContextSignal || info.Signo != int32(linux.SIGSEGV) || info.Addr() != dataAddr || !at.Write {
		t.Fatalf("Switch = %+v, %v, %v; want SIGSEGV at %#x for write", info, at, err, dataAddr)
	}
	if regs.Pc != codeAddr+0x14 {
		t.Fatalf("PC after fault = %#x, want %#x", regs.Pc, codeAddr+0x14)
	}

	// After the memory is mapped, the store succeeds.
	fr := e.allocate(t, make([]byte, 8))
	if err := e.as.MapFile(dataAddr, e.mf, fr, hostarch.ReadWrite, false); err != nil {
		t.Fatalf("MapFile(data): %v", err)
	}
	e.wantSyscall(t, codeAddr+0x1c)
	buf := make([]byte, 8)
	ims, _ := e.mf.MapInternal(fr, hostarch.Read)
	safemem.CopySeq(safemem.BlockSeqOf(safemem.BlockFromSafeSlice(buf)), ims)
	if got := binary.LittleEndian.Uint64(buf); got != 42 {
		t.Errorf("stored value = %d, want 42", got)
	}

	// An interrupt stops a guest loop. All of the application state comes
	// out as it went in.
	setState := func() {
		for i := range regs.Regs {
			regs.Regs[i] = 0x1000 + uint64(i)
		}
		regs.Sp = 0x7ff0
		regs.Pstate = 0x60000000 // Z and C.
		regs.TPIDR_EL0 = 0x1234
		*fpsr, *fpcr = 1<<27, 1<<22 // QC; round towards plus infinity.
		for i := range q {
			for j := range q[i] {
				q[i][j] = byte(i*16 + j)
			}
		}
	}
	checkState := func(when string, pc uint64) {
		t.Helper()
		for i, v := range regs.Regs {
			if v != 0x1000+uint64(i) {
				t.Errorf("%s: X%d = %#x, want %#x", when, i, v, 0x1000+uint64(i))
			}
		}
		if regs.Pc != pc || regs.Sp != 0x7ff0 || regs.Pstate != 0x60000000 || regs.TPIDR_EL0 != 0x1234 {
			t.Errorf("%s: PC %#x, SP %#x, PSTATE %#x, TPIDR_EL0 %#x; want %#x, 0x7ff0, 0x60000000, 0x1234", when, regs.Pc, regs.Sp, regs.Pstate, regs.TPIDR_EL0, pc)
		}
		if *fpsr != 1<<27 || *fpcr != 1<<22 {
			t.Errorf("%s: FPSR %#x, FPCR %#x; want %#x, %#x", when, *fpsr, *fpcr, 1<<27, 1<<22)
		}
		for i := range q {
			for j := range q[i] {
				if q[i][j] != byte(i*16+j) {
					t.Errorf("%s: Q%d = %x", when, i, q[i])
					break
				}
			}
		}
	}
	setState()
	timer := time.AfterFunc(20*time.Millisecond, e.c.Interrupt)
	defer timer.Stop()
	if _, _, err := e.switchTo(t); err != platform.ErrContextInterrupt {
		t.Fatalf("Switch = %v, want ErrContextInterrupt", err)
	}
	checkState("after interrupt", codeAddr+0x1c)

	// The same for a system call.
	regs.Pc = codeAddr + 0x20
	e.wantSyscall(t, codeAddr+0x24)
	checkState("after system call", codeAddr+0x24)

	// After Unmap, the store faults again: the TLB was invalidated.
	e.as.Unmap(dataAddr, hostarch.PageSize)
	regs.Regs[1] = dataAddr
	regs.Pc = codeAddr + 0x14
	if info, _, err := e.switchTo(t); err != platform.ErrContextSignal || info.Signo != int32(linux.SIGSEGV) {
		t.Fatalf("Switch after Unmap = %+v, %v, want SIGSEGV", info, err)
	}
}

func TestUndefinedInstruction(t *testing.T) {
	e := newTestEnv(t)
	// The zero word after the program is an undefined instruction.
	e.regs().Pc = codeAddr + uint64(4*len(program))
	info, _, err := e.switchTo(t)
	if err != platform.ErrContextSignal || info.Signo != int32(linux.SIGILL) {
		t.Fatalf("Switch = %+v, %v, want SIGILL", info, err)
	}
}

func TestIDRegisterRead(t *testing.T) {
	e := newTestEnv(t)
	regs := e.regs()
	regs.Pc = codeAddr + 0x28
	// Each emulated MRS returns ErrContextInterrupt, and the next Switch
	// continues after it.
	for i := 0; ; i++ {
		_, _, err := e.switchTo(t)
		if err == nil {
			break
		}
		if err != platform.ErrContextInterrupt || i > 10 {
			t.Fatalf("Switch = %v, want a system call", err)
		}
	}
	if regs.Pc != codeAddr+0x38 {
		t.Fatalf("PC after system call = %#x, want %#x", regs.Pc, codeAddr+0x38)
	}
	fs := cpuid.HostFeatureSet()
	for _, r := range []struct {
		name string
		got  uint64
		reg  cpuid.SysReg
	}{
		{"MIDR_EL1", regs.Regs[4], cpuid.SysReg{Op0: 3}},
		{"ID_AA64ISAR0_EL1", regs.Regs[5], cpuid.SysReg{Op0: 3, CRm: 6}},
	} {
		if want, _ := fs.IDRegister(r.reg); r.got != want {
			t.Errorf("%s = %#x, want %#x", r.name, r.got, want)
		}
	}

	// An MRS that Linux does not emulate is an undefined instruction.
	info, _, err := e.switchTo(t)
	if err != platform.ErrContextSignal || info.Signo != int32(linux.SIGILL) {
		t.Fatalf("Switch = %+v, %v, want SIGILL", info, err)
	}
	if regs.Pc != codeAddr+0x38 {
		t.Errorf("PC after SIGILL = %#x, want %#x", regs.Pc, codeAddr+0x38)
	}
}

// inUse returns the number of page table pages that are not free.
func (m *ptMemory) inUse() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.chunks)*ptChunkSize/hostarch.PageSize - int(m.end-m.next)/hostarch.PageSize - len(m.pool)
}

// TestPageTablePages checks that Unmap returns the page table pages that it
// frees, and that Release returns all pages of an address space, including
// the root.
// The application cannot read or write the stub page or a state page.
func TestStubPagesAccess(t *testing.T) {
	e := newTestEnv(t)
	regs := e.regs()
	for _, addr := range []uint64{stubVA, stateVA} {
		for _, pc := range []uint64{codeAddr + 0x14, codeAddr + 0x3c} {
			regs.Regs[1] = addr
			regs.Pc = pc
			info, _, err := e.switchTo(t)
			if err != platform.ErrContextSignal || info.Signo != int32(linux.SIGSEGV) {
				t.Errorf("access to %#x at PC %#x: Switch = %+v, %v; want SIGSEGV", addr, pc, info, err)
			}
			if regs.Pc != pc {
				t.Errorf("access to %#x: PC = %#x, want %#x", addr, regs.Pc, pc)
			}
		}
	}
}

func TestPageTablePages(t *testing.T) {
	e := newTestEnv(t)
	fr := e.allocate(t, []byte{1})
	// Addresses that are in different tables at every level.
	addrs := []hostarch.Addr{0x400000, 1 << 36, 1 << 46}
	base := e.p.ptMem.inUse()
	for i := 0; i < 50; i++ {
		as, err := e.p.NewAddressSpace(platform.AddressSpaceOptions{})
		if err != nil {
			t.Fatalf("NewAddressSpace: %v", err)
		}
		empty := e.p.ptMem.inUse()
		for _, addr := range addrs {
			if err := as.MapFile(addr, e.mf, fr, hostarch.Read, false); err != nil {
				t.Fatalf("MapFile(%#x): %v", addr, err)
			}
		}
		// pagetables frees a table only when the range covers all of it.
		as.Unmap(0, maxUserAddress)
		if got := e.p.ptMem.inUse(); got != empty {
			t.Fatalf("after Unmap: %d pages in use, want %d", got, empty)
		}
		for _, addr := range addrs {
			if err := as.MapFile(addr, e.mf, fr, hostarch.Read, false); err != nil {
				t.Fatalf("MapFile(%#x): %v", addr, err)
			}
		}
		as.Release()
	}
	if got := e.p.ptMem.inUse(); got != base {
		t.Errorf("after Release: %d pages in use, want %d", got, base)
	}
}

// BenchmarkSyscall measures a system call through Switch.
func BenchmarkSyscallPool(b *testing.B) {
	e := newTestEnv(b)
	usePool(b, e.p)
	e.regs().Pc = codeAddr + 0x20
	for b.Loop() {
		if _, _, err := e.switchTo(b); err != nil {
			b.Fatalf("Switch: %v", err)
		}
	}
}

func BenchmarkSyscall(b *testing.B) {
	e := newTestEnv(b)
	e.regs().Pc = codeAddr + 0x20
	for b.Loop() {
		if _, _, err := e.switchTo(b); err != nil {
			b.Fatalf("Switch: %v", err)
		}
	}
}
