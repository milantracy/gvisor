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

package el1

import (
	"os"
	"runtime"
	"sync"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
	"gvisor.dev/gvisor/pkg/abi/linux"
	"gvisor.dev/gvisor/pkg/cpuid"
	"gvisor.dev/gvisor/pkg/hostarch"
	"gvisor.dev/gvisor/pkg/memutil"
	"gvisor.dev/gvisor/pkg/sentry/arch"
	"gvisor.dev/gvisor/pkg/sentry/pgalloc"
	"gvisor.dev/gvisor/pkg/sentry/platform"
	"gvisor.dev/gvisor/pkg/sentry/usage"
)

const (
	codeAddr = 0x400000
	dataAddr = 0x600000
	pageSize = 4096
)

// Instructions of the test programs.
const (
	insnSVC       = 0xd4000001 // svc #0
	insnAddX0     = 0x91000400 // add x0, x0, #1
	insnFmovD1X0  = 0x9e670001 // fmov d1, x0
	insnLdrX1X2   = 0xf9400041 // ldr x1, [x2]
	insnStrX1X2   = 0xf9000041 // str x1, [x2]
	insnBSelf     = 0x14000000 // b .
	insnBBack2    = 0x17fffffe // b .-8
	insnBBack1    = 0x17ffffff // b .-4
	insnMrsTPIDR3 = 0xd53bd043 // mrs x3, tpidr_el0
)

var (
	platformOnce sync.Once
	testPlatform *EL1
)

func newPlatform(t testing.TB) *EL1 {
	platformOnce.Do(func() {
		p, err := New(platform.Options{ApplicationCores: 4})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		testPlatform = p
	})
	return testPlatform
}

// testMM implements the part of platform.MemoryManager that Switch uses.
type testMM struct {
	platform.MemoryManager
	as *addressSpace
}

func (m *testMM) AddressSpace() platform.AddressSpace { return m.as }

// app is an application: an address space with a code page and a data
// page, and a context.
type app struct {
	t    testing.TB
	mm   *testMM
	c    *context
	ac   *arch.Context64
	code []uint32
	data []uint64
}

func newPages(t testing.TB, n int) []byte {
	mem, err := unix.Mmap(-1, 0, n*pageSize, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_ANONYMOUS|unix.MAP_PRIVATE)
	if err != nil {
		t.Fatalf("mmap: %v", err)
	}
	return mem
}

func (a *app) mapPages(addr hostarch.Addr, mem []byte, at hostarch.AccessType) {
	a.mm.as.mu.Lock()
	defer a.mm.as.mu.Unlock()
	inv, err := a.mm.as.mapLocked(addr, uintptr(unsafe.Pointer(&mem[0])), uintptr(len(mem)), at, hostarch.MemoryTypeWriteBack)
	if err != nil {
		a.t.Fatalf("mapLocked: %v", err)
	}
	if inv {
		a.mm.as.invalidate()
	}
}

func newApp(t testing.TB, program ...uint32) *app {
	p := newPlatform(t)
	as, err := p.NewAddressSpace(platform.AddressSpaceOptions{})
	if err != nil {
		t.Fatalf("NewAddressSpace: %v", err)
	}
	a := &app{t: t, mm: &testMM{as: as.(*addressSpace)}, c: p.NewContext(nil).(*context), ac: arch.New(arch.ARM64)}
	code, data := newPages(t, 1), newPages(t, 1)
	a.code = unsafe.Slice((*uint32)(unsafe.Pointer(&code[0])), pageSize/4)
	a.data = unsafe.Slice((*uint64)(unsafe.Pointer(&data[0])), pageSize/8)
	copy(a.code, program)
	a.mapPages(codeAddr, code, hostarch.ReadExecute)
	a.mapPages(dataAddr, data, hostarch.ReadWrite)
	a.ac.Regs.Pc = codeAddr
	a.ac.Regs.Sp = dataAddr + pageSize
	t.Cleanup(func() {
		a.c.Release()
		a.mm.as.Release()
	})
	return a
}

func (a *app) run() (*linux.SignalInfo, hostarch.AccessType, error) {
	return a.c.Switch(nil, a.mm, a.ac, 0)
}

// syscall runs the application to its next system call.
func (a *app) syscall() {
	a.t.Helper()
	if info, _, err := a.run(); err != nil {
		st := a.c.sp.st
		_, phys, size, opts := a.mm.as.pt.Lookup(hostarch.Addr(st.far).RoundDown(), false)
		a.t.Fatalf("Switch: got %v (signal %d, code %d, address %#x, PC %#x, ESR %#x, TTBR0 %#x; page tables have %#x, size %#x, %+v), want a system call", err, info.Signo, info.Code, info.Addr(), a.ac.Regs.Pc, st.esr, st.appTTBR, phys, size, opts)
	}
}

// fault runs the application to its next fault and checks the fault.
func (a *app) fault(addr uint64, write bool, code int32) {
	a.t.Helper()
	info, at, err := a.run()
	if err != platform.ErrContextSignal {
		a.t.Fatalf("Switch: got %v, want a signal", err)
	}
	if info.Signo != int32(linux.SIGSEGV) || info.Addr() != addr || info.Code != code || at.Write != write {
		a.t.Errorf("fault: got signal %d, code %d, address %#x, access %v; want SIGSEGV, code %d, address %#x, write %t", info.Signo, info.Code, info.Addr(), at, code, addr, write)
	}
}

// TestRegisters checks that the application gets all registers, and that
// the Sentry gets them back.
func TestRegisters(t *testing.T) {
	a := newApp(t, insnSVC, insnBBack1)
	fp := []byte(*a.ac.FloatingPointData())
	for round := uint64(0); round < 1000; round++ {
		for i := range a.ac.Regs.Regs {
			a.ac.Regs.Regs[i] = round<<32 | uint64(i)<<8 | 0x5a
		}
		a.ac.Regs.Sp = dataAddr + 0x800 + round*16
		a.ac.Regs.Pstate = 0x60000000 // Z and C.
		a.ac.Regs.TPIDR_EL0 = 0x1234500000 + round
		for i := 16; i < len(fp); i++ {
			fp[i] = byte(uint64(i) + round)
		}
		fp[0], fp[8+2] = byte(round&0x1f), byte(round&3)<<6 // FPSR flags, FPCR rounding mode.
		want := *a.ac
		wantFP := append([]byte(nil), fp...)
		a.ac.Regs.Pc = codeAddr

		a.syscall()

		if a.ac.Regs.Pc != codeAddr+4 {
			t.Fatalf("round %d: PC is %#x, want %#x", round, a.ac.Regs.Pc, codeAddr+4)
		}
		a.ac.Regs.Pc = want.Regs.Pc
		if a.ac.Regs != want.Regs {
			t.Fatalf("round %d: registers changed:\n got %+v\nwant %+v", round, a.ac.Regs, want.Regs)
		}
		if string(fp) != string(wantFP) {
			t.Fatalf("round %d: the floating-point state changed", round)
		}
	}
}

// TestApplicationState checks that the Sentry sees the changes that the
// application makes.
func TestApplicationState(t *testing.T) {
	a := newApp(t, insnAddX0, insnFmovD1X0, insnMrsTPIDR3, insnSVC, 0x17fffffc /* b .-16 */)
	fp := []byte(*a.ac.FloatingPointData())
	a.ac.Regs.TPIDR_EL0 = 77
	for i := uint64(1); i <= 100; i++ {
		a.syscall()
		d1 := *(*uint64)(unsafe.Pointer(&fp[16+16]))
		if a.ac.Regs.Regs[0] != i || d1 != i || a.ac.Regs.Regs[3] != 77 {
			t.Fatalf("after %d rounds: X0 is %d, D1 is %d, X3 is %d", i, a.ac.Regs.Regs[0], d1, a.ac.Regs.Regs[3])
		}
		// Go code of the test used floating-point registers in between.
		_ = float64(i) * 1.5
	}
}

// TestCounter checks that the application can read the virtual counter, as
// the vDSO does.
func TestCounter(t *testing.T) {
	a := newApp(t, 0xd53be040 /* mrs x0, cntvct_el0 */, insnSVC, insnBBack2)
	a.syscall()
	first := a.ac.Regs.Regs[0]
	time.Sleep(time.Millisecond)
	a.syscall()
	if second := a.ac.Regs.Regs[0]; first == 0 || second <= first {
		t.Errorf("counter: got %d, then %d", first, second)
	}
}

// TestIDRegisters checks that the application can read the ID registers that
// Linux emulates and CTR_EL0, and no other register of EL1.
func TestIDRegisters(t *testing.T) {
	cpuid.Initialize()
	a := newApp(t,
		0xd5380000, // mrs x0, midr_el1
		0xd5380601, // mrs x1, id_aa64isar0_el1
		0xd53b0022, // mrs x2, ctr_el0
		insnSVC,
		0xd5381000, // mrs x0, sctlr_el1
		insnBSelf)
	a.ac.Regs.Regs[1] = ^uint64(0)
	for {
		_, _, err := a.run()
		if err == nil {
			break
		}
		if err != platform.ErrContextInterrupt {
			t.Fatalf("Switch: got %v at PC %#x (ESR %#x), want a system call", err, a.ac.Regs.Pc, a.c.sp.st.esr)
		}
	}
	if impl := a.ac.Regs.Regs[0] >> 24 & 0xff; impl != uint64(cpuid.HostFeatureSet().CPUImplementer()) {
		t.Errorf("MIDR_EL1: got implementer %#x, want %#x", impl, cpuid.HostFeatureSet().CPUImplementer())
	}
	want, _ := cpuid.HostFeatureSet().IDRegister(cpuid.SysReg{Op0: 3, CRm: 6})
	if got := a.ac.Regs.Regs[1]; got != want {
		t.Errorf("ID_AA64ISAR0_EL1: got %#x, want %#x", got, want)
	}
	// Bit 31 of CTR_EL0 is RES1.
	if ctr := a.ac.Regs.Regs[2]; ctr&(1<<31) == 0 {
		t.Errorf("CTR_EL0: got %#x", ctr)
	}
	info, _, err := a.run()
	if err != platform.ErrContextSignal || info.Signo != int32(linux.SIGILL) {
		t.Fatalf("Switch: got %v and %+v, want SIGILL", err, info)
	}
	if want := uint64(codeAddr + 16); a.ac.Regs.Pc != want || info.Addr() != want {
		t.Errorf("SIGILL: PC %#x, address %#x, want %#x", a.ac.Regs.Pc, info.Addr(), want)
	}
}

// TestFaults checks the faults of the application, and that the application
// cannot get access to memory of the Sentry.
func TestFaults(t *testing.T) {
	a := newApp(t, insnLdrX1X2, insnSVC, insnStrX1X2, insnSVC, insnBSelf)
	const other = 0x700000

	// A page that is not there.
	a.ac.Regs.Regs[2] = other + 8
	a.fault(other+8, false, segvMapErr)
	if a.ac.Regs.Pc != codeAddr {
		t.Errorf("PC after the fault is %#x, want %#x", a.ac.Regs.Pc, codeAddr)
	}
	// The Sentry maps the page read-only, and the load works.
	page := newPages(t, 1)
	*(*uint64)(unsafe.Pointer(&page[8])) = 0xfeedface
	a.mapPages(other, page, hostarch.Read)
	a.syscall()
	if a.ac.Regs.Regs[1] != 0xfeedface {
		t.Errorf("load: got %#x, want 0xfeedface", a.ac.Regs.Regs[1])
	}
	// A store to the read-only page.
	a.ac.Regs.Regs[1] = 0xabcd
	a.fault(other+8, true, segvAccErr)
	a.mapPages(other, page, hostarch.ReadWrite)
	a.syscall()
	if got := *(*uint64)(unsafe.Pointer(&page[8])); got != 0xabcd {
		t.Errorf("store: the page has %#x, want 0xabcd", got)
	}
	// The Sentry removes the page.
	a.mm.as.Unmap(other, pageSize)
	a.ac.Regs.Pc = codeAddr
	a.fault(other+8, false, segvMapErr)

	// Memory of the Sentry: a Go variable, the state of the context at
	// its address in the Sentry and in the upper half, and the vectors.
	secret := new(uint64)
	*secret = 0x5ec4e7
	for _, addr := range []uint64{
		uint64(uintptr(unsafe.Pointer(secret))),
		uint64(uintptr(unsafe.Pointer(a.c.sp.st))),
		uint64(a.c.sp.upper),
		uint64(a.c.p.vbar),
	} {
		a.ac.Regs.Pc = codeAddr
		a.ac.Regs.Regs[1] = 0
		a.ac.Regs.Regs[2] = addr
		info, _, err := a.run()
		if err != platform.ErrContextSignal || info.Signo != int32(linux.SIGSEGV) || info.Addr() != addr {
			t.Errorf("load from Sentry address %#x: got %v, %+v; want SIGSEGV at the address", addr, err, info)
		}
		if a.ac.Regs.Regs[1] != 0 {
			t.Errorf("load from Sentry address %#x: the application got %#x", addr, a.ac.Regs.Regs[1])
		}
	}
	runtime.KeepAlive(secret)
}

// TestAddressSpaces checks that two address spaces with different pages at
// one address do not see the page of the other.
func TestAddressSpaces(t *testing.T) {
	var apps [3]*app
	for i := range apps {
		apps[i] = newApp(t, insnLdrX1X2, insnSVC, insnBBack2)
		apps[i].data[0] = uint64(1000 + i)
		apps[i].ac.Regs.Regs[2] = dataAddr
	}
	for round := 0; round < 100; round++ {
		for i, a := range apps {
			a.data[0] = uint64(1000*round + i)
			a.syscall()
			if got := a.ac.Regs.Regs[1]; got != uint64(1000*round+i) {
				t.Fatalf("round %d, application %d: got %d", round, i, got)
			}
		}
	}
}

// TestMemoryFile maps pages of a memory file of the Sentry with MapFile,
// as the memory manager of the Sentry does.
func TestMemoryFile(t *testing.T) {
	fd, err := memutil.CreateMemFD("el1-test", 0)
	if err != nil {
		t.Fatalf("CreateMemFD: %v", err)
	}
	mf, err := pgalloc.NewMemoryFile(os.NewFile(uintptr(fd), "el1-test"), pgalloc.MemoryFileOpts{})
	if err != nil {
		t.Fatalf("NewMemoryFile: %v", err)
	}
	defer mf.Destroy()
	const pages = 300
	fr, err := mf.Allocate(pages*pageSize, pgalloc.AllocOpts{Kind: usage.Anonymous})
	if err != nil {
		t.Fatalf("Allocate: %v", err)
	}
	// The application stores X1 to each page, and loads it again.
	a := newApp(t, insnStrX1X2, insnLdrX1X2, insnSVC, 0x17fffffd /* b .-12 */)
	const base = 0x10000000
	if err := a.mm.as.MapFile(base, mf, fr, hostarch.ReadWrite, false); err != nil {
		t.Fatalf("MapFile: %v", err)
	}
	for i := uint64(0); i < pages; i++ {
		a.ac.Regs.Regs[1] = 0xa000 + i
		a.ac.Regs.Regs[2] = base + i*pageSize + 16
		a.syscall()
	}
	// The Sentry sees the stores in its mapping of the file.
	bs, err := mf.MapInternal(fr, hostarch.Read)
	if err != nil {
		t.Fatalf("MapInternal: %v", err)
	}
	i := uint64(0)
	for !bs.IsEmpty() {
		b := bs.Head()
		bs = bs.Tail()
		for off := 0; off < b.Len(); off += pageSize {
			if got := *(*uint64)(unsafe.Pointer(b.Addr() + uintptr(off) + 16)); got != 0xa000+i {
				t.Fatalf("page %d of the file has %#x, want %#x", i, got, 0xa000+i)
			}
			i++
		}
	}
	if i != pages {
		t.Fatalf("the Sentry sees %d pages, want %d", i, pages)
	}
}

// TestInterrupt checks that Interrupt stops an application that does not
// make system calls.
func TestInterrupt(t *testing.T) {
	a := newApp(t, insnBSelf)
	// An interrupt before Switch.
	a.c.Interrupt()
	if _, _, err := a.run(); err != platform.ErrContextInterrupt {
		t.Fatalf("Switch after Interrupt: got %v, want ErrContextInterrupt", err)
	}
	for i := 0; i < 50; i++ {
		go func() {
			time.Sleep(time.Duration(i%5) * time.Millisecond)
			a.c.Interrupt()
		}()
		start := time.Now()
		if _, _, err := a.run(); err != platform.ErrContextInterrupt {
			t.Fatalf("round %d: got %v, want ErrContextInterrupt", i, err)
		}
		if d := time.Since(start); d > time.Second {
			t.Fatalf("round %d: the interrupt took %v", i, d)
		}
		if a.ac.Regs.Pc != codeAddr {
			t.Fatalf("round %d: PC is %#x", i, a.ac.Regs.Pc)
		}
	}
}

// TestInterruptRace sends interrupts at all points of Switch.
func TestInterruptRace(t *testing.T) {
	a := newApp(t, insnSVC, insnBBack1)
	done := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-done:
				return
			default:
				a.c.Interrupt()
				runtime.Gosched()
			}
		}
	}()
	calls, interrupts := 0, 0
	for i := 0; i < 200000; i++ {
		if i%100 == 0 {
			// With one CPU, let the other goroutine run.
			runtime.Gosched()
		}
		switch _, _, err := a.run(); err {
		case nil:
			calls++
		case platform.ErrContextInterrupt:
			interrupts++
		default:
			t.Fatalf("Switch: %v", err)
		}
	}
	close(done)
	wg.Wait()
	t.Logf("%d system calls, %d interrupts", calls, interrupts)
	if calls == 0 || interrupts == 0 {
		t.Errorf("want system calls and interrupts")
	}
}

// TestGarbageCollection checks that the Go runtime can stop all goroutines
// while an application runs.
func TestGarbageCollection(t *testing.T) {
	a := newApp(t, insnBSelf)
	done := make(chan time.Duration)
	go func() {
		start := time.Now()
		for i := 0; i < 20; i++ {
			runtime.GC()
		}
		d := time.Since(start)
		a.c.Interrupt()
		done <- d
	}()
	if _, _, err := a.run(); err != platform.ErrContextInterrupt {
		t.Fatalf("Switch: got %v, want ErrContextInterrupt", err)
	}
	t.Logf("20 garbage collections while the application was in a loop: %v", <-done)
}

// TestConcurrent runs applications on many threads.
func TestConcurrent(t *testing.T) {
	const n = 8
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		a := newApp(t, insnAddX0, insnLdrX1X2, insnSVC, 0x17fffffd /* b .-12 */)
		a.data[0] = uint64(i)
		a.ac.Regs.Regs[2] = dataAddr
		wg.Add(1)
		go func() {
			defer wg.Done()
			for k := uint64(1); k <= 50000; k++ {
				if _, _, err := a.run(); err != nil {
					t.Errorf("application %d: %v", i, err)
					return
				}
				if a.ac.Regs.Regs[0] != k || a.ac.Regs.Regs[1] != uint64(i) {
					t.Errorf("application %d, call %d: X0 is %d, X1 is %d", i, k, a.ac.Regs.Regs[0], a.ac.Regs.Regs[1])
					return
				}
			}
		}()
	}
	wg.Wait()
}

// BenchmarkSyscall measures one system call of the application: Switch
// enters the application, and the application comes back.
func BenchmarkSyscall(b *testing.B) {
	a := newApp(b, insnSVC, insnBBack1)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		a.benchCall(b)
	}
}

// benchCall runs the application to its next system call. A signal of the
// Go runtime for the thread can interrupt the application.
func (a *app) benchCall(b *testing.B) {
	for {
		switch _, _, err := a.run(); err {
		case nil:
			return
		case platform.ErrContextInterrupt:
		default:
			b.Fatalf("Switch: %v", err)
		}
	}
}

// BenchmarkSyscallParallel is BenchmarkSyscall with one application for
// each thread.
func BenchmarkSyscallParallel(b *testing.B) {
	b.RunParallel(func(pb *testing.PB) {
		a := newApp(b, insnSVC, insnBBack1)
		for pb.Next() {
			a.benchCall(b)
		}
	})
}
