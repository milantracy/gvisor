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
	"syscall"

	"golang.org/x/sys/unix"
)

// The layout of the guest.
const (
	pageSize  = 0x1000
	pageMask  = pageSize - 1
	ramSize   = 16 << 30           // Guest RAM at IPA 0: the page pool.
	taskSize  = 1 << 48            // The address space of the program.
	stackTop  = 0x0000fffff0000000 // The top of the first stack.
	stackSize = 8 << 20
	sysVA     = 0xfffffff000000000 // Vectors, for EL1 only (TTBR1).
	stubVA    = sysVA + pageSize
	// stubSigret is the offset of "mov x8, #139; svc #0".
	stubSigret = 0x0
	// stubFlush is the offset of "tlbi vmalle1is; dsb ish; isb; hvc".
	stubFlush  = 0x10
	hvcFlushed = 0x1f0
	hvcSync    = 0x104 // Vector 4: a synchronous exception from EL1 with SP_EL1.
	// Pages of the program for EL1 (hvf_map_upper).
	upperBase = sysVA + 0x100000
	upperEnd  = sysVA + 1<<30
)

// Linux arm64 system call numbers.
const (
	sysGetcwd           = 17
	sysEventfd2         = 19
	sysEpollCreate1     = 20
	sysEpollCtl         = 21
	sysEpollPwait       = 22
	sysDup              = 23
	sysDup3             = 24
	sysFcntl            = 25
	sysIoctl            = 29
	sysFstatfs          = 44
	sysFtruncate        = 46
	sysFallocate        = 47
	sysFaccessat        = 48
	sysChdir            = 49
	sysOpenat           = 56
	sysClose            = 57
	sysPipe2            = 59
	sysLseek            = 62
	sysRead             = 63
	sysWrite            = 64
	sysReadv            = 65
	sysWritev           = 66
	sysPread64          = 67
	sysPwrite64         = 68
	sysPreadv           = 69
	sysPwritev          = 70
	sysPpoll            = 73
	sysReadlinkat       = 78
	sysNewfstatat       = 79
	sysFstat            = 80
	sysFsync            = 82
	sysFdatasync        = 83
	sysExit             = 93
	sysExitGroup        = 94
	sysSetTidAddress    = 96
	sysFutex            = 98
	sysSetRobustList    = 99
	sysNanosleep        = 101
	sysClockGettime     = 113
	sysClockGetres      = 114
	sysSchedGetaffinity = 123
	sysSchedYield       = 124
	sysKill             = 129
	sysTgkill           = 131
	sysSigaltstack      = 132
	sysRtSigaction      = 134
	sysRtSigprocmask    = 135
	sysRtSigreturn      = 139
	sysSetpriority      = 140
	sysGetpriority      = 141
	sysSetsid           = 157
	sysUname            = 160
	sysGetrlimit        = 163
	sysUmask            = 166
	sysPrctl            = 167
	sysGettimeofday     = 169
	sysGetpid           = 172
	sysGetppid          = 173
	sysGetuid           = 174
	sysGeteuid          = 175
	sysGetgid           = 176
	sysGetegid          = 177
	sysGettid           = 178
	sysSocket           = 198
	sysSocketpair       = 199
	sysBind             = 200
	sysListen           = 201
	sysAccept           = 202
	sysConnect          = 203
	sysGetsockname      = 204
	sysGetpeername      = 205
	sysSendto           = 206
	sysRecvfrom         = 207
	sysSetsockopt       = 208
	sysGetsockopt       = 209
	sysShutdown         = 210
	sysSendmsg          = 211
	sysRecvmsg          = 212
	sysBrk              = 214
	sysMunmap           = 215
	sysClone            = 220
	sysMmap             = 222
	sysMprotect         = 226
	sysMadvise          = 233
	sysAccept4          = 242
	sysRecvmmsg         = 243
	sysPrlimit64        = 261
	sysSendmmsg         = 269
	sysSeccomp          = 277
	sysGetrandom        = 278
	sysMemfdCreate      = 279
	sysPreadv2          = 286
	sysPwritev2         = 287
	sysFaccessat2       = 439
	sysMseal            = 462

	// System calls that only this layer has. A Sentry platform uses them
	// to run an application at EL0.
	//
	// hvf_map_upper(addr, len, exec): maps the pages of [addr, addr+len)
	// at a second address in the upper half, for EL1 only, and returns
	// that address. The upper half does not change when the program
	// changes TTBR0_EL1.
	//
	// hvf_translate(addr, n, out): writes the guest-physical addresses of
	// n pages from addr to the array out.
	//
	// hvf_alloc_contig(len): maps len bytes of new memory whose
	// guest-physical pages are adjacent, and returns the address.
	sysHvfMapUpper    = 1000
	sysHvfTranslate   = 1001
	sysHvfAllocContig = 1002

	maxSysno = 512
)

// Linux errno values, negative.
const (
	lEPERM        = -1
	lENOENT       = -2
	lESRCH        = -3
	lEINTR        = -4
	lEBADF        = -9
	lEAGAIN       = -11
	lENOMEM       = -12
	lEACCES       = -13
	lEFAULT       = -14
	lEEXIST       = -17
	lEINVAL       = -22
	lEMFILE       = -24
	lENOTTY       = -25
	lEFBIG        = -27
	lESPIPE       = -29
	lERANGE       = -34
	lENAMETOOLONG = -36
	lENOSYS       = -38
	lENOPROTOOPT  = -92
	lEOPNOTSUPP   = -95
	lEAFNOSUPPORT = -97
	lETIMEDOUT    = -110
)

// lerr returns the negative Linux value of a host errno.
func lerr(e syscall.Errno) int64 {
	if e <= 10 || (e >= 12 && e <= 34) {
		return -int64(e)
	}
	switch e {
	case unix.EDEADLK:
		return -35
	case unix.EAGAIN:
		return lEAGAIN
	case unix.EINPROGRESS:
		return -115
	case unix.EALREADY:
		return -114
	case unix.ENOTSOCK:
		return -88
	case unix.EDESTADDRREQ:
		return -89
	case unix.EMSGSIZE:
		return -90
	case unix.EPROTOTYPE:
		return -91
	case unix.ENOPROTOOPT:
		return lENOPROTOOPT
	case unix.EPROTONOSUPPORT:
		return -93
	case unix.ENOTSUP, unix.EOPNOTSUPP:
		return lEOPNOTSUPP
	case unix.EAFNOSUPPORT:
		return lEAFNOSUPPORT
	case unix.EADDRINUSE:
		return -98
	case unix.EADDRNOTAVAIL:
		return -99
	case unix.ENETDOWN:
		return -100
	case unix.ENETUNREACH:
		return -101
	case unix.ECONNABORTED:
		return -103
	case unix.ECONNRESET:
		return -104
	case unix.ENOBUFS:
		return -105
	case unix.EISCONN:
		return -106
	case unix.ENOTCONN:
		return -107
	case unix.ETIMEDOUT:
		return lETIMEDOUT
	case unix.ECONNREFUSED:
		return -111
	case unix.ELOOP:
		return -40
	case unix.ENAMETOOLONG:
		return lENAMETOOLONG
	case unix.ENOTEMPTY:
		return -39
	case unix.ENOSYS:
		return lENOSYS
	case unix.EOVERFLOW:
		return -75
	default:
		return -5 // EIO
	}
}

// errOf returns the negative Linux value of an error of package unix.
func errOf(err error) int64 {
	if err == nil {
		return 0
	}
	if e, ok := err.(syscall.Errno); ok {
		return lerr(e)
	}
	return -5 // EIO
}
