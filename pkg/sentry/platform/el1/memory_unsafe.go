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
	"sync/atomic"
	"unsafe"

	"golang.org/x/sys/unix"
	"gvisor.dev/gvisor/pkg/hostarch"
	"gvisor.dev/gvisor/pkg/ring0/pagetables"
)

// mapUpper maps the pages of mem in the upper half and returns the address.
func mapUpper(mem []byte, exec bool) (uintptr, error) {
	var e uintptr
	if exec {
		e = 1
	}
	addr, _, errno := unix.RawSyscall(sysMapUpper, uintptr(unsafe.Pointer(&mem[0])), uintptr(len(mem)), e)
	if errno != 0 {
		return 0, errno
	}
	return addr, nil
}

// translate writes the guest-physical addresses of the len(out) pages from
// addr to out.
func translate(addr uintptr, out []uint64) error {
	if _, _, errno := unix.RawSyscall(sysTranslate, addr, uintptr(len(out)), uintptr(unsafe.Pointer(&out[0]))); errno != 0 {
		return errno
	}
	return nil
}

func stateAt(mem []byte, offset int) *state {
	return (*state)(unsafe.Pointer(&mem[offset]))
}

const (
	// chunkSize is the size of the memory that the pool gets in one call.
	chunkSize = 2 << 20

	maxChunks = 512
)

// chunk is memory whose guest-physical pages are adjacent.
type chunk struct {
	virtual, physical uintptr
}

// pagePool has pages for page tables. The translation between the address
// of a page and its guest-physical address needs no call and no lock.
type pagePool struct {
	mu      sync.Mutex
	chunks  [maxChunks]chunk
	nchunks atomic.Int32
	free    []*pagetables.PTEs
}

// alloc returns a zero page.
func (pp *pagePool) alloc() *pagetables.PTEs {
	pp.mu.Lock()
	defer pp.mu.Unlock()
	if len(pp.free) == 0 {
		n := pp.nchunks.Load()
		if n == maxChunks {
			panic("el1: too much page table memory")
		}
		addr, _, errno := unix.RawSyscall(sysAllocContig, chunkSize, 0, 0)
		if errno != 0 {
			panic("el1: cannot get memory for page tables: " + errno.Error())
		}
		var physical [1]uint64
		if err := translate(addr, physical[:]); err != nil {
			panic("el1: cannot translate page table memory: " + err.Error())
		}
		pp.chunks[n] = chunk{virtual: addr, physical: uintptr(physical[0])}
		pp.nchunks.Store(n + 1)
		for off := uintptr(0); off < chunkSize; off += hostarch.PageSize {
			pp.free = append(pp.free, (*pagetables.PTEs)(unsafe.Pointer(addr+off)))
		}
	}
	ptes := pp.free[len(pp.free)-1]
	pp.free = pp.free[:len(pp.free)-1]
	return ptes
}

// release takes back pages. The pages must be zero.
func (pp *pagePool) release(ptes []*pagetables.PTEs) {
	pp.mu.Lock()
	pp.free = append(pp.free, ptes...)
	pp.mu.Unlock()
}

//go:nosplit
func (pp *pagePool) physicalFor(ptes *pagetables.PTEs) uintptr {
	addr := uintptr(unsafe.Pointer(ptes))
	n := int(pp.nchunks.Load())
	for i := 0; i < n; i++ {
		if c := &pp.chunks[i]; addr-c.virtual < chunkSize {
			return c.physical + (addr - c.virtual)
		}
	}
	panic("el1: not a page table page")
}

//go:nosplit
func (pp *pagePool) lookup(physical uintptr) *pagetables.PTEs {
	n := int(pp.nchunks.Load())
	for i := 0; i < n; i++ {
		if c := &pp.chunks[i]; physical-c.physical < chunkSize {
			return (*pagetables.PTEs)(unsafe.Pointer(c.virtual + (physical - c.physical)))
		}
	}
	panic("el1: not a page table address")
}

// allocator implements pagetables.Allocator for one address space.
type allocator struct {
	pages *pagePool

	// used has all pages that the address space got from the pool.
	used []*pagetables.PTEs

	// pool has pages that the address space can use again.
	pool []*pagetables.PTEs

	// freed has pages that the page tables do not use now. A TLB can
	// still have their content.
	freed []*pagetables.PTEs
}

// NewPTEs implements pagetables.Allocator.NewPTEs.
func (a *allocator) NewPTEs() *pagetables.PTEs {
	if n := len(a.pool); n > 0 {
		ptes := a.pool[n-1]
		a.pool = a.pool[:n-1]
		return ptes
	}
	ptes := a.pages.alloc()
	a.used = append(a.used, ptes)
	return ptes
}

// PhysicalFor implements pagetables.Allocator.PhysicalFor.
//
//go:nosplit
func (a *allocator) PhysicalFor(ptes *pagetables.PTEs) uintptr {
	return a.pages.physicalFor(ptes)
}

// LookupPTEs implements pagetables.Allocator.LookupPTEs.
//
//go:nosplit
func (a *allocator) LookupPTEs(physical uintptr) *pagetables.PTEs {
	return a.pages.lookup(physical)
}

// FreePTEs implements pagetables.Allocator.FreePTEs.
func (a *allocator) FreePTEs(ptes *pagetables.PTEs) {
	a.freed = append(a.freed, ptes)
}

// Recycle implements pagetables.Allocator.Recycle.
func (a *allocator) Recycle() {
	a.pool = append(a.pool, a.freed...)
	a.freed = a.freed[:0]
}

// drain gives all pages back to the pool of the platform.
func (a *allocator) drain() {
	for _, ptes := range a.used {
		*ptes = pagetables.PTEs{}
	}
	a.pages.release(a.used)
	a.used, a.pool, a.freed = nil, nil, nil
}
