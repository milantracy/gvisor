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
	"encoding/binary"
	"fmt"
	"os"
	"sync/atomic"

	"golang.org/x/sys/unix"
	"gvisor.dev/gvisor/pkg/sync"
)

var le = binary.LittleEndian

// File descriptors of the program.

type fdKind int

const (
	// fdHost is a file, pipe or socket of the host.
	fdHost fdKind = iota + 1
	// fdEvent is an eventfd, made from a counter and a host pipe that has
	// a byte while the counter is not zero.
	fdEvent
	// fdEpoll is an epoll instance, made from a host kqueue.
	fdEpoll
	// fdMemfd is a memory file.
	fdMemfd
)

type evobj struct {
	mu     sync.Mutex
	count  uint64
	rd, wr int
}

// file is an open file description. File descriptors that dup made have
// one file. The host file is closed when the last reference goes away, so
// a system call that uses the file while a second thread closes the file
// descriptor does not use a host file descriptor that has a new meaning.
type file struct {
	kind fdKind
	// host is the host file descriptor (fdHost) or the kqueue (fdEpoll).
	host int
	mem  *memfile
	ev   *evobj

	refs     atomic.Int64
	nonblock atomic.Bool
	// regular is 0: not known. 1: a regular host file. -1: not one.
	regular atomic.Int32

	// ready is true for a host file that a kqueue does not take. epoll
	// reports such a file as always ready. readyKqs are the kqueues that
	// have user events for the file.
	ready    atomic.Bool
	readyMu  sync.Mutex
	readyKqs []int

	// posMu guards pos, the position in a memory file.
	posMu sync.Mutex
	pos   uint64
}

const maxFDs = 65536

var (
	fdMu sync.RWMutex
	fds  [maxFDs]*file
)

func newFile(kind fdKind, host int) *file {
	f := &file{kind: kind, host: host}
	f.refs.Store(1)
	return f
}

// fdInstall gives f the lowest free file descriptor that is not less than
// min, and returns it. It takes the reference of the caller. If no file
// descriptor is free, it drops the reference and returns an error.
func fdInstall(f *file, min int) int64 {
	if min < 0 || min >= maxFDs {
		f.put()
		return lEINVAL
	}
	fdMu.Lock()
	for i := min; i < maxFDs; i++ {
		if fds[i] == nil {
			fds[i] = f
			fdMu.Unlock()
			return int64(i)
		}
	}
	fdMu.Unlock()
	f.put()
	return lEMFILE
}

// fdGet returns the file of fd with a new reference, or nil.
func fdGet(fd int) *file {
	if fd < 0 || fd >= maxFDs {
		return nil
	}
	fdMu.RLock()
	f := fds[fd]
	if f != nil {
		f.refs.Add(1)
	}
	fdMu.RUnlock()
	return f
}

// fdGetHost returns the file of fd with a new reference if it is a host
// file, or nil.
func fdGetHost(fd int) *file {
	f := fdGet(fd)
	if f != nil && f.kind != fdHost {
		f.put()
		return nil
	}
	return f
}

// fdClose removes fd from the table.
func fdClose(fd int) int64 {
	if fd < 0 || fd >= maxFDs {
		return lEBADF
	}
	fdMu.Lock()
	f := fds[fd]
	fds[fd] = nil
	fdMu.Unlock()
	if f == nil {
		return lEBADF
	}
	f.put()
	return 0
}

// put drops a reference.
func (f *file) put() {
	if f.refs.Add(-1) != 0 {
		return
	}
	switch f.kind {
	case fdHost:
		f.readyForget()
		// The standard files of this process stay open: this process
		// writes its messages to them.
		if f.host > 2 {
			unix.Close(f.host)
		}
	case fdEpoll:
		unix.Close(f.host)
	case fdEvent:
		unix.Close(f.ev.rd)
		unix.Close(f.ev.wr)
	}
}

// pollable returns the host file that is ready when the file is ready, or
// -1.
func (f *file) pollable() int {
	switch f.kind {
	case fdHost, fdEpoll:
		return f.host
	case fdEvent:
		return f.ev.rd
	}
	return -1
}

// isRegular returns false if f is known to be a pipe, a socket or a
// character device of the host. A file of the host with a type that is not
// known gets the treatment of a regular file.
func (f *file) isRegular() bool {
	r := f.regular.Load()
	if r == 0 {
		var st unix.Stat_t
		if unix.Fstat(f.host, &st) != nil {
			return true
		}
		r = 1
		switch st.Mode & unix.S_IFMT {
		case unix.S_IFIFO, unix.S_IFSOCK, unix.S_IFCHR:
			r = -1
		}
		f.regular.Store(r)
	}
	return r > 0
}

// dirFD returns the host directory for the dirfd argument of a system
// call, and the file that the caller must put, or nil.
func dirFD(fd int) (int, *file) {
	const lAtFdcwd = -100
	if fd == lAtFdcwd {
		return unix.AT_FDCWD, nil
	}
	f := fdGetHost(fd)
	if f == nil {
		return -1, nil
	}
	return f.host, f
}

// openFlags returns the host flags for Linux arm64 open flags.
func openFlags(l uint64) int {
	h := int(l & 3)
	for _, p := range [...]struct {
		l uint64
		h int
	}{
		{0100, unix.O_CREAT}, {0200, unix.O_EXCL}, {0400, unix.O_NOCTTY}, {01000, unix.O_TRUNC},
		{02000, unix.O_APPEND}, {04000, unix.O_NONBLOCK}, {040000, unix.O_DIRECTORY}, {0100000, unix.O_NOFOLLOW},
	} {
		if l&p.l != 0 {
			h |= p.h
		}
	}
	return h | unix.O_CLOEXEC
}

// statSize is the size of struct stat of Linux on arm64.
const statSize = 128

// statToLinux writes st as struct stat of Linux on arm64.
func statToLinux(st *unix.Stat_t, l *[statSize]byte) {
	*l = [statSize]byte{}
	le.PutUint64(l[0:], uint64(int64(st.Dev)))
	le.PutUint64(l[8:], st.Ino)
	le.PutUint32(l[16:], uint32(st.Mode))
	le.PutUint32(l[20:], uint32(st.Nlink))
	le.PutUint32(l[24:], st.Uid)
	le.PutUint32(l[28:], st.Gid)
	le.PutUint64(l[32:], uint64(int64(st.Rdev)))
	le.PutUint64(l[48:], uint64(st.Size))
	le.PutUint32(l[56:], uint32(st.Blksize))
	le.PutUint64(l[64:], uint64(st.Blocks))
	le.PutUint64(l[72:], uint64(st.Atim.Sec))
	le.PutUint64(l[80:], uint64(st.Atim.Nsec))
	le.PutUint64(l[88:], uint64(st.Mtim.Sec))
	le.PutUint64(l[96:], uint64(st.Mtim.Nsec))
	le.PutUint64(l[104:], uint64(st.Ctim.Sec))
	le.PutUint64(l[112:], uint64(st.Ctim.Nsec))
}

// memfileIO reads or writes a memory file.
func memfileIO(f *memfile, va, n, off uint64, write bool) int64 {
	if !write {
		size := f.size.Load()
		if off >= size {
			return 0
		}
		n = min(n, size-off)
	}
	n = min(n, 1<<62)
	done := uint64(0)
	for done < n {
		at := off + done
		chunk := min(pageSize-at&pageMask, n-done)
		page := noPage
		mmMu.Lock()
		if at >= off {
			page = f.page(at/pageSize, true)
		}
		mmMu.Unlock()
		if page == noPage {
			if done == 0 {
				return lEFBIG
			}
			break
		}
		p := pageBytes(page + at&pageMask)[:chunk]
		ok := false
		if write {
			ok = copyIn(va+done, p)
		} else {
			ok = copyOut(va+done, p)
		}
		if !ok {
			if done != 0 {
				break
			}
			return lEFAULT
		}
		done += chunk
	}
	if write {
		for {
			size := f.size.Load()
			if off+done <= size || f.size.CompareAndSwap(size, off+done) {
				break
			}
		}
	}
	return int64(done)
}

const (
	pathLen    = 1024
	bounceSize = 1 << 20
)

// regularIO reads or writes the areas vec of the program, each an address
// and a length, on a regular host file. off < 0: at the file position.
//
// The data goes through a buffer of this process, and not directly to the
// memory of the program. That memory can be a mapping of the same file.
// XNU does not return from a write to a file if a page of the source is a
// shared mapping of a page that the write changes, and the process then
// cannot end.
func (t *gthread) regularIO(host int, vec [][2]uint64, off int64, wr bool) int64 {
	if t.bounce == nil {
		t.bounce = make([]byte, bounceSize)
	}
	bounce := t.bounce
	total := int64(0)
	i := 0
	pos := uint64(0) // In vec[i].
	for {
		fill := 0
		fault := false
		if wr {
			for fill < bounceSize && i < len(vec) {
				take := int(min(vec[i][1]-pos, uint64(bounceSize-fill)))
				if take == 0 {
					i++
					pos = 0
					continue
				}
				if !copyIn(vec[i][0]+pos, bounce[fill:fill+take]) {
					fault = true
					break
				}
				fill += take
				pos += uint64(take)
			}
		} else {
			for j := i; j < len(vec) && fill < bounceSize; j++ {
				left := vec[j][1]
				if j == i {
					left -= pos
				}
				fill += int(min(left, uint64(bounceSize-fill)))
			}
		}
		if fill == 0 {
			if total == 0 && fault {
				return lEFAULT
			}
			return total
		}
		hostfileMu.RLock()
		var r int64
		switch {
		case off < 0 && wr:
			r = hostWrite(host, bounce[:fill])
		case off < 0:
			r = hostRead(host, bounce[:fill])
		case wr:
			r = hostPwrite(host, bounce[:fill], off+total)
		default:
			r = hostPread(host, bounce[:fill], off+total)
		}
		hostfileMu.RUnlock()
		if r < 0 {
			if total > 0 {
				return total
			}
			return r
		}
		if !wr {
			done := 0
			for left := int(r); left > 0; {
				take := int(min(vec[i][1]-pos, uint64(left)))
				if take == 0 {
					i++
					pos = 0
					continue
				}
				if !copyOut(vec[i][0]+pos, bounce[done:done+take]) {
					if total > 0 {
						return total
					}
					return lEFAULT
				}
				pos += uint64(take)
				done += take
				left -= take
			}
		}
		total += r
		if int(r) < fill || fault {
			return total
		}
	}
}

// hostIO reads or writes [va, va+n) on a host file that is not a regular
// file. off < 0: at the file position.
func (t *gthread) hostIO(host int, va, n uint64, off int64, write, now bool) int64 {
	if n == 0 {
		return 0
	}
	// A write to the file reads the memory of the program.
	iov, ok := t.uiov(va, n, !write)
	if !ok {
		return lEFAULT
	}
	return hostVec(host, iov, off, write, now)
}

// doRW does read, write, pread64 and pwrite64.
func (t *gthread) doRW(f *file, va, n uint64, at bool, off uint64, write bool) int64 {
	switch f.kind {
	case fdHost:
		hoff := int64(-1)
		if at {
			if int64(off) < 0 {
				return lEINVAL
			}
			hoff = int64(off)
		}
		if f.isRegular() {
			t.vec[0] = [2]uint64{va, n}
			return t.regularIO(f.host, t.vec[:1], hoff, write)
		}
		return t.hostIO(f.host, va, n, hoff, write, f.nonblock.Load())
	case fdEvent:
		return eventIO(f, va, write)
	case fdMemfd:
		if at {
			return memfileIO(f.mem, va, n, off, write)
		}
		f.posMu.Lock()
		defer f.posMu.Unlock()
		r := memfileIO(f.mem, va, n, f.pos, write)
		if r > 0 {
			f.pos += uint64(r)
		}
		return r
	default:
		return lEINVAL
	}
}

// Files that the program does not open on the host: files of Linux that
// the host does not have, and the time zone of the host. The program gets a
// memory file with the content.
var linuxFiles = map[string][]byte{
	"/proc/sys/vm/mmap_min_addr": []byte("65536\n"),
}

// hwcaps has the HWCAP bits of Linux and the sysctl of the host for each
// feature. The program runs on the CPU of the host.
var hwcaps = [...]struct {
	bit    uint
	sysctl string
}{
	{0, "hw.optional.floatingpoint"}, {1, "hw.optional.arm.AdvSIMD"}, {3, "hw.optional.arm.FEAT_AES"},
	{4, "hw.optional.arm.FEAT_PMULL"}, {5, "hw.optional.arm.FEAT_SHA1"}, {6, "hw.optional.arm.FEAT_SHA256"},
	{7, "hw.optional.arm.FEAT_CRC32"}, {8, "hw.optional.arm.FEAT_LSE"}, {9, "hw.optional.arm.FEAT_FP16"},
	{10, "hw.optional.arm.FEAT_FP16"}, {12, "hw.optional.arm.FEAT_RDM"}, {13, "hw.optional.arm.FEAT_JSCVT"},
	{14, "hw.optional.arm.FEAT_FCMA"}, {15, "hw.optional.arm.FEAT_LRCPC"}, {16, "hw.optional.arm.FEAT_DPB"},
	{17, "hw.optional.arm.FEAT_SHA3"}, {20, "hw.optional.arm.FEAT_DotProd"}, {21, "hw.optional.arm.FEAT_SHA512"},
	{23, "hw.optional.arm.FEAT_FHM"}, {24, "hw.optional.arm.FEAT_DIT"}, {25, "hw.optional.arm.FEAT_LSE2"},
	{26, "hw.optional.arm.FEAT_LRCPC2"}, {27, "hw.optional.arm.FEAT_FlagM"},
}

func hostHwcap() uint64 {
	var hwcap uint64
	for _, h := range hwcaps {
		if v, err := unix.SysctlUint32(h.sysctl); err == nil && v != 0 {
			hwcap |= 1 << h.bit
		}
	}
	return hwcap
}

// localtime is the file of the time zone of the host. The Go runtime of the
// program reads it.
const localtime = "/etc/localtime"

// linuxFilesInit makes /proc/self/auxv and /proc/cpuinfo, and reads the
// time zone of the host.
func linuxFilesInit(auxv []byte) {
	linuxFiles["/proc/self/auxv"] = auxv
	if zone, err := os.ReadFile(localtime); err == nil {
		linuxFiles[localtime] = zone
	}
	tb, _ := unix.SysctlUint64("hw.tbfrequency")
	// Linux shows two times the frequency of the timer as BogoMIPS. 0x61
	// is Apple.
	linuxFiles["/proc/cpuinfo"] = fmt.Appendf(nil, "processor\t: 0\nBogoMIPS\t: %.2f\nCPU implementer\t: 0x61\n"+
		"CPU architecture: 8\nCPU variant\t: 0x0\nCPU part\t: 0x000\nCPU revision\t: 0\n", float64(2*tb)/1e6)
}

// linuxOnly returns true if the host must not see the path.
func linuxOnly(path string) bool {
	return path == "/proc" || path == "/sys" || (len(path) >= 6 && path[:6] == "/proc/") || (len(path) >= 5 && path[:5] == "/sys/")
}

func doOpen(a *[6]uint64) int64 {
	path, ok := stringIn(a[1], pathLen)
	if !ok {
		return lEFAULT
	}
	tracef("    open %s\n", path)
	if content, ok := linuxFiles[path]; ok {
		mf := &memfile{}
		mmMu.Lock()
		for o := 0; o < len(content); o += pageSize {
			copy(pageBytes(mf.page(uint64(o/pageSize), true)), content[o:])
		}
		mmMu.Unlock()
		mf.size.Store(uint64(len(content)))
		f := newFile(fdMemfd, -1)
		f.mem = mf
		return fdInstall(f, 0)
	}
	// The host is not Linux: it has no /proc and no /sys.
	if linuxOnly(path) {
		return lENOENT
	}
	dir, df := dirFD(int(int32(a[0])))
	if df != nil {
		defer df.put()
	}
	host, err := unix.Openat(dir, path, openFlags(a[2]), uint32(a[3]))
	if err != nil {
		return errOf(err)
	}
	return fdInstall(newFile(fdHost, host), 0)
}

func doFstat(fd int, out uint64) int64 {
	f := fdGet(fd)
	if f == nil {
		return lEBADF
	}
	defer f.put()
	var st unix.Stat_t
	if f.kind == fdHost {
		if err := unix.Fstat(f.host, &st); err != nil {
			return errOf(err)
		}
	} else {
		st.Mode = unix.S_IFREG | 0600
		st.Blksize = pageSize
		if f.kind == fdMemfd {
			st.Size = int64(f.mem.size.Load())
		}
	}
	var l [statSize]byte
	statToLinux(&st, &l)
	if !copyOut(out, l[:]) {
		return lEFAULT
	}
	return 0
}

func doFstatat(a *[6]uint64) int64 {
	const (
		lAtEmptyPath       = 0x1000
		lAtSymlinkNofollow = 0x100
	)
	path, ok := stringIn(a[1], pathLen)
	if !ok {
		return lEFAULT
	}
	if path == "" && a[3]&lAtEmptyPath != 0 {
		return doFstat(int(int32(a[0])), a[2])
	}
	tracef("    stat %s\n", path)
	if linuxOnly(path) {
		return lENOENT
	}
	dir, df := dirFD(int(int32(a[0])))
	if df != nil {
		defer df.put()
	}
	flags := 0
	if a[3]&lAtSymlinkNofollow != 0 {
		flags = unix.AT_SYMLINK_NOFOLLOW
	}
	var st unix.Stat_t
	if err := unix.Fstatat(dir, path, &st, flags); err != nil {
		return errOf(err)
	}
	var l [statSize]byte
	statToLinux(&st, &l)
	if !copyOut(a[2], l[:]) {
		return lEFAULT
	}
	return 0
}
