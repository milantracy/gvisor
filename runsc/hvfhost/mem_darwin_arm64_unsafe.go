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
	"unsafe"

	"golang.org/x/sys/unix"
	"gvisor.dev/gvisor/pkg/hvf"
)

// ram has the host memory of all guest-physical addresses: the RAM in
// [0, ramSize), then the window for host files in [ramSize, windowEnd). The
// host address of the guest-physical address x is &ram[x].
var ram []byte

// windowEnd is len(ram).
var windowEnd uint64

// ramInit reserves the addresses of ram and makes the RAM.
func ramInit(size uint64) error {
	p, err := unix.MmapPtr(-1, 0, nil, uintptr(size), unix.PROT_NONE, unix.MAP_ANON|unix.MAP_PRIVATE)
	if err != nil {
		return err
	}
	ram = unsafe.Slice((*byte)(p), size)
	windowEnd = size
	return unix.Mprotect(ram[:ramSize], unix.PROT_READ|unix.PROT_WRITE)
}

// inRAM returns true if the host address addr is in ram.
func inRAM(addr uintptr) bool {
	base := uintptr(unsafe.Pointer(unsafe.SliceData(ram)))
	return addr >= base && addr-base < uintptr(len(ram))
}

// vmMap puts ram[ipa:ipa+size] in the guest-physical address space.
func vmMap(ipa, size uint64, flags hvf.MemoryFlags) error {
	_ = ram[ipa : ipa+size]
	return hvf.Map(uintptr(unsafe.Pointer(&ram[ipa])), ipa, size, flags)
}

// mapFixed replaces ram[ipa:ipa+span], which is in the window for host
// files, with a new mapping.
func mapFixed(ipa, span uint64, prot, flags, fd int, off int64) error {
	if ipa < ramSize || span == 0 || span > windowEnd || ipa > windowEnd-span {
		die("a mapping of a host file is not in the window")
	}
	_, err := unix.MmapPtr(fd, off, unsafe.Pointer(&ram[ipa]), uintptr(span), prot, flags|unix.MAP_FIXED)
	return err
}

// tableAt returns the page table at guest-physical address ipa. The
// program can write its page tables, so ipa is not trusted.
func tableAt(ipa uint64) *[512]uint64 {
	if ipa > ramSize-pageSize || ipa&pageMask != 0 {
		die("a page table is not in the guest RAM")
	}
	ramReuse(ipa)
	return (*[512]uint64)(unsafe.Pointer(&ram[ipa]))
}

// word32 returns the 32-bit word at guest-physical address ipa, which is
// a multiple of 4.
func word32(ipa uint64) *uint32 {
	_ = ram[ipa+3]
	return (*uint32)(unsafe.Pointer(&ram[ipa]))
}

// hostIovec returns the I/O vector of the host for p, which is in ram.
func hostIovec(p []byte) iovec {
	return iovec{base: uintptr(unsafe.Pointer(&p[0])), len: uint64(len(p))}
}

// iovecAdjacent returns true if p starts at the end of v.
func iovecAdjacent(v iovec, p []byte) bool {
	return v.base+uintptr(v.len) == uintptr(unsafe.Pointer(&p[0]))
}

// frameWords is the size of sigframe in 64-bit words.
const frameWords = 586

// frameBytes returns the first n bytes of f.
func frameBytes(f *[frameWords]uint64, n int) []byte {
	return unsafe.Slice((*byte)(unsafe.Pointer(f)), frameWords*8)[:n]
}

// frameVreg returns the 16 bytes of f at byte offset off.
func frameVreg(f *[frameWords]uint64, off int) *[16]byte {
	return (*[16]byte)(unsafe.Pointer(&f[off/8]))
}
