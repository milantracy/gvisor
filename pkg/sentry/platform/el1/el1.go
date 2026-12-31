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

// Package el1 is a platform for a Sentry that runs at EL1 of a virtual
// machine. The application runs at EL0 of the same virtual machine. A system
// call of the application goes to the Sentry with no exit of the virtual
// machine.
//
// A host layer below the Sentry does the Linux system calls of the Sentry.
// It owns the page tables of the Sentry (TTBR0_EL1 while the Sentry runs)
// and the upper half of the address space (TTBR1_EL1). The platform needs
// three more calls from that layer:
//
//   - map pages of the Sentry at a second address in the upper half. The
//     upper half does not change when TTBR0_EL1 changes, so the vectors and
//     the state of a context are there;
//   - get the guest-physical address of pages of the Sentry, to write
//     application page tables;
//   - get memory whose guest-physical pages are adjacent, for page tables.
//
// Switch loads the application state and the application page tables, and
// enters EL0 with ERET. An exception from EL0 goes to the vectors of the
// platform, which save the state and return to Switch.
//
// To interrupt a context, the platform sends a signal to the thread. If the
// thread is in the application, the host layer makes a virtual IRQ pending,
// and the IRQ vector returns to Switch.
package el1

import (
	"fmt"
	"sync"

	"golang.org/x/sys/unix"
	pkgcontext "gvisor.dev/gvisor/pkg/context"
	"gvisor.dev/gvisor/pkg/hostarch"
	"gvisor.dev/gvisor/pkg/ring0"
	"gvisor.dev/gvisor/pkg/ring0/pagetables"
	"gvisor.dev/gvisor/pkg/seccomp"
	"gvisor.dev/gvisor/pkg/sentry/platform"
)

// System calls of the host layer.
const (
	sysMapUpper    = 1000
	sysTranslate   = 1001
	sysAllocContig = 1002
)

const (
	// maxASID is the largest ASID. All address spaces that do not get an
	// ASID of their own use it.
	maxASID = 0xff

	// stateChunk is the number of context state pages that the platform
	// maps in one call.
	stateChunk = 16
)

// EL1 implements platform.Platform.
type EL1 struct {
	platform.MMapMinAddr
	platform.NoCPUPreemptionDetection
	platform.NoCPUNumbers
	platform.UseHostGlobalMemoryBarrier

	cores int
	pid   int

	// vbar is the address of the vectors, and enter is the address of the
	// code that enters the application. Both are in the upper half.
	vbar, enter uintptr

	// kernelTTBR is the value of TTBR0_EL1 for the Sentry.
	kernelTTBR uint64

	pages pagePool

	mu sync.Mutex
	// asidNext is the next ASID that no address space had. asidFree has
	// the ASIDs that address spaces released.
	asidNext uint16
	asidFree []uint16
	// states has free context state pages: the address for the Sentry and
	// the address in the upper half.
	states []statePage
}

type statePage struct {
	st    *state
	upper uintptr
}

// New returns a new platform.
func New(opts platform.Options) (*EL1, error) {
	p := &EL1{
		cores:      opts.ApplicationCores,
		pid:        unix.Getpid(),
		kernelTTBR: readTTBR0(),
		asidNext:   1,
	}
	if p.cores <= 0 {
		p.cores = 1
	}
	code, err := unix.Mmap(-1, 0, int(hostarch.PageSize), unix.PROT_READ|unix.PROT_WRITE, unix.MAP_ANONYMOUS|unix.MAP_PRIVATE)
	if err != nil {
		return nil, fmt.Errorf("cannot map the stub code: %w", err)
	}
	enterOffset := writeStub(code)
	upper, err := mapUpper(code, true)
	if err != nil {
		return nil, fmt.Errorf("cannot map the stub code in the upper half: %w", err)
	}
	p.vbar = upper
	p.enter = upper + enterOffset
	return p, nil
}

// SupportsAddressSpaceIO implements platform.Platform.SupportsAddressSpaceIO.
func (*EL1) SupportsAddressSpaceIO() bool { return false }

// MapUnit implements platform.Platform.MapUnit.
func (*EL1) MapUnit() uint64 { return 0 }

// MaxUserAddress implements platform.Platform.MaxUserAddress.
func (*EL1) MaxUserAddress() hostarch.Addr { return hostarch.Addr(ring0.MaximumUserAddress) }

// NewAddressSpace implements platform.Platform.NewAddressSpace.
func (p *EL1) NewAddressSpace(platform.AddressSpaceOptions) (platform.AddressSpace, error) {
	as := &addressSpace{p: p}
	as.alloc.pages = &p.pages
	as.pt = pagetables.New(&as.alloc)
	p.mu.Lock()
	switch {
	case len(p.asidFree) > 0:
		as.asid = p.asidFree[len(p.asidFree)-1]
		p.asidFree = p.asidFree[:len(p.asidFree)-1]
	case p.asidNext < maxASID:
		as.asid = p.asidNext
		p.asidNext++
	default:
		as.asid = maxASID
	}
	p.mu.Unlock()
	as.ttbr = as.pt.TTBR0_EL1(false, as.asid)
	return as, nil
}

// NewContext implements platform.Platform.NewContext.
func (p *EL1) NewContext(pkgcontext.Context) platform.Context {
	c := &context{p: p}
	c.interrupt.Dst = c
	p.mu.Lock()
	if len(p.states) == 0 {
		mem, err := unix.Mmap(-1, 0, stateChunk*int(hostarch.PageSize), unix.PROT_READ|unix.PROT_WRITE, unix.MAP_ANONYMOUS|unix.MAP_PRIVATE)
		if err != nil {
			panic(fmt.Sprintf("el1: cannot map context state: %v", err))
		}
		upper, err := mapUpper(mem, false)
		if err != nil {
			panic(fmt.Sprintf("el1: cannot map context state in the upper half: %v", err))
		}
		for i := 0; i < stateChunk; i++ {
			p.states = append(p.states, statePage{
				st:    stateAt(mem, i*int(hostarch.PageSize)),
				upper: upper + uintptr(i)*hostarch.PageSize,
			})
		}
	}
	c.sp = p.states[len(p.states)-1]
	p.states = p.states[:len(p.states)-1]
	p.mu.Unlock()
	*c.sp.st = state{kTTBR: p.kernelTTBR}
	return c
}

// SeccompInfo implements platform.Platform.SeccompInfo.
func (*EL1) SeccompInfo() platform.SeccompInfo {
	return platform.StaticSeccompInfo{PlatformName: "el1", Filters: seccomp.NewSyscallRules()}
}

// ConcurrencyCount implements platform.Platform.ConcurrencyCount.
func (p *EL1) ConcurrencyCount() int { return p.cores }

type constructor struct{}

// New implements platform.Constructor.New.
func (constructor) New(opts platform.Options) (platform.Platform, error) {
	return New(opts)
}

// PrecompiledSeccompInfo implements platform.Constructor.PrecompiledSeccompInfo.
func (constructor) PrecompiledSeccompInfo() []platform.SeccompInfo {
	return []platform.SeccompInfo{(*EL1)(nil).SeccompInfo()}
}

func init() {
	platform.Register("el1", constructor{})
}
