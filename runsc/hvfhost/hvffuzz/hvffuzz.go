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

// Binary hvffuzz makes Linux system calls with bad arguments. It runs in the
// place of the Sentry in the virtual machine of gvisor_hvf_host, and is a
// test of that program: a Sentry that an attacker controls can make these
// calls. The calls can stop this program. They must not cause an error in
// gvisor_hvf_host.
//
// Usage: hvffuzz SEED [MILLISECONDS [THREADS]]
package main

import (
	"math/rand"
	"os"
	"runtime"
	"strconv"
	"syscall"
	"time"
	"unsafe"
)

// sysnos are the system calls that gvisor_hvf_host does, without exit,
// exit_group and seccomp. The last three are calls of gvisor_hvf_host only.
var sysnos = []uintptr{
	17, 19, 20, 21, 22, 23, 24, 25, 29, 44, 46, 47, 48, 49, 56, 57, 59, 61,
	62, 63, 64, 65, 66, 67, 68, 69, 70, 73, 78, 79, 80, 82, 83, 90, 91, 96,
	98, 99, 101, 113, 114, 123, 124, 129, 131, 132, 134, 135, 139, 140, 141,
	157, 160, 163, 165, 166, 167, 169, 172, 173, 174, 175, 176, 177, 178,
	179, 198, 199, 200, 201, 202, 203, 204, 205, 206, 207, 208, 209, 210,
	211, 212, 214, 215, 216, 220, 221, 222, 226, 232, 233, 242, 243, 261,
	269, 278, 279, 283, 286, 287, 293, 439, 462,
	1000, 1001, 1002,
}

// endSysnos are the calls that stop this program or one of its threads most
// of the time: signals, signal handlers, new threads. They get few calls.
var endSysnos = []uintptr{96, 99, 129, 131, 132, 134, 135, 139, 220, 221}

// memSysnos are the calls that change or read the memory layout. They get
// more of the calls, because gvisor_hvf_host keeps the most state for them.
var memSysnos = []uintptr{214, 215, 216, 222, 226, 232, 233, 1000, 1001, 1002}

const (
	pageSize = 4096
	bufSize  = 16 * pageSize
	// arenaSize is the size of the memory that the calls of memSysnos use
	// most of the time, so that this program stays in operation.
	arenaSize = 64 << 20
)

// fuzzer makes the calls of one thread.
type fuzzer struct {
	rng   *rand.Rand
	buf   uintptr
	arena uintptr
	fds   []uintptr
}

// interesting are argument values at the limits of the types.
var interesting = []uint64{
	0, 1, 2, 3, 7, 8, 16, 64, 255, 256, 4095, 4096, 4097, 16384, 65536,
	1 << 20, 1 << 21, 1<<31 - 1, 1 << 31, 1<<32 - 1, 1 << 32, 1 << 34,
	1 << 36, 1 << 39, 1 << 47, 1 << 48, 1<<63 - 1, 1 << 63,
	^uint64(0), ^uint64(0) - 1, ^uint64(4095), 0xffffffff00000000, 0xffff000000000000,
}

// pointer returns an address: good, almost good, or bad.
func (f *fuzzer) pointer() uint64 {
	r := f.rng
	switch r.Intn(12) {
	case 0, 1, 2:
		return uint64(f.buf) + uint64(r.Intn(bufSize))&^7
	case 3:
		// The end of the buffer. The page after it has no access.
		return uint64(f.buf) + bufSize - uint64(r.Intn(64))
	case 4, 5:
		return uint64(f.arena) + uint64(r.Intn(arenaSize/pageSize))*pageSize
	case 6:
		return uint64(f.arena) + uint64(r.Intn(arenaSize))
	case 7:
		// The upper half of the address space.
		return 0xffff800000000000 | r.Uint64()&^0xfff
	case 8:
		// A possible guest-physical address.
		return uint64(r.Intn(1<<20)) << 12
	case 9:
		return r.Uint64()
	case 10:
		// The text of this program.
		return 0x10000 + uint64(r.Intn(1<<20))
	default:
		return 0
	}
}

// arg returns one argument.
func (f *fuzzer) arg() uint64 {
	r := f.rng
	switch r.Intn(10) {
	case 0, 1:
		return f.pointer()
	case 2, 3:
		return uint64(f.fds[r.Intn(len(f.fds))])
	case 4, 5:
		return interesting[r.Intn(len(interesting))]
	case 6:
		return uint64(r.Intn(64))
	case 7:
		return uint64(r.Intn(1 << 16))
	case 8:
		return uint64(1) << uint(r.Intn(64))
	default:
		return r.Uint64()
	}
}

// fillBuf writes structures into the buffer: paths, and words that are
// pointers, lengths and file descriptors. The calls read their iovec,
// msghdr, sockaddr, timespec and other structures from it.
func (f *fuzzer) fillBuf() {
	b := unsafe.Slice((*byte)(unsafe.Pointer(f.buf)), bufSize)
	r := f.rng
	words := unsafe.Slice((*uint64)(unsafe.Pointer(f.buf)), bufSize/8)
	for i := 0; i < 96; i++ {
		words[r.Intn(len(words))] = f.arg()
	}
	// A structure of pointer and length pairs at a random place, as an
	// iovec array has.
	at := r.Intn(len(words) - 64)
	for i := 0; i < 32; i++ {
		words[at+2*i] = f.pointer()
		words[at+2*i+1] = interesting[r.Intn(len(interesting))]
	}
	paths := []string{"/", ".", "..", "", "/dev/null", "/dev/zero", "/proc/self/auxv", "/proc/cpuinfo", "/tmp", "/etc/passwd", "x", "/nonexistent/a/b"}
	p := paths[r.Intn(len(paths))]
	copy(b[r.Intn(bufSize-64):], p+"\x00")
	if r.Intn(8) == 0 {
		// A path with no end in the buffer.
		for i := bufSize - 8192; i < bufSize; i++ {
			b[i] = 'a'
		}
	}
}

// run makes calls until the end of the time.
func (f *fuzzer) run(end time.Time) {
	r := f.rng
	for i := 0; time.Now().Before(end); i++ {
		if i%4 == 0 {
			f.fillBuf()
		}
		nr := sysnos[r.Intn(len(sysnos))]
		if r.Intn(3) == 0 {
			nr = memSysnos[r.Intn(len(memSysnos))]
		}
		if isIn(endSysnos, nr) && r.Intn(50) != 0 {
			continue
		}
		if r.Intn(200) == 0 {
			nr = uintptr(r.Intn(2048))
			if nr == syscall.SYS_EXIT || nr == syscall.SYS_EXIT_GROUP || nr == 277 {
				continue
			}
		}
		var a [6]uintptr
		for j := range a {
			a[j] = uintptr(f.arg())
		}
		if isIn(memSysnos, nr) && r.Intn(100) != 0 {
			// Most of the time, a call that changes memory changes the
			// arena only, so that this program stays in operation.
			a[0] = f.arena + uintptr(r.Intn(arenaSize/pageSize))*pageSize
			a[1] = uintptr(r.Intn(1024)) * pageSize
			if r.Intn(4) == 0 {
				a[0] += uintptr(r.Intn(pageSize))
				a[1] += uintptr(r.Intn(pageSize))
			}
		}
		ret, _, errno := syscall.Syscall6(nr, a[0], a[1], a[2], a[3], a[4], a[5])
		if errno == 0 && int64(ret) >= 0 && int64(ret) < 1<<20 && r.Intn(4) == 0 {
			// The result can be a new file descriptor.
			f.fds[r.Intn(len(f.fds))] = ret
		}
	}
}

// isIn returns true if nr is in list.
func isIn(list []uintptr, nr uintptr) bool {
	for _, m := range list {
		if m == nr {
			return true
		}
	}
	return false
}

func must(what string, errno syscall.Errno) {
	if errno != 0 {
		println("hvffuzz:", what, "failed:", int(errno))
		os.Exit(1)
	}
}

func main() {
	if len(os.Args) < 2 {
		println("usage: hvffuzz SEED [MILLISECONDS [THREADS]]")
		os.Exit(1)
	}
	seed, _ := strconv.ParseInt(os.Args[1], 10, 64)
	ms, threads := 2000, 4
	if len(os.Args) > 2 {
		ms, _ = strconv.Atoi(os.Args[2])
	}
	if len(os.Args) > 3 {
		threads, _ = strconv.Atoi(os.Args[3])
	}

	const (
		protNone  = 0
		protRW    = 3
		mapAnon   = 0x22 // MAP_PRIVATE | MAP_ANONYMOUS
		mapFixed  = 0x10
		oNonblock = 0x800
	)
	// The arena, shared by all threads.
	arena, _, errno := syscall.Syscall6(syscall.SYS_MMAP, 0, arenaSize, protRW, mapAnon, ^uintptr(0), 0)
	must("mmap of the arena", errno)

	// File descriptors of each kind that gvisor_hvf_host has.
	fds := []uintptr{0, 1, 2, ^uintptr(0), ^uintptr(99) /* AT_FDCWD */, 1 << 20}
	// The files of the host that the parent process gives: gvisor_hvf_host
	// lets this program open no file of the host by path.
	for fd := uintptr(3); fd < 64; fd++ {
		var st syscall.Stat_t
		if _, _, errno := syscall.Syscall(syscall.SYS_FSTAT, fd, uintptr(unsafe.Pointer(&st)), 0); errno == 0 {
			fds = append(fds, fd)
		}
	}
	var pair [2]int32
	_, _, errno = syscall.Syscall(syscall.SYS_PIPE2, uintptr(unsafe.Pointer(&pair)), oNonblock, 0)
	must("pipe2", errno)
	fds = append(fds, uintptr(pair[0]), uintptr(pair[1]))
	for _, typ := range []uintptr{syscall.SOCK_STREAM, syscall.SOCK_DGRAM, syscall.SOCK_SEQPACKET} {
		if _, _, errno = syscall.Syscall6(syscall.SYS_SOCKETPAIR, syscall.AF_UNIX, typ|oNonblock, 0, uintptr(unsafe.Pointer(&pair)), 0, 0); errno == 0 {
			fds = append(fds, uintptr(pair[0]), uintptr(pair[1]))
		}
	}
	name := []byte("fuzz\x00")
	for i := 0; i < 2; i++ {
		if fd, _, errno := syscall.Syscall(279 /* memfd_create */, uintptr(unsafe.Pointer(&name[0])), 0, 0); errno == 0 {
			syscall.Syscall(syscall.SYS_FTRUNCATE, fd, 1<<20, 0)
			fds = append(fds, fd)
		}
	}
	if fd, _, errno := syscall.Syscall(syscall.SYS_EVENTFD2, 0, oNonblock, 0); errno == 0 {
		fds = append(fds, fd)
	}
	if fd, _, errno := syscall.Syscall(syscall.SYS_EPOLL_CREATE1, 0, 0, 0); errno == 0 {
		fds = append(fds, fd)
	}
	for _, path := range []string{"/dev/null\x00", "/\x00", "/proc/cpuinfo\x00"} {
		p := []byte(path)
		if fd, _, errno := syscall.Syscall6(syscall.SYS_OPENAT, ^uintptr(99), uintptr(unsafe.Pointer(&p[0])), 0, 0, 0, 0); errno == 0 {
			fds = append(fds, fd)
		}
	}

	end := time.Now().Add(time.Duration(ms) * time.Millisecond)
	for i := 0; i < threads; i++ {
		// The buffer of the thread, with a page of no access after it.
		buf, _, errno := syscall.Syscall6(syscall.SYS_MMAP, 0, bufSize+pageSize, protRW, mapAnon, ^uintptr(0), 0)
		must("mmap of a buffer", errno)
		_, _, errno = syscall.Syscall6(syscall.SYS_MMAP, buf+bufSize, pageSize, protNone, mapAnon|mapFixed, ^uintptr(0), 0)
		must("mmap of a guard page", errno)
		f := &fuzzer{
			rng:   rand.New(rand.NewSource(seed*1000 + int64(i))),
			buf:   buf,
			arena: arena,
			fds:   append([]uintptr(nil), fds...),
		}
		go func() {
			runtime.LockOSThread()
			f.run(end)
		}()
	}
	// A call of a thread can block with no end, so the program does not
	// wait for the threads.
	time.Sleep(time.Duration(ms+200) * time.Millisecond)
	os.Exit(0)
}
