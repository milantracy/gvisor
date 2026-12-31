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

// Terminals.
//
// The termios of Linux and the termios of the host have different layouts,
// flag values and indexes of control characters. A set reads the termios
// of the host first and changes only what Linux can express.

type flagPair struct {
	l uint32 // Linux
	h uint64 // Host
}

var (
	ttyIflags = []flagPair{
		{01, unix.IGNBRK}, {02, unix.BRKINT}, {04, unix.IGNPAR}, {010, unix.PARMRK}, {020, unix.INPCK},
		{040, unix.ISTRIP}, {0100, unix.INLCR}, {0200, unix.IGNCR}, {0400, unix.ICRNL}, {02000, unix.IXON},
		{04000, unix.IXANY}, {010000, unix.IXOFF}, {020000, unix.IMAXBEL}, {040000, unix.IUTF8},
	}
	ttyOflags = []flagPair{{01, unix.OPOST}, {04, unix.ONLCR}, {010, unix.OCRNL}, {020, unix.ONOCR}, {040, unix.ONLRET}}
	ttyCflags = []flagPair{
		{0100, unix.CSTOPB}, {0200, unix.CREAD}, {0400, unix.PARENB}, {01000, unix.PARODD}, {02000, unix.HUPCL},
		{04000, unix.CLOCAL},
	}
	ttyLflags = []flagPair{
		{01, unix.ISIG}, {02, unix.ICANON}, {010, unix.ECHO}, {020, unix.ECHOE}, {040, unix.ECHOK},
		{0100, unix.ECHONL}, {0200, unix.NOFLSH}, {0400, unix.TOSTOP}, {01000, unix.ECHOCTL},
		{02000, unix.ECHOPRT}, {04000, unix.ECHOKE}, {010000, unix.FLUSHO}, {040000, unix.PENDIN},
		{0100000, unix.IEXTEN}, {0200000, unix.EXTPROC},
	}
	// ttyCC has the Linux index and the host index of each control
	// character.
	ttyCC = [][2]int{
		{0, unix.VINTR}, {1, unix.VQUIT}, {2, unix.VERASE}, {3, unix.VKILL}, {4, unix.VEOF}, {5, unix.VTIME},
		{6, unix.VMIN}, {8, unix.VSTART}, {9, unix.VSTOP}, {10, unix.VSUSP}, {11, unix.VEOL}, {12, unix.VREPRINT},
		{13, unix.VDISCARD}, {14, unix.VWERASE}, {15, unix.VLNEXT}, {16, unix.VEOL2},
	}
)

func flagsToLinux(pairs []flagPair, h uint64) uint32 {
	var l uint32
	for _, p := range pairs {
		if h&p.h != 0 {
			l |= p.l
		}
	}
	return l
}

func flagsToHost(pairs []flagPair, l uint32, h uint64) uint64 {
	for _, p := range pairs {
		if l&p.l != 0 {
			h |= p.h
		} else {
			h &^= p.h
		}
	}
	return h
}

func doIoctl(fd int, req, arg uint64) int64 {
	f := fdGet(fd)
	if f == nil {
		return lEBADF
	}
	defer f.put()
	if f.kind != fdHost {
		return lENOTTY
	}
	host := f.host
	// struct termios2 of Linux: iflag 0, oflag 4, cflag 8, lflag 12,
	// line 16, cc 17 (19 bytes), ispeed 36, ospeed 40. struct termios
	// is the first 36 bytes.
	var l [44]byte
	switch req {
	case 0x5401, 0x802c542a: // TCGETS, TCGETS2
		t, err := unix.IoctlGetTermios(host, unix.TIOCGETA)
		if err != nil {
			return errOf(err)
		}
		le.PutUint32(l[0:], flagsToLinux(ttyIflags, t.Iflag))
		le.PutUint32(l[4:], flagsToLinux(ttyOflags, t.Oflag))
		// CSIZE of Linux is 060. B38400 is 017.
		var size uint32
		switch t.Cflag & unix.CSIZE {
		case unix.CS8:
			size = 060
		case unix.CS7:
			size = 040
		case unix.CS6:
			size = 020
		}
		le.PutUint32(l[8:], flagsToLinux(ttyCflags, t.Cflag)|size|017)
		le.PutUint32(l[12:], flagsToLinux(ttyLflags, t.Lflag))
		for _, cc := range ttyCC {
			l[17+cc[0]] = t.Cc[cc[1]]
		}
		le.PutUint32(l[36:], 38400)
		le.PutUint32(l[40:], 38400)
		n := 44
		if req == 0x5401 {
			n = 36
		}
		if !copyOut(arg, l[:n]) {
			return lEFAULT
		}
		return 0
	case 0x5402, 0x5403, 0x5404, // TCSETS, TCSETSW, TCSETSF
		0x402c542b, 0x402c542c, 0x402c542d: // TCSETS2, TCSETSW2, TCSETSF2
		how := uint(unix.TIOCSETAF)
		switch req & 0xff {
		case 0x02, 0x2b:
			how = unix.TIOCSETA
		case 0x03, 0x2c:
			how = unix.TIOCSETAW
		}
		if !copyIn(arg, l[:36]) {
			return lEFAULT
		}
		t, err := unix.IoctlGetTermios(host, unix.TIOCGETA)
		if err != nil {
			return errOf(err)
		}
		t.Iflag = flagsToHost(ttyIflags, le.Uint32(l[0:]), t.Iflag)
		t.Oflag = flagsToHost(ttyOflags, le.Uint32(l[4:]), t.Oflag)
		cflag := le.Uint32(l[8:])
		t.Cflag = flagsToHost(ttyCflags, cflag, t.Cflag) &^ unix.CSIZE
		switch cflag & 060 {
		case 060:
			t.Cflag |= unix.CS8
		case 040:
			t.Cflag |= unix.CS7
		case 020:
			t.Cflag |= unix.CS6
		default:
			t.Cflag |= unix.CS5
		}
		t.Lflag = flagsToHost(ttyLflags, le.Uint32(l[12:]), t.Lflag)
		for _, cc := range ttyCC {
			t.Cc[cc[1]] = l[17+cc[0]]
		}
		return errOf(unix.IoctlSetTermios(host, how, t))
	case 0x5413: // TIOCGWINSZ
		w, err := unix.IoctlGetWinsize(host, unix.TIOCGWINSZ)
		if err != nil {
			return errOf(err)
		}
		le.PutUint16(l[0:], w.Row)
		le.PutUint16(l[2:], w.Col)
		le.PutUint16(l[4:], w.Xpixel)
		le.PutUint16(l[6:], w.Ypixel)
		if !copyOut(arg, l[:8]) {
			return lEFAULT
		}
		return 0
	case 0x5414: // TIOCSWINSZ
		if !copyIn(arg, l[:8]) {
			return lEFAULT
		}
		w := unix.Winsize{Row: le.Uint16(l[0:]), Col: le.Uint16(l[2:]), Xpixel: le.Uint16(l[4:]), Ypixel: le.Uint16(l[6:])}
		return errOf(unix.IoctlSetWinsize(host, unix.TIOCSWINSZ, &w))
	case 0x541b, 0x5411, 0x540f: // FIONREAD, TIOCOUTQ, TIOCGPGRP
		const fionread = 0x4004667f
		hreq := uint(fionread)
		switch req {
		case 0x5411:
			hreq = unix.TIOCOUTQ
		case 0x540f:
			hreq = unix.TIOCGPGRP
		}
		n, err := unix.IoctlGetInt(host, hreq)
		if err != nil {
			return errOf(err)
		}
		le.PutUint32(l[0:], uint32(n))
		if !copyOut(arg, l[:4]) {
			return lEFAULT
		}
		return 0
	case 0x5410: // TIOCSPGRP
		if !copyIn(arg, l[:4]) {
			return lEFAULT
		}
		return errOf(unix.IoctlSetPointerInt(host, unix.TIOCSPGRP, int(int32(le.Uint32(l[0:])))))
	default:
		return lENOTTY
	}
}
