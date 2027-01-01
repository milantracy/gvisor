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
	"slices"
	"sync/atomic"
	"syscall"

	"golang.org/x/sys/unix"
	"gvisor.dev/gvisor/pkg/hvf"
	"gvisor.dev/gvisor/pkg/sync"
)

// Host files in the guest-physical address space.
//
// A shared mapping of a host file must be the memory of the file, not a
// copy: another process of the host can have the same memory (the gofer
// and its flipcall channels, a file that the gofer gave). The host maps
// the file into the window of guest-physical addresses above the RAM, and
// the page tables of the guest point into the window. The host page has
// 16 KiB and the guest page has 4 KiB, so the host maps the range of the
// file that is aligned for the host, and a guest page is one quarter of a
// host page.

type hostmap struct {
	ipa, span uint64
	refs      int // Areas of the program that use the mapping.
}

type windowRange struct{ ipa, span uint64 }

const maxWindowFree = 256

var (
	windowNext uint64 = ramSize
	windowFree []windowRange
	// hmDead has the mappings with no area left. A TLB can still have a
	// page of them.
	hmDead []*hostmap

	// hostfileMu keeps the system calls that read, write or change the
	// size of a regular host file apart from the calls that map a host
	// file into the virtual machine or remove such a mapping. The first
	// group takes the lock for reading, and the second group for writing.
	// No known problem makes this necessary; it keeps the kernel of the
	// host away from a change of a file mapping during I/O on that file.
	hostfileMu sync.RWMutex
)

func windowAlloc(span uint64) uint64 {
	for i := range windowFree {
		if windowFree[i].span >= span {
			ipa := windowFree[i].ipa
			windowFree[i].ipa += span
			windowFree[i].span -= span
			if windowFree[i].span == 0 {
				windowFree = slices.Delete(windowFree, i, i+1)
			}
			return ipa
		}
	}
	if span > windowEnd-windowNext {
		return 0
	}
	ipa := windowNext
	windowNext += span
	return ipa
}

func windowRelease(ipa, span uint64) {
	if err := mapFixed(ipa, span, unix.PROT_NONE, unix.MAP_ANON|unix.MAP_PRIVATE, -1, 0); err != nil {
		die("cannot release a window range")
	}
	if ipa+span == windowNext {
		windowNext = ipa
	} else if len(windowFree) < maxWindowFree {
		windowFree = append(windowFree, windowRange{ipa, span})
	} // Else the range is lost.
}

// hostmapNew maps [off, off+length) of the host file. It returns the
// mapping and the offset of off in the mapping. The caller has mmMu.
func hostmapNew(host int, off, length uint64, writable bool) (*hostmap, uint64, syscall.Errno) {
	fo := off &^ hpageMask
	span := (off - fo + length + hpageMask) &^ hpageMask
	if span < length || int64(fo) < 0 {
		return nil, 0, unix.EINVAL
	}
	ipa := windowAlloc(span)
	if ipa == 0 {
		return nil, 0, unix.ENOMEM
	}
	// Hypervisor.framework does not take a shared mapping that the host
	// cannot write. A private mapping with no write access is equal to
	// it: no copy of a page is made.
	kind, prot, flags := unix.MAP_PRIVATE, unix.PROT_READ, hvf.MemoryRead|hvf.MemoryExec
	if writable {
		kind, prot, flags = unix.MAP_SHARED, unix.PROT_READ|unix.PROT_WRITE, flags|hvf.MemoryWrite
	}
	hostfileMu.Lock()
	if err := mapFixed(ipa, span, prot, kind, host, int64(fo)); err != nil {
		hostfileMu.Unlock()
		windowRelease(ipa, span)
		e, ok := err.(syscall.Errno)
		if !ok {
			e = unix.EIO
		}
		return nil, 0, e
	}
	must(vmMap(ipa, span, flags))
	hostfileMu.Unlock()
	return &hostmap{ipa: ipa, span: span, refs: 1}, off - fo, 0
}

func (hm *hostmap) unref() {
	hm.refs--
	if hm.refs == 0 {
		hmDead = append(hmDead, hm)
	}
}

// hostmapReap releases the mappings that no area uses. No TLB has their
// pages.
func hostmapReap() {
	if len(hmDead) == 0 {
		return
	}
	hostfileMu.Lock()
	for _, hm := range hmDead {
		must(hvf.Unmap(hm.ipa, hm.span))
		windowRelease(hm.ipa, hm.span)
	}
	hostfileMu.Unlock()
	clear(hmDead)
	hmDead = hmDead[:0]
}

func inWindow(ipa uint64) bool { return ipa >= ramSize && ipa < windowEnd }

// freeq has the pages that have no page table entry now, but that a TLB
// can still have.
var freeq []uint64

// Memory files (memfd). The pages are in the guest RAM, so a mapping of
// the file is a page table entry and no more.

type memfile struct {
	size atomic.Uint64
	// pages has the page number in the RAM of each page, or 0. Guarded by
	// mmMu.
	pages []uint32
}

const (
	// A memory file cannot have more pages than the RAM.
	memfileMaxPages = ramSize / pageSize
	noPage          = ^uint64(0)
)

// page returns the IPA of page n of the file. It makes the page if create
// is set. It returns noPage if create is set and the file cannot have a
// page n. The caller has mmMu.
func (f *memfile) page(n uint64, create bool) uint64 {
	if n >= memfileMaxPages {
		if create {
			return noPage
		}
		return 0
	}
	if n >= uint64(len(f.pages)) {
		if !create {
			return 0
		}
		want := uint64(max(len(f.pages), 1024))
		for want <= n {
			want *= 2
		}
		pages := make([]uint32, want)
		copy(pages, f.pages)
		f.pages = pages
	}
	if f.pages[n] == 0 && create {
		f.pages[n] = uint32(pageAlloc() / pageSize)
	}
	return uint64(f.pages[n]) * pageSize
}

// Stage-1 page tables of the program: 4 levels, 4 KiB pages. The program
// runs at EL1 and can write the tables, so their content is not trusted.

const (
	pteValid = 3
	pteKept  = 2 // The entry has a page, but the access is PROT_NONE.
	pteAddr  = 0x0000fffffffff000
	pteAF    = 1 << 10
	pteSH    = 3 << 8
	pteRO    = 1 << 7
	pteNG    = 1 << 11
	ptePXN   = 1 << 53
	pteUXN   = 1 << 54

	protRead  = 1
	protWrite = 2
	protExec  = 4
)

var ptRoot, sysRoot uint64

func pteAttrs(prot int) uint64 {
	// Not global: the program can use other page tables, with another
	// ASID, for an application.
	a := uint64(pteAF | pteSH | pteNG | pteUXN | pteValid)
	if prot&protWrite == 0 {
		a |= pteRO
	}
	if prot&protExec == 0 {
		a |= ptePXN
	}
	return a
}

// pteGet returns the entry of va, which is less than taskSize. With create,
// it makes the tables and the caller has mmMu. Without create, it returns
// nil if a table is absent.
func pteGet(va uint64, create bool) *uint64 {
	t := tableAt(ptRoot)
	for shift := 39; shift > 12; shift -= 9 {
		e := &t[(va>>shift)&0x1ff]
		v := atomic.LoadUint64(e)
		if v&1 == 0 {
			if !create {
				return nil
			}
			poolUsed-- // Not counted as memory of the program.
			v = pageAlloc() | pteValid
			atomic.StoreUint64(e, v)
		}
		t = tableAt(v & pteAddr)
	}
	return &t[(va>>12)&0x1ff]
}

// pteWalk calls fn for each entry in [start, end) that is not zero.
func pteWalk(t *[512]uint64, shift int, base, start, end uint64, fn func(pte *uint64)) {
	span := uint64(1) << shift
	for i := (start - base) >> shift; i < 512; i++ {
		va := base + i*span
		if va >= end {
			break
		}
		if shift == 12 {
			if t[i] != 0 {
				fn(&t[i])
			}
		} else if t[i]&1 != 0 {
			pteWalk(tableAt(t[i]&pteAddr), shift-9, va, max(start, va), min(end, va+span), fn)
		}
	}
}

func pteRange(start, end uint64, fn func(pte *uint64)) {
	if start >= end {
		return
	}
	pteWalk(tableAt(ptRoot), 39, 0, start, end, fn)
}

// The address space: a sorted list of areas.

type vma struct {
	start, end uint64
	prot       int
	file       *memfile // nil: private memory, or a host file.
	hm         *hostmap // The mapping of a host file, or nil.
	off        uint64   // The offset in file or in hm.
	sealed     bool     // mseal: the area cannot change or go away.
}

var (
	vmas     []vma
	mmapNext uint64 = stackTop - stackSize - 1<<30
)

// vmaLower returns the index of the first area that ends after addr.
func vmaLower(addr uint64) int {
	lo, hi := 0, len(vmas)
	for lo < hi {
		mid := (lo + hi) / 2
		if vmas[mid].end > addr {
			hi = mid
		} else {
			lo = mid + 1
		}
	}
	return lo
}

// vmaSplit makes addr a border between areas.
func vmaSplit(addr uint64) {
	i := vmaLower(addr)
	if i < len(vmas) && vmas[i].start < addr {
		hi := vmas[i]
		hi.start = addr
		if hi.file != nil || hi.hm != nil {
			hi.off += addr - vmas[i].start
		}
		if hi.hm != nil {
			hi.hm.refs++
		}
		vmas[i].end = addr
		vmas = slices.Insert(vmas, i+1, hi)
	}
}

func rangeFree(start, end uint64) bool {
	i := vmaLower(start)
	return i == len(vmas) || vmas[i].start >= end
}

func rangeSealed(start, end uint64) bool {
	for i := vmaLower(start); i < len(vmas) && vmas[i].start < end; i++ {
		if vmas[i].sealed {
			return true
		}
	}
	return false
}

// pteClear removes the entries of [start, end). private: the pages go to
// freeq. It returns true if an entry was valid.
func pteClear(start, end uint64, private bool) bool {
	valid := false
	pteRange(start, end, func(pte *uint64) {
		e := *pte
		if private {
			freeq = append(freeq, e&pteAddr)
		}
		if e&1 != 0 {
			valid = true
		}
		atomic.StoreUint64(pte, 0)
	})
	return valid
}

// unmapRange removes the areas in [start, end). It returns true if a valid
// page table entry was removed: the caller must flush the TLB and then
// free the pages in freeq.
func unmapRange(start, end uint64) bool {
	flush := false
	vmaSplit(start)
	vmaSplit(end)
	i := vmaLower(start)
	j := i
	for j < len(vmas) && vmas[j].start < end {
		v := &vmas[j]
		if pteClear(v.start, v.end, v.file == nil && v.hm == nil) {
			flush = true
		}
		if v.hm != nil {
			v.hm.unref()
		}
		j++
	}
	vmas = slices.Delete(vmas, i, j)
	return flush
}

// guestFlush runs the flush code in the guest if t is not nil, then frees
// the pages in freeq. The vCPU of t must be at EL1. The caller has mmMu.
func guestFlush(t *gthread) {
	if t != nil {
		pc := t.reg(hvf.RegPC)
		t.setReg(hvf.RegPC, stubVA+stubFlush)
		for {
			must(t.vcpu.Run())
			ex := t.vcpu.Exit()
			if ex.Reason == hvf.ExitException && ex.EC() == hvf.ECHVC64 && ex.Syndrome&0xffff == hvcFlushed {
				break
			}
			if ex.Reason == hvf.ExitException {
				die("unexpected exit in the flush code")
			}
		}
		t.setReg(hvf.RegPC, pc)
		flushes.Add(1)
	}
	for _, ipa := range freeq {
		pageFree(ipa)
	}
	freeq = freeq[:0]
	hostmapReap()
}

const (
	segvMaperr = 1
	segvAccerr = 2
)

// handleFault gives the page at va to the program, if an access of the
// given type is permitted. It returns 0, or the code of the SIGSEGV. stale
// is set if the page table entry was valid before: a TLB has an old entry.
func handleFault(va uint64, write, exec bool) (code int, stale bool) {
	mmMu.Lock()
	defer mmMu.Unlock()
	i := len(vmas)
	if va < taskSize {
		i = vmaLower(va)
	}
	if i == len(vmas) || vmas[i].start > va {
		return segvMaperr, false
	}
	v := &vmas[i]
	need := protRead | protWrite
	if exec {
		need = protExec
	} else if write {
		need = protWrite
	}
	if v.prot&need == 0 {
		return segvAccerr, false
	}
	pte := pteGet(va, true)
	e := *pte
	switch {
	case e&1 != 0:
		stale = true
	case e == 0:
		inArea := va&^pageMask - v.start
		var page uint64
		switch {
		case v.hm != nil:
			page = v.hm.ipa + v.off + inArea
		case v.file != nil:
			page = v.file.page((v.off+inArea)/pageSize, true)
		default:
			page = pageAlloc()
		}
		if page == noPage {
			return segvMaperr, false
		}
		atomic.StoreUint64(pte, page|pteAttrs(v.prot))
		demandFaults.Add(1)
	default:
		atomic.StoreUint64(pte, e&pteAddr|pteAttrs(v.prot))
	}
	return 0, stale
}

// Access to the memory of the program from the host.

// uptrIPA returns the guest-physical address of va, for an access of the
// given type. It returns false if the program has no such access.
func uptrIPA(va uint64, write bool) (uint64, bool) {
	for try := 0; try < 2; try++ {
		if va < taskSize {
			if pte := pteGet(va, false); pte != nil {
				e := atomic.LoadUint64(pte)
				if e&1 != 0 && !(write && e&pteRO != 0) {
					return e&pteAddr | va&pageMask, true
				}
			}
		}
		if code, _ := handleFault(va, write, false); code != 0 {
			return 0, false
		}
	}
	return 0, false
}

// uptr returns the memory of the program from va to the end of its page.
// It returns nil if the program has no such access.
func uptr(va uint64, write bool) []byte {
	ipa, ok := uptrIPA(va, write)
	if !ok {
		return nil
	}
	return pageBytes(ipa)
}

// catchFault is a deferred function of the functions that read or write
// memory of the program. A page of a host file mapping can be after the
// end of the file, and an access of this process to it is a fault, which
// the Go runtime makes a panic (debug.SetPanicOnFault).
func catchFault(ok *bool) {
	if r := recover(); r != nil {
		// A fault at an address that is not in ram is an error of
		// this process.
		if f, fault := r.(interface{ Addr() uintptr }); !fault || releaseDebug || !inRAM(f.Addr()) {
			panic(r)
		}
		*ok = false
	}
}

// copyGuarded copies src to dst, which is in ram. It returns false if the
// host has no memory at dst.
func copyGuarded(dst, src []byte) (ok bool) {
	ok = true
	defer catchFault(&ok)
	copy(dst, src)
	return
}

// copyOut writes src to the memory of the program at va.
func copyOut(va uint64, src []byte) (ok bool) {
	defer catchFault(&ok)
	for len(src) > 0 {
		p := uptr(va, true)
		if p == nil {
			return false
		}
		n := copy(p, src)
		va += uint64(n)
		src = src[n:]
	}
	return true
}

// copyIn reads the memory of the program at va to dst.
func copyIn(va uint64, dst []byte) (ok bool) {
	defer catchFault(&ok)
	for len(dst) > 0 {
		p := uptr(va, false)
		if p == nil {
			return false
		}
		n := copy(dst, p)
		va += uint64(n)
		dst = dst[n:]
	}
	return true
}

// stringIn reads a string of the program that has less than limit bytes.
func stringIn(va uint64, limit int) (s string, ok bool) {
	defer catchFault(&ok)
	var buf [pathLen]byte
	n := 0
	for n < limit && n < len(buf) {
		p := uptr(va+uint64(n), false)
		if p == nil {
			return "", false
		}
		for _, c := range p {
			if c == 0 {
				return string(buf[:n]), true
			}
			if n == limit || n == len(buf) {
				return "", false
			}
			buf[n] = c
			n++
		}
	}
	return "", false
}

const maxIOV = 256

// appendIov adds host I/O vectors for [va, va+n) of the program to iov,
// which has space for maxIOV vectors. got is the number of bytes that the
// new vectors have.
func appendIov(iov []iovec, va, n uint64, write bool) (out []iovec, got uint64) {
	for n > 0 {
		p := uptr(va, write)
		if p == nil {
			break
		}
		if uint64(len(p)) > n {
			p = p[:n]
		}
		if k := len(iov); k > 0 && iovecAdjacent(iov[k-1], p) {
			iov[k-1].len += uint64(len(p))
		} else {
			if k == maxIOV {
				break
			}
			iov = append(iov, hostIovec(p))
		}
		va += uint64(len(p))
		n -= uint64(len(p))
		got += uint64(len(p))
	}
	return iov, got
}

// uiov returns host I/O vectors for [va, va+n) of the program. ok is false
// if the program does not have the first byte.
func (t *gthread) uiov(va, n uint64, write bool) (iov []iovec, ok bool) {
	iov, got := appendIov(t.iov[:0], va, n, write)
	return iov, got > 0 || n == 0
}

// uiovs returns host I/O vectors for the n I/O vectors of the program at
// va. ok is false if the program does not have the first byte.
func (t *gthread) uiovs(va, n uint64, write bool) (iov []iovec, ok bool) {
	iov = t.iov[:0]
	n = min(n, maxGuestIOV)
	for i := uint64(0); i < n && len(iov) < maxIOV; i++ {
		var b [16]byte
		if !copyIn(va+i*16, b[:]) {
			return iov, false
		}
		base, length := le.Uint64(b[:]), le.Uint64(b[8:])
		if length == 0 {
			continue
		}
		var got uint64
		iov, got = appendIov(iov, base, length, write)
		if got == 0 {
			return iov, len(iov) > 0
		}
		if got < length {
			break
		}
	}
	return iov, true
}

// mmap and others.

const (
	// maxGuestIOV is the largest number of I/O vectors of the program
	// that one system call reads.
	maxGuestIOV = 1024

	// maxVMAs is the largest number of areas.
	maxVMAs = 65530

	lMapShared         = 0x01
	lMapFixed          = 0x10
	lMapAnonymous      = 0x20
	lMapFixedNoreplace = 0x100000
)

func roundUp(x uint64) uint64 { return (x + pageMask) &^ pageMask }

// mapRegion adds an area. The caller has mmMu.
func mapRegion(start, end uint64, prot int, file *memfile, hm *hostmap, off uint64) {
	vmas = slices.Insert(vmas, vmaLower(start), vma{start: start, end: end, prot: prot, file: file, hm: hm, off: off})
}

// findRange finds a free range of length bytes. The caller has mmMu.
func findRange(hint, length uint64) uint64 {
	hint &^= pageMask
	if hint >= 0x10000 && hint < taskSize && length <= taskSize-hint && rangeFree(hint, hint+length) {
		return hint
	}
	if length > mmapNext {
		return 0
	}
	cand := mmapNext - length
	for {
		if cand < 1<<32 {
			return 0
		}
		i := vmaLower(cand)
		if i == len(vmas) || vmas[i].start >= cand+length {
			break
		}
		if vmas[i].start < length {
			return 0
		}
		cand = vmas[i].start - length
	}
	mmapNext = cand
	return cand
}

func doMmap(t *gthread, addr, length uint64, prot, flags, fd int, off uint64) int64 {
	fixed := flags&(lMapFixed|lMapFixedNoreplace) != 0
	if length == 0 {
		return lEINVAL
	}
	if length > taskSize {
		return lENOMEM
	}
	length = roundUp(length)
	if fixed {
		if addr >= taskSize || length > taskSize-addr {
			return lENOMEM
		}
		if addr&pageMask != 0 {
			return lEINVAL
		}
	}
	mmMu.Lock()
	full := len(vmas) >= maxVMAs
	mmMu.Unlock()
	if full {
		return lENOMEM
	}
	var file *memfile
	host := -1
	sharedHost, writable := false, false
	if flags&lMapAnonymous == 0 {
		if off&pageMask != 0 {
			return lEINVAL
		}
		f := fdGet(fd)
		if f == nil {
			return lEBADF
		}
		defer f.put()
		switch f.kind {
		case fdMemfd:
			file = f.mem
		case fdHost:
			host = f.host
		default:
			return lEBADF
		}
		if file == nil && flags&lMapShared != 0 {
			sharedHost = true
			fl, _ := unix.FcntlInt(uintptr(host), unix.F_GETFL, 0)
			writable = fl&unix.O_ACCMODE != unix.O_RDONLY
			if prot&protWrite != 0 && !writable {
				return lEACCES
			}
		}
	}
	var ret int64
	flush := false
	mmMu.Lock()
	if fixed {
		if flags&lMapFixedNoreplace != 0 && !rangeFree(addr, addr+length) {
			mmMu.Unlock()
			return lEEXIST
		}
		if rangeSealed(addr, addr+length) {
			mmMu.Unlock()
			return lEPERM
		}
		flush = unmapRange(addr, addr+length)
	} else {
		addr = findRange(addr, length)
	}
	switch {
	case addr == 0:
		ret = lENOMEM
	case sharedHost:
		hm, delta, e := hostmapNew(host, off, length, writable)
		if hm == nil {
			ret = lerr(e)
		} else {
			mapRegion(addr, addr+length, prot, nil, hm, delta)
			ret = int64(addr)
		}
	default:
		mapRegion(addr, addr+length, prot, file, nil, off)
		ret = int64(addr)
	}
	if flush {
		guestFlush(t)
	} else {
		guestFlush(nil)
	}
	mmMu.Unlock()
	if ret > 0 && host >= 0 && !sharedHost {
		// A private mapping of a host file: a copy of the content. The
		// host reads into memory of this process, not into a page that
		// the page tables of the program give: that page can be a
		// mapping of the same file.
		var buf [pageSize]byte
		for o := uint64(0); o < length; o += pageSize {
			hostfileMu.RLock()
			n := hostPread(host, buf[:], int64(off+o))
			hostfileMu.RUnlock()
			if n <= 0 {
				break
			}
			mmMu.Lock()
			pte := pteGet(addr+o, true)
			if *pte == 0 {
				atomic.StoreUint64(pte, pageAlloc()|pteAttrs(prot))
			}
			p := pageBytes(*pte & pteAddr)
			mmMu.Unlock()
			if p == nil || !copyGuarded(p, buf[:n]) {
				break
			}
		}
	}
	return ret
}

func doMunmap(t *gthread, addr, length uint64) int64 {
	if addr&pageMask != 0 || length == 0 || addr >= taskSize || length > taskSize-addr {
		return lEINVAL
	}
	end := addr + roundUp(length)
	mmMu.Lock()
	defer mmMu.Unlock()
	if rangeSealed(addr, end) {
		return lEPERM
	}
	if unmapRange(addr, end) {
		guestFlush(t)
	} else {
		guestFlush(nil)
	}
	return 0
}

// doMseal does mseal: the areas of the range cannot change. All of the
// range must have areas.
func doMseal(addr, length, flags uint64) int64 {
	if addr&pageMask != 0 || flags != 0 || addr >= taskSize || length > taskSize-addr {
		return lEINVAL
	}
	end := addr + roundUp(length)
	mmMu.Lock()
	defer mmMu.Unlock()
	at := addr
	for i := vmaLower(addr); at < end; i++ {
		if i == len(vmas) || vmas[i].start > at {
			return lENOMEM
		}
		at = vmas[i].end
	}
	vmaSplit(addr)
	vmaSplit(end)
	for i := vmaLower(addr); i < len(vmas) && vmas[i].start < end; i++ {
		vmas[i].sealed = true
	}
	return 0
}

func doMprotect(t *gthread, addr, length uint64, prot int) int64 {
	if addr&pageMask != 0 || addr >= taskSize || length > taskSize-addr {
		return lEINVAL
	}
	end := addr + roundUp(length)
	mmMu.Lock()
	defer mmMu.Unlock()
	if rangeSealed(addr, end) {
		return lEPERM
	}
	if len(vmas) >= maxVMAs {
		return lENOMEM
	}
	vmaSplit(addr)
	vmaSplit(end)
	attrs := uint64(pteKept)
	if prot&(protRead|protWrite|protExec) != 0 {
		attrs = pteAttrs(prot)
	}
	for i := vmaLower(addr); i < len(vmas) && vmas[i].start < end; i++ {
		vmas[i].prot = prot
		pteRange(vmas[i].start, vmas[i].end, func(pte *uint64) {
			atomic.StoreUint64(pte, *pte&pteAddr|attrs)
		})
	}
	guestFlush(t)
	return 0
}

// doDontneed does MADV_DONTNEED: the next access gets a zero page (private
// memory) or the page of the file.
func doDontneed(t *gthread, addr, length uint64) int64 {
	if addr&pageMask != 0 {
		return lEINVAL
	}
	if addr >= taskSize || length > taskSize-addr {
		return lENOMEM
	}
	end := addr + roundUp(length)
	flush := false
	mmMu.Lock()
	defer mmMu.Unlock()
	// A sealed area that the program cannot write keeps its content.
	for i := vmaLower(addr); i < len(vmas) && vmas[i].start < end; i++ {
		if vmas[i].sealed && vmas[i].prot&protWrite == 0 {
			return lEPERM
		}
	}
	for i := vmaLower(addr); i < len(vmas) && vmas[i].start < end; i++ {
		v := &vmas[i]
		if pteClear(max(v.start, addr), min(v.end, end), v.file == nil && v.hm == nil) {
			flush = true
		}
	}
	if flush {
		guestFlush(t)
	} else {
		guestFlush(nil)
	}
	return 0
}

// Services for a platform in the program.

var upperNext uint64 = upperBase

// upperPTE returns the entry for va in the upper half: 3 levels, 36 bits.
func upperPTE(va uint64) *uint64 {
	t := tableAt(sysRoot)
	for shift := 30; shift > 12; shift -= 9 {
		mask := uint64(0x1ff)
		if shift == 30 {
			mask = 0x3f
		}
		e := &t[(va>>shift)&mask]
		if *e&1 == 0 {
			poolUsed--
			atomic.StoreUint64(e, pageAlloc()|pteValid)
		}
		t = tableAt(*e & pteAddr)
	}
	return &t[(va>>12)&0x1ff]
}

func doMapUpper(addr, length uint64, exec bool) int64 {
	if addr&pageMask != 0 || length == 0 || addr >= taskSize || length > upperEnd-upperBase {
		return lEINVAL
	}
	length = roundUp(length)
	// Make the pages.
	for o := uint64(0); o < length; o += pageSize {
		if _, ok := uptrIPA(addr+o, true); !ok {
			return lEFAULT
		}
	}
	mmMu.Lock()
	defer mmMu.Unlock()
	if length > upperEnd-upperNext {
		return lENOMEM
	}
	base := upperNext
	attrs := uint64(pteAF | pteSH | pteUXN | pteValid)
	if !exec {
		attrs |= ptePXN
	}
	for o := uint64(0); o < length; o += pageSize {
		pte := pteGet(addr+o, false)
		if pte == nil || *pte&1 == 0 {
			// A second thread removed the page.
			return lEFAULT
		}
		atomic.StoreUint64(upperPTE(base+o), *pte&pteAddr|attrs)
	}
	upperNext += length
	return int64(base)
}

func doTranslate(addr, n, out uint64) int64 {
	if addr&pageMask != 0 {
		return lEINVAL
	}
	for i := uint64(0); i < n; i++ {
		ipa, ok := uptrIPA(addr+i*pageSize, false)
		if !ok {
			return lEFAULT
		}
		var b [8]byte
		le.PutUint64(b[:], ipa)
		if !copyOut(out+i*8, b[:]) {
			return lEFAULT
		}
	}
	return 0
}

func doAllocContig(length uint64) int64 {
	if length == 0 || length > ramSize {
		return lENOMEM
	}
	length = roundUp(length)
	mmMu.Lock()
	defer mmMu.Unlock()
	addr := findRange(0, length)
	if addr == 0 || length > ramSize-poolNext {
		return lENOMEM
	}
	mapRegion(addr, addr+length, protRead|protWrite, nil, nil, 0)
	// Take the pages first: pteGet can take pages for page tables.
	base := poolNext
	poolNext += length
	poolUsed += length / pageSize
	for o := uint64(0); o < length; o += pageSize {
		atomic.StoreUint64(pteGet(addr+o, true), (base+o)|pteAttrs(protRead|protWrite))
	}
	return int64(addr)
}
