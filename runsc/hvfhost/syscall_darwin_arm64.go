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
	"crypto/rand"
	"os"
	"sync/atomic"
	"time"

	"golang.org/x/sys/unix"
	"gvisor.dev/gvisor/pkg/hvf"
)

var parentWatchStarted atomic.Bool

// parentWatch stops this process when the parent process with the given ID
// ends.
func parentWatch(parent int) {
	kq, err := unix.Kqueue()
	if err != nil {
		os.Exit(137)
	}
	ke := [1]hostKevent{{ident: uint64(parent), filter: evfiltProc, flags: unix.EV_ADD | unix.EV_ONESHOT, fflags: unix.NOTE_EXIT}}
	if n, _ := hostKeventCall(kq, ke[:], nil, nil); n < 0 || os.Getppid() != parent {
		os.Exit(137)
	}
	for {
		if n, _ := hostKeventCall(kq, nil, ke[:], nil); n == 1 {
			os.Exit(137)
		}
	}
}

func boolErr(ok bool) int64 {
	if ok {
		return 0
	}
	return lEFAULT
}

// doVec does readv, writev, preadv, pwritev, preadv2 and pwritev2.
func (t *gthread) doVec(nr uint64, a *[6]uint64) int64 {
	wr := nr == sysWritev || nr == sysPwritev || nr == sysPwritev2
	// An offset of -1 in preadv2 and pwritev2: the file position.
	at := nr != sysWritev && nr != sysReadv && int64(a[3]) != -1
	off := int64(-1)
	if at {
		if int64(a[3]) < 0 {
			return lEINVAL
		}
		off = int64(a[3])
	}
	f := fdGet(int(int32(a[0])))
	if f == nil {
		return lEBADF
	}
	defer f.put()
	if f.kind == fdHost && f.isRegular() {
		n := min(a[2], maxIOV)
		vec := t.vec[:n]
		for i := range vec {
			var b [16]byte
			if !copyIn(a[1]+uint64(i)*16, b[:]) {
				return lEFAULT
			}
			vec[i] = [2]uint64{le.Uint64(b[:]), le.Uint64(b[8:])}
		}
		return t.regularIO(f.host, vec, off, wr)
	}
	if f.kind == fdHost {
		// One call of the host: a socket gives one message for all
		// vectors.
		iov, ok := t.uiovs(a[1], a[2], !wr)
		if !ok {
			return lEFAULT
		}
		if len(iov) == 0 {
			return 0
		}
		return hostVec(f.host, iov, off, wr, f.nonblock.Load())
	}
	total := int64(0)
	for i := uint64(0); i < a[2]; i++ {
		var b [16]byte
		if !copyIn(a[1]+i*16, b[:]) {
			if total != 0 {
				return total
			}
			return lEFAULT
		}
		n := le.Uint64(b[8:])
		r := t.doRW(f, le.Uint64(b[:]), n, at, uint64(off)+uint64(total), wr)
		if r < 0 {
			if total != 0 {
				return total
			}
			return r
		}
		total += r
		if uint64(r) < n {
			break
		}
	}
	return total
}

// doFallocate does fallocate.
func doFallocate(fd int, mode, off, length uint64) int64 {
	const punchHole = 2
	f := fdGet(fd)
	if f == nil {
		return lEBADF
	}
	defer f.put()
	if off+length < off || int64(off+length) < 0 {
		return lEINVAL
	}
	switch f.kind {
	case fdHost:
		if mode&punchHole != 0 {
			// The range has full blocks of the file system (4 KiB on
			// APFS).
			hostfileMu.RLock()
			defer hostfileMu.RUnlock()
			return min(hostPunchHole(f.host, int64(off), int64(length)), 0)
		}
		if mode != 0 {
			return lEOPNOTSUPP
		}
		// Mode 0: the file has the range. The file is sparse on the host.
		var st unix.Stat_t
		if err := unix.Fstat(f.host, &st); err != nil {
			return errOf(err)
		}
		if int64(off+length) > st.Size {
			return errOf(unix.Ftruncate(f.host, int64(off+length)))
		}
		return 0
	case fdMemfd:
	default:
		return lEBADF
	}
	mf := f.mem
	if mode&punchHole == 0 {
		for {
			size := mf.size.Load()
			if off+length <= size || mf.size.CompareAndSwap(size, off+length) {
				return 0
			}
		}
	}
	// The pages stay in the file, with zero content. If the range is
	// large, a host page whose guest pages are all in the range, or free,
	// goes back to the host. The Sentry uses the pages of a small range
	// again soon, and the cost to take a host page back is more than the
	// cost to make its content zero.
	const releaseMin = 1 << 20
	release := !releaseOff.Load() && length >= releaseMin
	mmMu.Lock()
	defer mmMu.Unlock()
	first := min(roundUp(off)/pageSize, uint64(len(mf.pages)))
	last := min((off+length)/pageSize, uint64(len(mf.pages)))
	if first >= last {
		return 0
	}
	pages := mf.pages[first:last]
	for _, pn := range pages {
		if pn != 0 {
			pageFlags[pn] |= pgPunch
		}
	}
	run, runEnd := uint64(0), uint64(0)
	for _, pn := range pages {
		if pn == 0 {
			continue
		}
		page := uint64(pn) * pageSize
		h := page &^ hpageMask
		switch {
		case !release || !hpageAll(h, pgPunch|pgFree):
			clear(pageBytes(page))
		case h == runEnd:
			runEnd += hpageSize
		case h < run || h >= runEnd:
			if runEnd > run {
				ramRelease(run, runEnd)
			}
			run, runEnd = h, h+hpageSize
		}
	}
	if runEnd > run {
		ramRelease(run, runEnd)
	}
	for _, pn := range pages {
		if pn != 0 {
			pageFlags[pn] &^= pgPunch
		}
	}
	return 0
}

// sysRW does read, write, pread64 and pwrite64.
func (t *gthread) sysRW(nr uint64, a *[6]uint64) int64 {
	f := fdGet(int(int32(a[0])))
	if f == nil {
		return lEBADF
	}
	r := t.doRW(f, a[1], a[2], nr == sysPread64 || nr == sysPwrite64, a[3], nr == sysWrite || nr == sysPwrite64)
	f.put()
	return r
}

// doSyscall does system call nr of thread t. It returns the result for X0.
func (t *gthread) doSyscall(nr uint64, a *[6]uint64) int64 {
	switch nr {
	case sysRead, sysWrite, sysPread64, sysPwrite64:
		return t.sysRW(nr, a)
	case sysWritev, sysReadv, sysPwritev, sysPreadv, sysPwritev2, sysPreadv2:
		return t.doVec(nr, a)
	case sysFstatfs:
		// struct statfs of Linux: 15 fields of 8 bytes. The type is that
		// of a tmpfs for a memory file, and that of ext4 for a host file.
		f := fdGet(int(int32(a[0])))
		if f == nil {
			return lEBADF
		}
		defer f.put()
		var out [15 * 8]byte
		typ := uint64(0xef53)
		if f.kind == fdMemfd {
			typ = 0x01021994
		}
		le.PutUint64(out[0:], typ)
		le.PutUint64(out[8:], pageSize)
		le.PutUint64(out[64:], 255)
		le.PutUint64(out[72:], pageSize)
		var sf unix.Statfs_t
		if f.kind == fdHost && unix.Fstatfs(f.host, &sf) == nil {
			bs := uint64(sf.Bsize)
			le.PutUint64(out[16:], sf.Blocks*bs/pageSize)
			le.PutUint64(out[24:], sf.Bfree*bs/pageSize)
			le.PutUint64(out[32:], sf.Bavail*bs/pageSize)
			le.PutUint64(out[40:], sf.Files)
			le.PutUint64(out[48:], sf.Ffree)
		}
		return boolErr(copyOut(a[1], out[:]))
	case sysLseek:
		f := fdGet(int(int32(a[0])))
		if f == nil {
			return lEBADF
		}
		defer f.put()
		switch f.kind {
		case fdHost:
			r, err := unix.Seek(f.host, int64(a[1]), int(int32(a[2])))
			if err != nil {
				return errOf(err)
			}
			return r
		case fdMemfd:
			f.posMu.Lock()
			defer f.posMu.Unlock()
			pos := a[1]
			switch a[2] {
			case 0:
			case 1:
				pos += f.pos
			case 2:
				pos += f.mem.size.Load()
			default:
				return lEINVAL
			}
			if int64(pos) < 0 {
				return lEINVAL
			}
			f.pos = pos
			return int64(pos)
		}
		return lESPIPE
	case sysOpenat:
		return doOpen(a)
	case sysFstat:
		return doFstat(int(int32(a[0])), a[1])
	case sysNewfstatat:
		return doFstatat(a)
	case sysFaccessat, sysFaccessat2:
		path, ok := stringIn(a[1], pathLen)
		if !ok {
			return lEFAULT
		}
		tracef("    access %s\n", path)
		if linuxOnly(path) {
			return lENOENT
		}
		dir, df := dirFD(int(int32(a[0])))
		if df != nil {
			defer df.put()
		}
		return errOf(unix.Faccessat(dir, path, uint32(a[2]), 0))
	case sysReadlinkat:
		path, ok := stringIn(a[1], pathLen)
		if !ok {
			return lEFAULT
		}
		tracef("    readlink %s\n", path)
		if path == "/proc/self/exe" {
			exe := []byte("/runsc")
			n := min(uint64(len(exe)), a[3])
			if !copyOut(a[2], exe[:n]) {
				return lEFAULT
			}
			return int64(n)
		}
		return lENOENT
	case sysGetcwd:
		cwd := []byte("/\x00")
		if a[1] < uint64(len(cwd)) {
			return lERANGE
		}
		if !copyOut(a[0], cwd) {
			return lEFAULT
		}
		return int64(len(cwd))
	case sysClose:
		return fdClose(int(int32(a[0])))
	case sysDup:
		f := fdGet(int(int32(a[0])))
		if f == nil {
			return lEBADF
		}
		return fdInstall(f, 0)
	case sysDup3:
		if a[1] >= maxFDs || a[0] == a[1] {
			return lEINVAL
		}
		f := fdGet(int(int32(a[0])))
		if f == nil {
			return lEBADF
		}
		fdMu.Lock()
		old := fds[a[1]]
		fds[a[1]] = f
		fdMu.Unlock()
		if old != nil {
			old.put()
		}
		return int64(a[1])
	case sysFcntl:
		const (
			fDupfd        = 0
			fGetfl        = 3
			fSetfl        = 4
			fDupfdCloexec = 1030
		)
		f := fdGet(int(int32(a[0])))
		if f == nil {
			return lEBADF
		}
		switch a[1] {
		case fDupfd, fDupfdCloexec:
			if a[2] >= maxFDs {
				f.put()
				return lEINVAL
			}
			return fdInstall(f, int(a[2]))
		case fGetfl:
			defer f.put()
			if f.kind != fdHost {
				r := int64(2)
				if f.nonblock.Load() {
					r |= lONonblock
				}
				return r
			}
			h, err := unix.FcntlInt(uintptr(f.host), unix.F_GETFL, 0)
			if err != nil {
				return errOf(err)
			}
			r := int64(h & unix.O_ACCMODE)
			if h&unix.O_NONBLOCK != 0 {
				r |= lONonblock
			}
			if h&unix.O_APPEND != 0 {
				r |= 02000
			}
			return r
		case fSetfl:
			defer f.put()
			nonblock := a[2]&lONonblock != 0
			f.nonblock.Store(nonblock)
			if f.kind == fdHost {
				unix.SetNonblock(f.host, nonblock)
			}
			return 0
		}
		f.put()
		return 0
	case sysIoctl:
		return doIoctl(int(int32(a[0])), a[1], a[2])
	case sysPipe2:
		var p [2]int
		if err := unix.Pipe(p[:]); err != nil {
			return errOf(err)
		}
		var g [8]byte
		for i, h := range p {
			unix.CloseOnExec(h)
			le.PutUint32(g[i*4:], uint32(fdInstall(newFile(fdHost, h), 0)))
		}
		if !copyOut(a[0], g[:]) {
			for i := range p {
				if fd := int(int32(le.Uint32(g[i*4:]))); fd >= 0 {
					fdClose(fd)
				}
			}
			return lEFAULT
		}
		return 0
	case sysEpollCreate1:
		return doEpollCreate()
	case sysEventfd2:
		return doEventfd(a[0], a[1])
	case sysEpollCtl:
		return doEpollCtl(int(int32(a[0])), int(int32(a[1])), int(int32(a[2])), a[3])
	case sysEpollPwait:
		return t.doEpollWait(int(int32(a[0])), a[1], int(int32(a[2])), int64(int32(a[3])))
	case sysPpoll:
		return t.doPpoll(a[0], a[1], a[2])
	case sysSocket, sysSocketpair, sysBind, sysListen, sysAccept, sysConnect, sysGetsockname, sysGetpeername,
		sysSendto, sysRecvfrom, sysSetsockopt, sysGetsockopt, sysShutdown, sysSendmsg, sysRecvmsg, sysAccept4,
		sysRecvmmsg, sysSendmmsg:
		return t.doSocketCall(nr, a)
	case sysSeccomp:
		// A filter of Linux system calls has no function on this host.
		// This process has a Seatbelt profile in its place.
		return 0
	case sysMemfdCreate:
		f := newFile(fdMemfd, -1)
		f.mem = &memfile{}
		return fdInstall(f, 0)
	case sysFsync, sysFdatasync:
		f := fdGet(int(int32(a[0])))
		if f == nil {
			return lEBADF
		}
		defer f.put()
		switch f.kind {
		case fdMemfd:
			return 0
		case fdHost:
			return errOf(unix.Fsync(f.host))
		}
		return lEBADF
	case sysFtruncate:
		f := fdGet(int(int32(a[0])))
		if f == nil {
			return lEBADF
		}
		defer f.put()
		switch f.kind {
		case fdMemfd:
			f.mem.size.Store(a[1])
			return 0
		case fdHost:
			hostfileMu.RLock()
			defer hostfileMu.RUnlock()
			return errOf(unix.Ftruncate(f.host, int64(a[1])))
		}
		return lEBADF
	case sysFallocate:
		return doFallocate(int(int32(a[0])), a[1], a[2], a[3])
	case sysMmap:
		return doMmap(t, a[0], a[1], int(int32(a[2])), int(int32(a[3])), int(int32(a[4])), a[5])
	case sysMunmap:
		return doMunmap(t, a[0], a[1])
	case sysMprotect:
		return doMprotect(t, a[0], a[1], int(int32(a[2])))
	case sysMseal:
		return doMseal(a[0], a[1], a[2])
	case sysMadvise:
		const (
			dontneed = 4
			madvFree = 8
		)
		if a[2] == dontneed || a[2] == madvFree {
			return doDontneed(t, a[0], a[1])
		}
		return 0
	case sysBrk:
		return 0
	case sysRtSigaction:
		if a[0] < 1 || a[0] > 64 {
			return lEINVAL
		}
		var b [32]byte
		if a[1] != 0 && !copyIn(a[1], b[:]) {
			return lEFAULT
		}
		sigMu.Lock()
		old := sigactions[a[0]]
		if a[1] != 0 {
			sigactions[a[0]] = sigaction{le.Uint64(b[0:]), le.Uint64(b[8:]), le.Uint64(b[16:]), le.Uint64(b[24:])}
		}
		sigMu.Unlock()
		if a[2] != 0 {
			le.PutUint64(b[0:], old.handler)
			le.PutUint64(b[8:], old.flags)
			le.PutUint64(b[16:], old.restorer)
			le.PutUint64(b[24:], old.mask)
			return boolErr(copyOut(a[2], b[:]))
		}
		return 0
	case sysRtSigprocmask:
		old := t.mask.Load()
		var b [8]byte
		if a[1] != 0 {
			if !copyIn(a[1], b[:]) {
				return lEFAULT
			}
			set := le.Uint64(b[:])
			switch a[0] {
			case 0:
				t.mask.Store(old | set)
			case 1:
				t.mask.Store(old &^ set)
			default:
				t.mask.Store(set)
			}
		}
		if a[2] != 0 {
			le.PutUint64(b[:], old)
			return boolErr(copyOut(a[2], b[:]))
		}
		return 0
	case sysSigaltstack:
		// stack_t of Linux: sp 0, flags 8, size 16.
		var o, n [24]byte
		le.PutUint64(o[0:], t.altSP)
		flags := uint32(lSsDisable)
		if t.altSize != 0 {
			flags = t.altFlags
		}
		le.PutUint32(o[8:], flags)
		le.PutUint64(o[16:], t.altSize)
		if a[0] != 0 {
			if !copyIn(a[0], n[:]) {
				return lEFAULT
			}
			t.altSP = le.Uint64(n[0:])
			t.altFlags = le.Uint32(n[8:])
			t.altSize = le.Uint64(n[16:])
			if t.altFlags&lSsDisable != 0 {
				t.altSize = 0
			}
		}
		if a[1] != 0 {
			return boolErr(copyOut(a[1], o[:]))
		}
		return 0
	case sysKill, sysTgkill:
		tid, sig := t.tid, a[1]
		if nr == sysTgkill {
			tid, sig = a[1], a[2]
		}
		if sig > 64 {
			return lEINVAL
		}
		threadsMu.Lock()
		defer threadsMu.Unlock()
		if tid >= maxThreads || threads[tid] == nil {
			return lESRCH
		}
		if sig != 0 {
			postSignal(threads[tid], int(sig))
		}
		return 0
	case sysGetpid:
		return 1
	case sysGetppid, sysGetuid, sysGeteuid, sysGetgid, sysGetegid, sysSetsid, sysUmask, sysSetRobustList,
		sysSetpriority, sysGetpriority, sysChdir:
		return 0
	case sysGettid, sysSetTidAddress:
		return int64(t.tid)
	case sysSchedYield:
		schedYield()
		return 0
	case sysFutex:
		switch a[1] & 0x7f {
		case 0:
			return t.futexWait(a[0], uint32(a[2]), a[3])
		case 1:
			return futexWake(a[0], uint32(a[2]))
		}
		return lENOSYS
	case sysNanosleep:
		var b [16]byte
		if !copyIn(a[0], b[:]) {
			return lEFAULT
		}
		sec, nsec := le.Uint64(b[:]), le.Uint64(b[8:])
		if int64(sec) < 0 || nsec >= 1e9 {
			return lEINVAL
		}
		t.sleep(time.Duration(min(sec, 1<<32)*1e9 + nsec))
		return 0
	case sysClockGettime:
		// Linux clock IDs: 0 and 5 are the real time. The others count
		// from the start.
		id := int32(unix.CLOCK_MONOTONIC)
		if a[0] == 0 || a[0] == 5 {
			id = unix.CLOCK_REALTIME
		}
		var ts unix.Timespec
		unix.ClockGettime(id, &ts)
		var b [16]byte
		le.PutUint64(b[0:], uint64(ts.Sec))
		le.PutUint64(b[8:], uint64(ts.Nsec))
		return boolErr(copyOut(a[1], b[:]))
	case sysClockGetres:
		var b [16]byte
		le.PutUint64(b[8:], 1)
		return boolErr(a[1] == 0 || copyOut(a[1], b[:]))
	case sysGettimeofday:
		now := time.Now()
		var b [16]byte
		le.PutUint64(b[0:], uint64(now.Unix()))
		le.PutUint64(b[8:], uint64(now.Nanosecond()/1000))
		return boolErr(copyOut(a[0], b[:]))
	case sysSchedGetaffinity:
		// 4 CPUs.
		if a[1] < 8 {
			return lEINVAL
		}
		if !copyOut(a[2], []byte{0xf, 0, 0, 0, 0, 0, 0, 0}) {
			return lEFAULT
		}
		return 8
	case sysGetrandom:
		var buf [256]byte
		for done := uint64(0); done < a[1]; {
			n := min(a[1]-done, uint64(len(buf)))
			rand.Read(buf[:n])
			if !copyOut(a[0]+done, buf[:n]) {
				return lEFAULT
			}
			done += n
		}
		return int64(a[1])
	case sysUname:
		var u [6 * 65]byte
		for i, s := range [...]string{"Linux", "gvisor", "6.12.0", "#1 SMP", "aarch64"} {
			copy(u[i*65:], s)
		}
		return boolErr(copyOut(a[0], u[:]))
	case sysGetrlimit, sysPrlimit64:
		res, out := a[0], a[1]
		if nr == sysPrlimit64 {
			res, out = a[1], a[3]
		}
		const (
			rlimitNofile = 7
			// Linux has no limit larger than this value (fs.nr_open).
			nrOpen = 1 << 20
		)
		lim := [2]uint64{^uint64(0), ^uint64(0)}
		if res == rlimitNofile {
			// The limit of the host. The Sentry makes the limit of the
			// application from it.
			var rl unix.Rlimit
			if err := unix.Getrlimit(unix.RLIMIT_NOFILE, &rl); err != nil {
				return errOf(err)
			}
			lim = [2]uint64{min(rl.Cur, nrOpen), min(rl.Max, nrOpen)}
		}
		if out == 0 {
			return 0
		}
		var b [16]byte
		le.PutUint64(b[0:], lim[0])
		le.PutUint64(b[8:], lim[1])
		return boolErr(copyOut(out, b[:]))
	case sysPrctl:
		const (
			prSetPdeathsig  = 1
			prSetDumpable   = 4
			prSetName       = 15
			prSetNoNewPrivs = 38
			prGetNoNewPrivs = 39
		)
		switch a[0] {
		case prSetName, prSetNoNewPrivs, prSetDumpable:
			return 0
		case prGetNoNewPrivs:
			return 1
		case prSetPdeathsig:
			// The host has no such signal. A thread waits for the end of
			// the parent process, and then stops this process.
			if a[1] != 0 && parentWatchStarted.CompareAndSwap(false, true) {
				go parentWatch(os.Getppid())
			}
			return 0
		}
		return lEINVAL
	case sysClone:
		const (
			cloneVM     = 0x100
			cloneSettls = 0x80000
		)
		if a[0]&cloneVM == 0 {
			sysUnknown[nr].Add(1)
			return lENOSYS // fork
		}
		c := newThread()
		c.mask.Store(t.mask.Load())
		b := t.batch
		b.Reset()
		for i := 0; i < 31; i++ {
			b.Reg(hvf.RegX0+hvf.Reg(i), &c.x[i])
		}
		b.SysReg(hvf.SysRegELREL1, &c.pc)
		b.SysReg(hvf.SysRegSPSREL1, &c.cpsr)
		b.SysReg(hvf.SysRegTPIDREL0, &c.tpidr)
		must(b.Do())
		b.Reset()
		c.x[0] = 0
		c.cpsr = guestPstate(c.cpsr)
		c.sp = a[1]
		if a[0]&cloneSettls != 0 {
			c.tpidr = a[3]
		}
		if c.tid = tidAlloc(); c.tid == 0 {
			return lEAGAIN
		}
		threadsMade.Add(1)
		go c.run()
		return int64(c.tid)
	case sysHvfMapUpper:
		return doMapUpper(a[0], a[1], a[2] != 0)
	case sysHvfTranslate:
		return doTranslate(a[0], a[1], a[2])
	case sysHvfAllocContig:
		return doAllocContig(a[0])
	case sysExitGroup:
		printStats()
		os.Exit(int(int32(a[0])))
	}
	if nr < maxSysno {
		sysUnknown[nr].Add(1)
	}
	return lENOSYS
}
