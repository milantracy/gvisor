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
	"sync/atomic"

	"golang.org/x/sys/unix"
	"gvisor.dev/gvisor/pkg/hvf"
	"gvisor.dev/gvisor/pkg/sync"
)

// Pages of the guest RAM.

// mmMu guards the page pool, the page tables, the areas and the pages of
// memory files.
var mmMu sync.Mutex

var (
	poolNext uint64 = pageSize // Page 0 is not used.
	poolFree []uint32
	poolUsed uint64
)

// Return of guest RAM to the host.
//
// A page of the host (16 KiB) has 4 pages of the guest. When none of the 4
// has content that the guest needs, the host page goes out of the
// guest-physical address space and the host can take its memory
// (MADV_FREE_REUSABLE). Hypervisor.framework keeps the memory of a page
// that is in the guest-physical address space, and of a page that this
// process replaces with a new mapping, so these two steps are necessary.
//
// The next access of the guest to the host page is a stage-2 fault, which
// puts the host page back. Before this process or the guest uses a host
// page that the host can take, the page becomes memory of this process
// again (MADV_FREE_REUSE) with zero content. Each access of this process to
// the RAM goes through ramReuse for that reason.

const (
	hpageSize = 0x4000
	hpageMask = hpageSize - 1

	pgFree  = 1 // The page is in poolFree.
	pgPunch = 2 // The page is in the range of the fallocate call in progress.

	hpOut      = 1 // The host page is not in the guest-physical address space.
	hpReusable = 2 // The host can take the memory of the host page.

	madvFreeReusable = 7
	madvFreeReuse    = 8
)

var (
	// pageFlags has the flags of each guest page. Guarded by mmMu.
	pageFlags = make([]uint8, ramSize/pageSize)
	// hpageState has the state of each host page. Writes are guarded by
	// ramMu. Reads are atomic.
	hpageState = make([]uint32, ramSize/hpageSize)
	ramMu      sync.Mutex
	// releaseOff is set if no memory goes back to the host.
	releaseOff atomic.Bool
	// releaseDebug is set if a host page that the host can take has no
	// access in this process, to find an access that does not use
	// ramReuse.
	releaseDebug bool

	hpagesReleased, hpagesRestored atomic.Uint64
)

// hpageAll returns true if each guest page of host page h has one of the
// flags.
func hpageAll(h uint64, flags uint8) bool {
	f := pageFlags[h/pageSize : h/pageSize+4]
	return f[0]&flags != 0 && f[1]&flags != 0 && f[2]&flags != 0 && f[3]&flags != 0
}

func hpGet(h uint64) uint32      { return atomic.LoadUint32(&hpageState[h/hpageSize]) }
func hpSet(h uint64, bit uint32) { atomic.StoreUint32(&hpageState[h/hpageSize], hpGet(h)|bit) }
func hpClear(h uint64, bit uint32) {
	atomic.StoreUint32(&hpageState[h/hpageSize], hpGet(h)&^bit)
}

// ramReuseLocked makes the host pages in [start, end) memory of this
// process again, with zero content. The caller has ramMu.
func ramReuseLocked(start, end uint64) {
	for h := start; h < end; {
		if hpGet(h)&hpReusable == 0 {
			h += hpageSize
			continue
		}
		e := h
		for e < end && hpGet(e)&hpReusable != 0 {
			hpClear(e, hpReusable)
			e += hpageSize
		}
		if releaseDebug {
			if err := unix.Mprotect(ram[h:e], unix.PROT_READ|unix.PROT_WRITE); err != nil {
				die("mprotect of the RAM")
			}
		}
		if err := unix.Madvise(ram[h:e], madvFreeReuse); err != nil {
			die("cannot use a part of the RAM again")
		}
		clear(ram[h:e])
		h = e
	}
}

// ramReuse makes the host page of ipa, which is in the RAM, memory of this
// process, before an access of this process.
func ramReuse(ipa uint64) {
	h := ipa &^ hpageMask
	if hpGet(h)&hpReusable != 0 {
		ramMu.Lock()
		ramReuseLocked(h, h+hpageSize)
		ramMu.Unlock()
	}
}

// pageBytes returns the memory from guest-physical address ipa to the end
// of its guest page, for an access of this process. It returns nil if the
// guest has no such address.
func pageBytes(ipa uint64) []byte {
	end := (ipa | pageMask) + 1
	if end > windowEnd {
		return nil
	}
	if ipa < ramSize {
		ramReuse(ipa)
	}
	return ram[ipa:end:end]
}

// ramRelease gives the host pages in [start, end) back to the host. No
// guest page in the range has content that the guest needs. It returns
// false if that is not possible: the pages stay, with zero content.
func ramRelease(start, end uint64) bool {
	if releaseOff.Load() {
		return false
	}
	ramMu.Lock()
	defer ramMu.Unlock()
	for h := start; h < end; {
		if hpGet(h)&hpOut != 0 {
			h += hpageSize
			continue
		}
		e := h
		for e < end && hpGet(e)&hpOut == 0 {
			e += hpageSize
		}
		if err := hvf.Unmap(h, e-h); err != nil {
			// Some pages of the range can be out. All can have zero
			// content.
			releaseOff.Store(true)
			ramReuseLocked(start, end)
			clear(ram[start:end])
			return false
		}
		for o := h; o < e; o += hpageSize {
			hpSet(o, hpOut)
		}
		hpagesReleased.Add((e - h) / hpageSize)
		h = e
	}
	for h := start; h < end; {
		if hpGet(h)&hpReusable != 0 {
			h += hpageSize
			continue
		}
		e := h
		for e < end && hpGet(e)&hpReusable == 0 {
			hpSet(e, hpReusable)
			e += hpageSize
		}
		if err := unix.Madvise(ram[h:e], madvFreeReusable); err != nil {
			die("cannot give a part of the RAM to the host")
		}
		if releaseDebug {
			if err := unix.Mprotect(ram[h:e], unix.PROT_NONE); err != nil {
				die("mprotect of the RAM")
			}
		}
		h = e
	}
	return true
}

// ramRestore puts the host page of ipa, and the host pages after it that
// are out, back in the guest-physical address space. It returns false if
// the host page was not out.
func ramRestore(ipa uint64) bool {
	h := ipa &^ hpageMask
	ramMu.Lock()
	defer ramMu.Unlock()
	if hpGet(h)&hpOut == 0 {
		return false
	}
	e := h
	for e < ramSize && e-h < 2<<20 && hpGet(e)&hpOut != 0 {
		hpClear(e, hpOut)
		e += hpageSize
	}
	ramReuseLocked(h, e)
	must(vmMap(h, e-h, hvf.MemoryRead|hvf.MemoryWrite|hvf.MemoryExec))
	hpagesRestored.Add((e - h) / hpageSize)
	return true
}

// pageAlloc returns the IPA of a zero page. The caller has mmMu.
func pageAlloc() uint64 {
	poolUsed++
	if n := len(poolFree); n > 0 {
		ipa := uint64(poolFree[n-1]) * pageSize
		poolFree = poolFree[:n-1]
		pageFlags[ipa/pageSize] &^= pgFree
		clear(pageBytes(ipa))
		return ipa
	}
	if poolNext >= ramSize {
		die("out of guest RAM")
	}
	ipa := poolNext
	poolNext += pageSize
	return ipa
}

// pageFree puts a page back in the pool. The caller has mmMu.
func pageFree(ipa uint64) {
	if ipa == 0 || ipa >= poolNext || ipa&pageMask != 0 || pageFlags[ipa/pageSize]&pgFree != 0 {
		// The program wrote a page table entry: the page is not one that
		// the pool gave, or it is free already.
		return
	}
	poolFree = append(poolFree, uint32(ipa/pageSize))
	poolUsed--
	pageFlags[ipa/pageSize] |= pgFree
	h := ipa &^ hpageMask
	if hpageAll(h, pgFree) {
		ramRelease(h, h+hpageSize)
	}
}
