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
	"sync"

	pkgcontext "gvisor.dev/gvisor/pkg/context"
	"gvisor.dev/gvisor/pkg/hostarch"
	"gvisor.dev/gvisor/pkg/ring0/pagetables"
	"gvisor.dev/gvisor/pkg/sentry/memmap"
	"gvisor.dev/gvisor/pkg/sentry/platform"
)

// addressSpace implements platform.AddressSpace.
type addressSpace struct {
	platform.NoAddressSpaceIO

	p *EL1

	// mu protects the page tables.
	mu    sync.Mutex
	pt    *pagetables.PageTables
	alloc allocator

	// asid is the ASID of the address space. If it is maxASID, other
	// address spaces can have the same ASID.
	asid uint16

	// ttbr is the value of TTBR0_EL1 for the application.
	ttbr uint64
}

// MapFile implements platform.AddressSpace.MapFile.
func (as *addressSpace) MapFile(addr hostarch.Addr, f memmap.File, fr memmap.FileRange, at hostarch.AccessType, precommit bool) error {
	as.mu.Lock()
	defer as.mu.Unlock()
	bs, err := f.MapInternal(fr, hostarch.AccessType{Read: true, Write: at.Write})
	if err != nil {
		return err
	}
	mt := f.MemoryType()
	inv := false
	for !bs.IsEmpty() {
		b := bs.Head()
		bs = bs.Tail()
		prev, err := as.mapLocked(addr, b.Addr(), uintptr(b.Len()), at, mt)
		inv = inv || prev
		if err != nil {
			return err
		}
		addr += hostarch.Addr(b.Len())
	}
	if inv {
		as.invalidate()
	}
	return nil
}

// mapLocked maps the pages of the Sentry at [virtual, virtual+length) to
// addr in the application. It returns true if a mapping was there before.
func (as *addressSpace) mapLocked(addr hostarch.Addr, virtual, length uintptr, at hostarch.AccessType, mt hostarch.MemoryType) (bool, error) {
	opts := pagetables.MapOpts{AccessType: at, User: true, MemoryType: mt}
	inv := false
	var physical [64]uint64
	for length > 0 {
		n := length / hostarch.PageSize
		if n > uintptr(len(physical)) {
			n = uintptr(len(physical))
		}
		if err := translate(virtual, physical[:n]); err != nil {
			return inv, err
		}
		// Map each range of adjacent pages with one call.
		for i := uintptr(0); i < n; {
			j := i + 1
			for j < n && physical[j] == physical[j-1]+uint64(hostarch.PageSize) {
				j++
			}
			if as.pt.Map(addr+hostarch.Addr(i*hostarch.PageSize), (j-i)*hostarch.PageSize, opts, uintptr(physical[i])) {
				inv = true
			}
			i = j
		}
		addr += hostarch.Addr(n * hostarch.PageSize)
		virtual += n * hostarch.PageSize
		length -= n * hostarch.PageSize
	}
	return inv, nil
}

// invalidate removes the address space from the TLB of all vCPUs.
func (as *addressSpace) invalidate() {
	flushASID(uint64(as.asid) << 48)
	as.alloc.Recycle()
}

// Unmap implements platform.AddressSpace.Unmap.
func (as *addressSpace) Unmap(addr hostarch.Addr, length uint64) {
	as.mu.Lock()
	defer as.mu.Unlock()
	if as.pt.Unmap(addr, uintptr(length)) {
		as.invalidate()
	}
}

// Release implements platform.AddressSpace.Release.
func (as *addressSpace) Release() {
	as.mu.Lock()
	defer as.mu.Unlock()
	flushASID(uint64(as.asid) << 48)
	as.alloc.drain()
	if as.asid != maxASID {
		as.p.mu.Lock()
		as.p.asidFree = append(as.p.asidFree, as.asid)
		as.p.mu.Unlock()
	}
}

// PreFork implements platform.AddressSpace.PreFork.
func (*addressSpace) PreFork() {}

// PostFork implements platform.AddressSpace.PostFork.
func (*addressSpace) PostFork() {}

// PrepareForPtrace implements platform.AddressSpace.PrepareForPtrace.
func (*addressSpace) PrepareForPtrace(pkgcontext.Context, platform.MemoryManager) error { return nil }

// UserModifiedGS implements platform.AddressSpace.UserModifiedGS.
func (*addressSpace) UserModifiedGS(pkgcontext.Context, platform.MemoryManager) error { return nil }
