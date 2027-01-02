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

	"golang.org/x/sys/unix"
)

// eventfd, epoll and ppoll.

func eventIO(f *file, va uint64, wr bool) int64 {
	ev := f.ev
	var b [8]byte
	byte1 := []byte{0}
	if wr {
		if !copyIn(va, b[:]) {
			return lEFAULT
		}
		v := le.Uint64(b[:])
		ev.mu.Lock()
		if ev.count == 0 && v != 0 {
			hostWriteNow(ev.wr, byte1)
		}
		ev.count += v
		ev.mu.Unlock()
		return 8
	}
	for {
		ev.mu.Lock()
		v := ev.count
		if v != 0 {
			ev.count = 0
			hostReadNow(ev.rd, byte1)
		}
		ev.mu.Unlock()
		if v != 0 {
			le.PutUint64(b[:], v)
			if !copyOut(va, b[:]) {
				return lEFAULT
			}
			return 8
		}
		if f.nonblock.Load() {
			return lEAGAIN
		}
		if r := hostPollIn(ev.rd); r < 0 {
			return r
		}
	}
}

const lONonblock = 04000

func doEventfd(init, flags uint64) int64 {
	var p [2]int
	if err := unix.Pipe(p[:]); err != nil {
		return errOf(err)
	}
	for _, fd := range p {
		unix.SetNonblock(fd, true)
		unix.CloseOnExec(fd)
	}
	f := newFile(fdEvent, -1)
	f.ev = &evobj{rd: p[0], wr: p[1], count: init}
	if init != 0 {
		hostWriteNow(p[1], []byte{0})
	}
	f.nonblock.Store(flags&lONonblock != 0)
	return fdInstall(f, 0)
}

const (
	lEpollIn      = 0x1
	lEpollOut     = 0x4
	lEpollErr     = 0x8
	lEpollHup     = 0x10
	lEpollRdhup   = 0x2000
	lEpollOneshot = 1 << 30
	lEpollEt      = 1 << 31

	evfiltRead  = -1
	evfiltWrite = -2
	evfiltProc  = -5
	evfiltUser  = -10
)

// userEvent adds to kq the event that stops a wait when a signal comes.
func userEvent(kq int) {
	ke := [1]hostKevent{{filter: evfiltUser, flags: unix.EV_ADD | unix.EV_CLEAR}}
	hostKeventCall(kq, ke[:], nil, nil)
}

func doEpollCreate() int64 {
	kq, err := unix.Kqueue()
	if err != nil {
		return errOf(err)
	}
	unix.CloseOnExec(kq)
	userEvent(kq)
	return fdInstall(newFile(fdEpoll, kq), 0)
}

func doEpollCtl(epfd, op, fd int, evp uint64) int64 {
	e := fdGet(epfd)
	if e == nil {
		return lEBADF
	}
	defer e.put()
	f := fdGet(fd)
	if f == nil {
		return lEBADF
	}
	defer f.put()
	if e.kind != fdEpoll {
		return lEBADF
	}
	host := f.pollable()
	// EPERM is the result of Linux for a file that epoll cannot wait for.
	if host < 0 {
		return lEPERM
	}
	chr := false
	if f.kind == fdHost {
		var st unix.Stat_t
		if unix.Fstat(host, &st) == nil {
			switch st.Mode & unix.S_IFMT {
			case unix.S_IFREG, unix.S_IFDIR:
				return lEPERM
			case unix.S_IFCHR:
				chr = true
			}
		}
	}
	const ctlDel = 2
	var b [16]byte
	if op != ctlDel && !copyIn(evp, b[:]) {
		return lEFAULT
	}
	events, data := le.Uint32(b[:]), le.Uint64(b[8:])
	flags := uint16(unix.EV_ADD)
	if events&lEpollEt != 0 {
		flags |= unix.EV_CLEAR
	}
	if events&lEpollOneshot != 0 {
		flags |= unix.EV_ONESHOT
	}
	rd, wr := events&(lEpollIn|lEpollRdhup) != 0, events&lEpollOut != 0
	if chr && f.ready.Load() {
		return readyCtl(e, f, rd, wr, flags, data)
	}
	ke := [1]hostKevent{{ident: uint64(host), filter: evfiltRead, flags: unix.EV_DELETE, udata: data}}
	if rd {
		ke[0].flags = flags
	}
	_, errno := hostKeventCall(e.host, ke[:], nil, nil)
	if errno == 0 || !rd {
		ke[0].filter, ke[0].flags = evfiltWrite, unix.EV_DELETE
		if wr {
			ke[0].flags = flags
		}
		if _, errno = hostKeventCall(e.host, ke[:], nil, nil); !wr {
			errno = 0
		}
	}
	if errno == unix.EINVAL && chr {
		// A kqueue does not take some character devices, for example
		// /dev/random. A read or a write of such a device does not wait.
		f.ready.Store(true)
		return readyCtl(e, f, rd, wr, flags, data)
	}
	if errno != 0 {
		return lerr(errno)
	}
	return 0
}

// readyIdent returns the identifier of the user event that reports host as
// ready for a read (wr 0) or a write (wr 1). The identifier 0 is the event
// of userEvent.
func readyIdent(host, wr int) uint64 {
	return 1<<32 | uint64(host)<<1 | uint64(wr)
}

// readyCtl does epoll_ctl for a host file f that is always ready: each
// event that the caller wants is a user event of the kqueue of e, in the
// triggered state.
func readyCtl(e, f *file, rd, wr bool, flags uint16, data uint64) int64 {
	if rd || wr {
		f.readyMu.Lock()
		if !slices.Contains(f.readyKqs, e.host) {
			f.readyKqs = append(f.readyKqs, e.host)
		}
		f.readyMu.Unlock()
	}
	for i, want := range [2]bool{rd, wr} {
		id := readyIdent(f.host, i)
		ke := [2]hostKevent{{ident: id, filter: evfiltUser, flags: unix.EV_DELETE}}
		n := 1
		if want {
			ke[0].flags, ke[0].udata = flags, data
			ke[1] = hostKevent{ident: id, filter: evfiltUser, fflags: unix.NOTE_TRIGGER, udata: data}
			n = 2
		}
		if _, errno := hostKeventCall(e.host, ke[:n], nil, nil); errno != 0 && want {
			return lerr(errno)
		}
	}
	return 0
}

// readyForget removes the user events of f from the kqueues that have
// them. A kqueue removes the events of a file at the close of the file,
// but not these events.
func (f *file) readyForget() {
	f.readyMu.Lock()
	defer f.readyMu.Unlock()
	for _, kq := range f.readyKqs {
		for wr := range 2 {
			ke := [1]hostKevent{{ident: readyIdent(f.host, wr), filter: evfiltUser, flags: unix.EV_DELETE}}
			hostKeventCall(kq, ke[:], nil, nil)
		}
	}
	f.readyKqs = nil
}

const maxEvents = 64

func (t *gthread) doEpollWait(epfd int, out uint64, limit int, timeoutMs int64) int64 {
	e := fdGet(epfd)
	if e == nil {
		return lEBADF
	}
	defer e.put()
	if e.kind != fdEpoll {
		return lEBADF
	}
	if limit <= 0 {
		return lEINVAL
	}
	limit = min(limit, maxEvents)
	t.waitKq.Store(int32(e.host) + 1)
	defer t.waitKq.Store(0)
	for {
		if t.sigReady() {
			return lEINTR
		}
		var ts *hostTimespec
		if timeoutMs >= 0 {
			ts = &hostTimespec{sec: timeoutMs / 1000, nsec: timeoutMs % 1000 * 1000000}
		}
		n, errno := hostKeventCall(e.host, nil, t.kev[:limit], ts)
		if n < 0 {
			return lerr(errno)
		}
		cnt := 0
		for i := range t.kev[:n] {
			k := &t.kev[i]
			if k.filter == evfiltUser && k.ident == 0 {
				continue
			}
			eof := k.flags&unix.EV_EOF != 0
			var events uint32
			if k.filter == evfiltUser {
				events = lEpollIn
				if k.ident&1 != 0 {
					events = lEpollOut
				}
			} else if k.filter == evfiltRead {
				events = lEpollIn
				if eof {
					events |= lEpollRdhup | lEpollHup
				}
			} else {
				events = lEpollOut
				if eof {
					events |= lEpollErr | lEpollHup
				}
			}
			var b [16]byte
			le.PutUint32(b[:], events)
			le.PutUint64(b[8:], k.udata)
			if !copyOut(out+uint64(cnt)*16, b[:]) {
				return lEFAULT
			}
			cnt++
		}
		if cnt > 0 || n == 0 {
			return int64(cnt)
		}
	}
}

// doPpoll does ppoll, on a kqueue of its own: poll of the host does not
// report the shutdown of a socket that has unread data, and has no
// POLLRDHUP.
func (t *gthread) doPpoll(fdsp, n, tsp uint64) int64 {
	const (
		lIn    = 0x1
		lOut   = 0x4
		lErr   = 0x8
		lHup   = 0x10
		lNval  = 0x20
		lRdhup = 0x2000
	)
	type pollfd struct {
		fd              int32
		events, revents int16
	}
	var l [maxEvents]pollfd
	var raw [maxEvents * 8]byte
	if n > maxEvents {
		return lEINVAL
	}
	if n != 0 && !copyIn(fdsp, raw[:n*8]) {
		return lEFAULT
	}
	for i := range l[:n] {
		l[i] = pollfd{fd: int32(le.Uint32(raw[i*8:])), events: int16(le.Uint16(raw[i*8+4:]))}
	}
	var ts *hostTimespec
	if tsp != 0 {
		var b [16]byte
		if !copyIn(tsp, b[:]) {
			return lEFAULT
		}
		ts = &hostTimespec{sec: int64(le.Uint64(b[:])), nsec: int64(le.Uint64(b[8:]))}
	}
	kq, err := unix.Kqueue()
	if err != nil {
		return errOf(err)
	}
	defer unix.Close(kq)
	userEvent(kq)
	ready := 0
	// The files stay open until the wait ends.
	var files [maxEvents]*file
	defer func() {
		for _, f := range files[:n] {
			if f != nil {
				f.put()
			}
		}
	}()
	for i := range l[:n] {
		if l[i].fd < 0 {
			continue
		}
		host := -1
		if files[i] = fdGet(int(l[i].fd)); files[i] != nil {
			host = files[i].pollable()
		}
		if host < 0 {
			l[i].revents = lNval
			ready++
			continue
		}
		// Without POLLIN, the read filter reports only the end of the
		// file: the low-water mark is above the size of all buffers.
		in := l[i].events&lIn != 0
		ke := [1]hostKevent{{ident: uint64(host), filter: evfiltRead, flags: unix.EV_ADD, udata: uint64(i)}}
		if !in {
			ke[0].fflags, ke[0].data = unix.NOTE_LOWAT, 1<<31-1
		}
		if _, errno := hostKeventCall(kq, ke[:], nil, nil); errno != 0 && in {
			// A file that is always ready, as a regular file.
			l[i].revents = l[i].events & (lIn | lOut)
			ready++
			continue
		}
		if l[i].events&lOut != 0 {
			ke[0] = hostKevent{ident: uint64(host), filter: evfiltWrite, flags: unix.EV_ADD, udata: uint64(i)}
			hostKeventCall(kq, ke[:], nil, nil)
		}
	}
	t.waitKq.Store(int32(kq) + 1)
	for ready == 0 {
		if t.sigReady() {
			t.waitKq.Store(0)
			return lEINTR
		}
		got, errno := hostKeventCall(kq, nil, t.kev[:], ts)
		if got < 0 {
			t.waitKq.Store(0)
			return lerr(errno)
		}
		if got == 0 {
			break // Timeout.
		}
		for _, k := range t.kev[:got] {
			if k.filter == evfiltUser || k.udata >= n {
				continue
			}
			p := &l[k.udata]
			eof := k.flags&unix.EV_EOF != 0
			var r int16
			if k.filter == evfiltRead {
				if p.events&lIn != 0 {
					r |= lIn
				}
				if eof {
					r |= p.events&lRdhup | lHup
				}
			} else if eof {
				r |= lErr | lHup
			} else {
				r |= lOut
			}
			if r != 0 && p.revents == 0 {
				ready++
			}
			p.revents |= r
		}
	}
	t.waitKq.Store(0)
	for i := range l[:n] {
		le.PutUint16(raw[i*8+6:], uint16(l[i].revents))
	}
	if n != 0 && !copyOut(fdsp, raw[:n*8]) {
		return lEFAULT
	}
	return int64(ready)
}
