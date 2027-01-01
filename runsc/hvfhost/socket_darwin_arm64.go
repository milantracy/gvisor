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
	"golang.org/x/sys/unix"
)

// Sockets. The program has Unix domain sockets only.

// newSocket returns the file of a new host socket, with the flags of the
// host set from the Linux flags of the system call that made it.
func newSocket(host int, lFlags uint64) *file {
	f := newFile(fdHost, host)
	if lFlags&lONonblock != 0 {
		unix.SetNonblock(host, true)
		f.nonblock.Store(true)
	}
	unix.CloseOnExec(host)
	return f
}

// sockaddrIn makes a host address from a Linux address. Only AF_UNIX with
// a path.
func sockaddrIn(va, length uint64, un *sockaddrUn) int64 {
	var buf [110]byte
	if length < 3 || length > uint64(len(buf)) || !copyIn(va, buf[:length]) {
		return lEINVAL
	}
	if buf[0] != unix.AF_UNIX || buf[1] != 0 {
		return lEAFNOSUPPORT
	}
	if length-2 >= uint64(len(un.path)) {
		return lENAMETOOLONG
	}
	*un = sockaddrUn{len: 106, family: unix.AF_UNIX}
	copy(un.path[:], buf[2:length])
	return 0
}

// sockaddrOut writes the address of a socket with no name.
func sockaddrOut(va, lenp uint64) bool {
	if va == 0 || lenp == 0 {
		return true
	}
	var b [4]byte
	if !copyIn(lenp, b[:]) {
		return false
	}
	if le.Uint32(b[:]) >= 2 && !copyOut(va, []byte{unix.AF_UNIX, 0}) {
		return false
	}
	le.PutUint32(b[:], 2)
	return copyOut(lenp, b[:])
}

// Linux message flags.
const (
	lMsgPeek     = 0x2
	lMsgCtrunc   = 0x8
	lMsgTrunc    = 0x20
	lMsgDontwait = 0x40
	lMsgEor      = 0x80
	lMsgWaitall  = 0x100
)

func msgFlagsIn(l uint64) int {
	h := 0
	for _, p := range [...]struct {
		l uint64
		h int
	}{{lMsgPeek, unix.MSG_PEEK}, {lMsgDontwait, unix.MSG_DONTWAIT}, {lMsgWaitall, unix.MSG_WAITALL}, {lMsgEor, unix.MSG_EOR}} {
		if l&p.l != 0 {
			h |= p.h
		}
	}
	return h
}

const (
	lSolSocket  = 1
	lScmRights  = 1
	maxPassFDs  = 32
	lMsghdrSize = 56
	lCmsghdrLen = 16
	// The control message header of the host has 12 bytes, and the data
	// is aligned to 4 bytes.
	hCmsghdrLen = 12
	controlSize = hCmsghdrLen + maxPassFDs*4
)

// doMsg does sendmsg and recvmsg. File descriptors in a control message
// (SCM_RIGHTS) change between the numbers of the program and the numbers
// of the host.
func (t *gthread) doMsg(send bool, fd int, msgp, lFlags uint64) int64 {
	f := fdGetHost(fd)
	if f == nil {
		return lEBADF
	}
	defer f.put()
	var m [lMsghdrSize]byte
	if !copyIn(msgp, m[:]) {
		return lEFAULT
	}
	// struct msghdr of Linux: name 0, namelen 8, iov 16, iovlen 24,
	// control 32, controllen 40, flags 48.
	iovp, iovlen := le.Uint64(m[16:]), le.Uint64(m[24:])
	control, controllen := le.Uint64(m[32:]), le.Uint64(m[40:])
	iov, ok := t.uiovs(iovp, iovlen, !send)
	if !ok {
		return lEFAULT
	}
	// macOS fails with EMSGSIZE if a message has no iovec. A message that
	// has only a control message gets one iovec: with no bytes to send, or
	// with space for one byte to receive, because recvmsg with no space
	// returns at once and does not wait for a datagram.
	noIov := len(iov) == 0
	if noIov {
		n := 1
		if send {
			n = 0
		}
		iov = append(iov, hostIovec(t.noData[:1]))
		iov[0].len = uint64(n)
	}
	ctl := t.control[:]
	if send {
		var hctl []byte
		// The files stay open until the message is sent.
		var files [maxPassFDs]*file
		nfiles := 0
		defer func() {
			for _, pf := range files[:nfiles] {
				pf.put()
			}
		}()
		if control != 0 && controllen >= lCmsghdrLen {
			var c [lCmsghdrLen]byte
			if !copyIn(control, c[:]) {
				return lEFAULT
			}
			ctlLen, level, typ := le.Uint64(c[:]), le.Uint32(c[8:]), le.Uint32(c[12:])
			if ctlLen < lCmsghdrLen || level != lSolSocket || typ != lScmRights || (ctlLen-lCmsghdrLen)/4 > maxPassFDs {
				return lEINVAL
			}
			n := int((ctlLen - lCmsghdrLen) / 4)
			var gfds [maxPassFDs * 4]byte
			if !copyIn(control+lCmsghdrLen, gfds[:n*4]) {
				return lEFAULT
			}
			for i := 0; i < n; i++ {
				pf := fdGet(int(int32(le.Uint32(gfds[i*4:]))))
				if pf == nil {
					return lEBADF
				}
				files[nfiles] = pf
				nfiles++
				h := pf.pollable()
				if h < 0 {
					return lEBADF
				}
				le.PutUint32(ctl[hCmsghdrLen+i*4:], uint32(h))
			}
			le.PutUint32(ctl[0:], uint32(hCmsghdrLen+n*4))
			le.PutUint32(ctl[4:], unix.SOL_SOCKET)
			le.PutUint32(ctl[8:], unix.SCM_RIGHTS)
			hctl = ctl[:hCmsghdrLen+n*4]
		}
		r, _, _ := hostMsg(true, f.host, iov, hctl, msgFlagsIn(lFlags), lFlags&lMsgDontwait != 0 || f.nonblock.Load())
		return r
	}
	// A message that stays in the socket gives no control data: the host
	// gives file descriptors only when the message leaves the socket.
	var hctl []byte
	if control != 0 && controllen > 0 && lFlags&lMsgPeek == 0 {
		hctl = ctl
	}
	r, hlen, hflags := hostMsg(false, f.host, iov, hctl, msgFlagsIn(lFlags), lFlags&lMsgDontwait != 0 || f.nonblock.Load())
	if r < 0 {
		return r
	}
	if noIov {
		r = 0
	}
	var outFlags uint32
	if hflags&unix.MSG_TRUNC != 0 {
		outFlags |= lMsgTrunc
	}
	if hflags&unix.MSG_CTRUNC != 0 {
		outFlags |= lMsgCtrunc
	}
	if hflags&unix.MSG_EOR != 0 {
		outFlags |= lMsgEor
	}
	outlen := uint64(0)
	fault := false
	hctl = hctl[:min(int(hlen), len(hctl))]
	for len(hctl) >= hCmsghdrLen {
		ctlLen := int(le.Uint32(hctl[0:]))
		if ctlLen < hCmsghdrLen || ctlLen > len(hctl) {
			break
		}
		level, typ := le.Uint32(hctl[4:]), le.Uint32(hctl[8:])
		data := hctl[hCmsghdrLen:ctlLen]
		hctl = hctl[min((ctlLen+3)&^3, len(hctl)):]
		if level != unix.SOL_SOCKET || typ != unix.SCM_RIGHTS {
			continue
		}
		n := len(data) / 4
		// As on Linux, the last control message fits without the padding
		// after it.
		lc := uint64(lCmsghdrLen + n*4)
		fits := !fault && outlen+lc <= controllen
		var out [lCmsghdrLen + maxPassFDs*4]byte
		le.PutUint64(out[0:], lc)
		le.PutUint32(out[8:], lSolSocket)
		le.PutUint32(out[12:], lScmRights)
		installed := 0
		for i := 0; i < n; i++ {
			h := int(int32(le.Uint32(data[i*4:])))
			if !fits {
				unix.Close(h)
				continue
			}
			unix.CloseOnExec(h)
			g := fdInstall(newFile(fdHost, h), 0)
			le.PutUint32(out[lCmsghdrLen+i*4:], uint32(g))
			if g >= 0 {
				installed++
			}
		}
		if !fits {
			outFlags |= lMsgCtrunc
			continue
		}
		if !copyOut(control+outlen, out[:lc]) {
			// The program does not get the numbers: close the files.
			for i := 0; i < n; i++ {
				if g := int(int32(le.Uint32(out[lCmsghdrLen+i*4:]))); g >= 0 {
					fdClose(g)
				}
			}
			fault = true
			continue
		}
		outlen += (lc + 7) &^ 7
	}
	if fault {
		return lEFAULT
	}
	if outlen < controllen {
		le.PutUint64(m[40:], outlen)
	}
	le.PutUint32(m[8:], 0)
	le.PutUint32(m[48:], outFlags)
	if !copyOut(msgp, m[:]) {
		return lEFAULT
	}
	return r
}

func (t *gthread) doSocketCall(nr uint64, a *[6]uint64) int64 {
	switch nr {
	case sysSocket:
		if a[0] != unix.AF_UNIX {
			return lEAFNOSUPPORT
		}
		s, err := unix.Socket(unix.AF_UNIX, int(a[1]&0xf), 0)
		if err != nil {
			return errOf(err)
		}
		return fdInstall(newSocket(s, a[1]), 0)
	case sysSocketpair:
		if a[0] != unix.AF_UNIX {
			return lEAFNOSUPPORT
		}
		sv, err := unix.Socketpair(unix.AF_UNIX, int(a[1]&0xf), 0)
		if err != nil {
			return errOf(err)
		}
		var g [8]byte
		for i, s := range sv {
			le.PutUint32(g[i*4:], uint32(fdInstall(newSocket(s, a[1]), 0)))
		}
		if !copyOut(a[3], g[:]) {
			for i := range sv {
				if fd := int(int32(le.Uint32(g[i*4:]))); fd >= 0 {
					fdClose(fd)
				}
			}
			return lEFAULT
		}
		return 0
	}
	f := fdGetHost(int(int32(a[0])))
	if f == nil {
		return lEBADF
	}
	defer f.put()
	host := f.host
	switch nr {
	case sysBind, sysConnect:
		var un sockaddrUn
		if r := sockaddrIn(a[1], a[2], &un); r != 0 {
			return r
		}
		var r int64
		if nr == sysBind {
			r = hostBind(host, &un)
		} else {
			r = hostConnect(host, &un)
		}
		return min(r, 0)
	case sysListen:
		return errOf(unix.Listen(host, int(int32(a[1]))))
	case sysShutdown:
		err := unix.Shutdown(host, int(int32(a[1])))
		// On Linux, the shutdown of a connected Unix socket does not fail
		// after the peer closed its end. On macOS it fails with ENOTCONN.
		if err == unix.ENOTCONN && hostSockFamily(host) == unix.AF_UNIX {
			return 0
		}
		return errOf(err)
	case sysAccept, sysAccept4:
		s := hostAccept(host)
		if s < 0 {
			return s
		}
		// The new socket of the host has the flags of the first socket.
		unix.SetNonblock(int(s), false)
		var flags uint64
		if nr == sysAccept4 {
			flags = a[3]
		}
		if !sockaddrOut(a[1], a[2]) {
			unix.Close(int(s))
			return lEFAULT
		}
		return fdInstall(newSocket(int(s), flags), 0)
	case sysGetsockname, sysGetpeername:
		if !sockaddrOut(a[1], a[2]) {
			return lEFAULT
		}
		return 0
	case sysSendto, sysRecvfrom:
		send := nr == sysSendto
		iov, ok := t.uiov(a[1], a[2], !send)
		if !ok {
			return lEFAULT
		}
		if len(iov) == 0 {
			return 0
		}
		r, _, _ := hostMsg(send, host, iov, nil, msgFlagsIn(a[3]), a[3]&lMsgDontwait != 0)
		return r
	case sysSendmsg, sysRecvmsg:
		return t.doMsg(nr == sysSendmsg, int(int32(a[0])), a[1], a[2])
	case sysSendmmsg, sysRecvmmsg:
		// One message for each call. Linux permits a smaller count than
		// the program gave.
		if a[2] == 0 {
			return 0
		}
		r := t.doMsg(nr == sysSendmmsg, int(int32(a[0])), a[1], a[3])
		if r < 0 {
			return r
		}
		var b [4]byte
		le.PutUint32(b[:], uint32(r))
		if !copyOut(a[1]+lMsghdrSize, b[:]) {
			return lEFAULT
		}
		return 1
	case sysSetsockopt:
		return 0
	case sysGetsockopt:
		// SOL_SOCKET options of Linux: SO_TYPE 3, SO_ERROR 4, SO_SNDBUF 7,
		// SO_RCVBUF 8, SO_PASSCRED 16, SO_PEERCRED 17, SO_ACCEPTCONN 30,
		// SO_DOMAIN 39.
		var lb [4]byte
		if a[1] != lSolSocket || !copyIn(a[4], lb[:]) {
			return lENOPROTOOPT
		}
		var val [12]byte
		need := uint32(4)
		opt := 0
		switch a[2] {
		case 3:
			opt = unix.SO_TYPE
		case 4:
			opt = unix.SO_ERROR
		case 7:
			opt = unix.SO_SNDBUF
		case 8:
			opt = unix.SO_RCVBUF
		case 30:
			opt = unix.SO_ACCEPTCONN
		case 39:
			le.PutUint32(val[:], unix.AF_UNIX)
		case 16: // SO_PASSCRED: off.
		case 17: // SO_PEERCRED: PID 0, UID 0, GID 0.
			need = 12
		default:
			// ENOTSOCK comes before ENOPROTOOPT.
			if _, errno := hostGetsockoptInt(host, unix.SO_TYPE); errno != 0 {
				return lerr(errno)
			}
			return lENOPROTOOPT
		}
		if opt == 0 {
			opt = unix.SO_TYPE
			if _, errno := hostGetsockoptInt(host, opt); errno != 0 {
				return lerr(errno)
			}
		} else {
			v, errno := hostGetsockoptInt(host, opt)
			if errno != 0 {
				return lerr(errno)
			}
			le.PutUint32(val[:], uint32(v))
		}
		if le.Uint32(lb[:]) < need {
			return lEINVAL
		}
		le.PutUint32(lb[:], need)
		if !copyOut(a[3], val[:need]) || !copyOut(a[4], lb[:]) {
			return lEFAULT
		}
		return 0
	}
	return lENOSYS
}
