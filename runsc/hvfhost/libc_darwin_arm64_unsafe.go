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
	"runtime"
	"syscall"
	"unsafe"
)

//go:linkname syscall_syscall syscall.syscall
func syscall_syscall(fn, a1, a2, a3 uintptr) (r1, r2 uintptr, err syscall.Errno)

//go:linkname syscall_syscall6 syscall.syscall6
func syscall_syscall6(fn, a1, a2, a3, a4, a5, a6 uintptr) (r1, r2 uintptr, err syscall.Errno)

//go:linkname syscall_rawSyscall syscall.rawSyscall
func syscall_rawSyscall(fn, a1, a2, a3 uintptr) (r1, r2 uintptr, err syscall.Errno)

//go:linkname syscall_rawSyscall6 syscall.rawSyscall6
func syscall_rawSyscall6(fn, a1, a2, a3, a4, a5, a6 uintptr) (r1, r2 uintptr, err syscall.Errno)

// The functions in this file call libSystem. A function that can wait tells
// the Go scheduler (syscall_syscall). A function that cannot wait does not
// (syscall_rawSyscall), which is faster.
//
// A result is the result of the host function, or a negative Linux error
// number.

func result(r uintptr, e syscall.Errno) int64 {
	if e != 0 {
		return lerr(e)
	}
	return int64(r)
}

// iovec is struct iovec of the host.
type iovec struct {
	base uintptr
	len  uint64
}

// hostKevent is struct kevent of the host. udata is an integer, so that a
// value from the guest is never a Go pointer.
type hostKevent struct {
	ident  uint64
	filter int16
	flags  uint16
	fflags uint32
	data   int64
	udata  uint64
}

type hostTimespec struct {
	sec  int64
	nsec int64
}

// hostMsghdr is struct msghdr of the host.
type hostMsghdr struct {
	name       uintptr
	namelen    uint32
	_          uint32
	iov        uintptr
	iovlen     int32
	_          uint32
	control    uintptr
	controllen uint32
	flags      int32
}

// The conversion of a pointer to uintptr is in the argument list of each
// call, as package unsafe requires: the object stays in its place until the
// call returns.

// hostReadNow is hostRead for a file descriptor that is not blocking. The
// Go scheduler gets no notice of the call, which makes the call faster.
func hostReadNow(fd int, p []byte) int64 {
	return result2(syscall_rawSyscall(libc_read_trampoline_addr, uintptr(fd), uintptr(unsafe.Pointer(unsafe.SliceData(p))), uintptr(len(p))))
}

// hostWriteNow is hostWrite for a file descriptor that is not blocking.
func hostWriteNow(fd int, p []byte) int64 {
	return result2(syscall_rawSyscall(libc_write_trampoline_addr, uintptr(fd), uintptr(unsafe.Pointer(unsafe.SliceData(p))), uintptr(len(p))))
}

func hostRead(fd int, p []byte) int64 {
	return result2(syscall_syscall(libc_read_trampoline_addr, uintptr(fd), uintptr(unsafe.Pointer(unsafe.SliceData(p))), uintptr(len(p))))
}

func hostWrite(fd int, p []byte) int64 {
	return result2(syscall_syscall(libc_write_trampoline_addr, uintptr(fd), uintptr(unsafe.Pointer(unsafe.SliceData(p))), uintptr(len(p))))
}

func hostPread(fd int, p []byte, off int64) int64 {
	return result2(syscall_syscall6(libc_pread_trampoline_addr, uintptr(fd), uintptr(unsafe.Pointer(unsafe.SliceData(p))), uintptr(len(p)), uintptr(off), 0, 0))
}

func hostPwrite(fd int, p []byte, off int64) int64 {
	return result2(syscall_syscall6(libc_pwrite_trampoline_addr, uintptr(fd), uintptr(unsafe.Pointer(unsafe.SliceData(p))), uintptr(len(p)), uintptr(off), 0, 0))
}

func result2(r, _ uintptr, e syscall.Errno) int64 {
	return result(r, e)
}

// hostVec does readv, writev, preadv or pwritev. off < 0: at the file
// position. now: the call cannot wait (the file descriptor is not
// blocking), so the Go scheduler gets no notice of it.
func hostVec(fd int, iov []iovec, off int64, write, now bool) int64 {
	p := unsafe.Pointer(unsafe.SliceData(iov))
	if off < 0 {
		fn := libc_readv_trampoline_addr
		if write {
			fn = libc_writev_trampoline_addr
		}
		if now {
			return result2(syscall_rawSyscall(fn, uintptr(fd), uintptr(p), uintptr(len(iov))))
		}
		return result2(syscall_syscall(fn, uintptr(fd), uintptr(p), uintptr(len(iov))))
	}
	fn := libc_preadv_trampoline_addr
	if write {
		fn = libc_pwritev_trampoline_addr
	}
	return result2(syscall_syscall6(fn, uintptr(fd), uintptr(p), uintptr(len(iov)), uintptr(off), 0, 0))
}

// hostMsg does sendmsg or recvmsg. control is the control buffer, or nil.
// It returns the result, and for recvmsg the length of the control data
// and the flags of the message.
//
// iov and control are not on a stack: the message header has their
// addresses as integers.
//
// now: the call cannot wait, so the Go scheduler gets no notice of it.
func hostMsg(send bool, fd int, iov []iovec, control []byte, flags int, now bool) (int64, uint32, int32) {
	h := hostMsghdr{
		iov:        uintptr(unsafe.Pointer(unsafe.SliceData(iov))),
		iovlen:     int32(len(iov)),
		control:    uintptr(unsafe.Pointer(unsafe.SliceData(control))),
		controllen: uint32(len(control)),
	}
	fn := libc_recvmsg_trampoline_addr
	if send {
		fn = libc_sendmsg_trampoline_addr
	}
	call := syscall_syscall
	if now {
		call = syscall_rawSyscall
	}
	r := result2(call(fn, uintptr(fd), uintptr(unsafe.Pointer(&h)), uintptr(flags)))
	runtime.KeepAlive(iov)
	runtime.KeepAlive(control)
	return r, h.controllen, h.flags
}

// hostKeventCall does kevent. timeout nil: no limit. It returns the number
// of events, or -1 and the error of the host.
func hostKeventCall(kq int, changes, events []hostKevent, timeout *hostTimespec) (int, syscall.Errno) {
	cp, ep := unsafe.Pointer(unsafe.SliceData(changes)), unsafe.Pointer(unsafe.SliceData(events))
	if len(events) == 0 {
		// A change only: the call does not wait.
		r, _, e := syscall_rawSyscall6(libc_kevent_trampoline_addr, uintptr(kq), uintptr(cp), uintptr(len(changes)), 0, 0, 0)
		return int(int32(r)), e
	}
	r, _, e := syscall_syscall6(libc_kevent_trampoline_addr, uintptr(kq), uintptr(cp), uintptr(len(changes)), uintptr(ep), uintptr(len(events)), uintptr(unsafe.Pointer(timeout)))
	return int(int32(r)), e
}

// hostPollIn waits until fd is ready for a read.
func hostPollIn(fd int) int64 {
	p := struct {
		fd      int32
		events  int16
		revents int16
	}{fd: int32(fd), events: 1 /* POLLIN */}
	return result2(syscall_syscall(libc_poll_trampoline_addr, uintptr(unsafe.Pointer(&p)), 1, ^uintptr(0)))
}

// hostFcntlPtr does fcntl with a pointer argument.
func hostFcntlPtr(fd int, cmd int, arg unsafe.Pointer) int64 {
	return result2(syscall_syscall(libc_fcntl_trampoline_addr, uintptr(fd), uintptr(cmd), uintptr(arg)))
}

// hostPunchHole does fcntl(F_PUNCHHOLE).
func hostPunchHole(fd int, off, length int64) int64 {
	hole := struct {
		flags    uint32
		reserved uint32
		offset   int64
		length   int64
	}{offset: off, length: length}
	const fPunchHole = 99
	return hostFcntlPtr(fd, fPunchHole, unsafe.Pointer(&hole))
}

// sockaddrUn is struct sockaddr_un of the host.
type sockaddrUn struct {
	len    uint8
	family uint8
	path   [104]byte
}

func hostBind(fd int, sa *sockaddrUn) int64 {
	return result2(syscall_syscall(libc_bind_trampoline_addr, uintptr(fd), uintptr(unsafe.Pointer(sa)), unsafe.Sizeof(*sa)))
}

func hostConnect(fd int, sa *sockaddrUn) int64 {
	return result2(syscall_syscall(libc_connect_trampoline_addr, uintptr(fd), uintptr(unsafe.Pointer(sa)), unsafe.Sizeof(*sa)))
}

func hostAccept(fd int) int64 {
	return result2(syscall_syscall(libc_accept_trampoline_addr, uintptr(fd), 0, 0))
}

// hostSockFamily returns the address family of the name of a socket, or -1.
func hostSockFamily(fd int) int {
	var ss [128]byte
	n := uint32(len(ss))
	if _, _, e := syscall_rawSyscall(libc_getsockname_trampoline_addr, uintptr(fd), uintptr(unsafe.Pointer(&ss[0])), uintptr(unsafe.Pointer(&n))); e != 0 {
		return -1
	}
	return int(ss[1])
}

// hostGetsockoptInt gets an option of level SOL_SOCKET.
func hostGetsockoptInt(fd int, opt int) (int32, syscall.Errno) {
	const solSocket = 0xffff
	var v int32
	n := uint32(4)
	_, _, e := syscall_rawSyscall6(libc_getsockopt_trampoline_addr, uintptr(fd), solSocket, uintptr(opt), uintptr(unsafe.Pointer(&v)), uintptr(unsafe.Pointer(&n)), 0)
	return v, e
}

// clearRestart removes SA_RESTART from the action of the signal, so that
// the signal stops a host function that waits.
func clearRestart(sig int) bool {
	var act struct {
		handler uintptr
		mask    uint32
		flags   int32
	}
	if _, _, e := syscall_rawSyscall(libc_sigaction_trampoline_addr, uintptr(sig), 0, uintptr(unsafe.Pointer(&act))); e != 0 {
		return false
	}
	// 0 is SIG_DFL and 1 is SIG_IGN: the Go runtime has no handler.
	if act.handler <= 1 {
		return false
	}
	const saRestart = 0x2
	act.flags &^= saRestart
	_, _, e := syscall_rawSyscall(libc_sigaction_trampoline_addr, uintptr(sig), uintptr(unsafe.Pointer(&act)), 0)
	return e == 0
}

func pthreadSelf() uintptr {
	r, _, _ := syscall_rawSyscall(libc_pthread_self_trampoline_addr, 0, 0, 0)
	return r
}

func pthreadKill(thread uintptr, sig int) {
	syscall_rawSyscall(libc_pthread_kill_trampoline_addr, thread, uintptr(sig), 0)
}

// setInteractiveQoS gives the calling thread the QoS class of threads that
// the user waits for, so that the host runs it on a performance core.
func setInteractiveQoS() {
	const qosClassUserInteractive = 0x21
	syscall_rawSyscall(libc_pthread_set_qos_class_self_np_trampoline_addr, qosClassUserInteractive, 0, 0)
}

func schedYield() {
	syscall_rawSyscall(libc_sched_yield_trampoline_addr, 0, 0, 0)
}

// osSyncWait waits while *addr is val, for at most ns nanoseconds (0: no
// limit), until a wake or a signal. shared: the word is in memory that
// another process can have. It returns the error of the host, or 0.
func osSyncWait(addr *uint32, val uint32, shared bool, ns uint64) syscall.Errno {
	var flags uintptr
	if shared {
		flags = 1 // OS_SYNC_WAIT_ON_ADDRESS_SHARED
	}
	if ns == 0 {
		_, _, e := syscall_syscall6(libc_os_sync_wait_on_address_trampoline_addr, uintptr(unsafe.Pointer(addr)), uintptr(val), 4, flags, 0, 0)
		return e
	}
	const osClockMachAbsoluteTime = 32
	_, _, e := syscall_syscall6(libc_os_sync_wait_on_address_with_timeout_trampoline_addr, uintptr(unsafe.Pointer(addr)), uintptr(val), 4, flags, osClockMachAbsoluteTime, uintptr(ns))
	return e
}

// osSyncWake wakes one thread, or all threads, that wait on addr. It
// returns false if no thread waited.
func osSyncWake(addr *uint32, shared, all bool) bool {
	var flags uintptr
	if shared {
		flags = 1 // OS_SYNC_WAKE_BY_ADDRESS_SHARED
	}
	fn := libc_os_sync_wake_by_address_any_trampoline_addr
	if all {
		fn = libc_os_sync_wake_by_address_all_trampoline_addr
	}
	_, _, e := syscall_rawSyscall(fn, uintptr(unsafe.Pointer(addr)), 4, flags)
	return e == 0
}

var libc_read_trampoline_addr uintptr

//go:cgo_import_dynamic libc_read read "/usr/lib/libSystem.B.dylib"

var libc_write_trampoline_addr uintptr

//go:cgo_import_dynamic libc_write write "/usr/lib/libSystem.B.dylib"

var libc_pread_trampoline_addr uintptr

//go:cgo_import_dynamic libc_pread pread "/usr/lib/libSystem.B.dylib"

var libc_pwrite_trampoline_addr uintptr

//go:cgo_import_dynamic libc_pwrite pwrite "/usr/lib/libSystem.B.dylib"

var libc_readv_trampoline_addr uintptr

//go:cgo_import_dynamic libc_readv readv "/usr/lib/libSystem.B.dylib"

var libc_writev_trampoline_addr uintptr

//go:cgo_import_dynamic libc_writev writev "/usr/lib/libSystem.B.dylib"

var libc_preadv_trampoline_addr uintptr

//go:cgo_import_dynamic libc_preadv preadv "/usr/lib/libSystem.B.dylib"

var libc_pwritev_trampoline_addr uintptr

//go:cgo_import_dynamic libc_pwritev pwritev "/usr/lib/libSystem.B.dylib"

var libc_sendmsg_trampoline_addr uintptr

//go:cgo_import_dynamic libc_sendmsg sendmsg "/usr/lib/libSystem.B.dylib"

var libc_recvmsg_trampoline_addr uintptr

//go:cgo_import_dynamic libc_recvmsg recvmsg "/usr/lib/libSystem.B.dylib"

var libc_kevent_trampoline_addr uintptr

//go:cgo_import_dynamic libc_kevent kevent "/usr/lib/libSystem.B.dylib"

var libc_fcntl_trampoline_addr uintptr

//go:cgo_import_dynamic libc_fcntl fcntl "/usr/lib/libSystem.B.dylib"

var libc_sigaction_trampoline_addr uintptr

//go:cgo_import_dynamic libc_sigaction sigaction "/usr/lib/libSystem.B.dylib"

var libc_pthread_self_trampoline_addr uintptr

//go:cgo_import_dynamic libc_pthread_self pthread_self "/usr/lib/libSystem.B.dylib"

var libc_pthread_kill_trampoline_addr uintptr

//go:cgo_import_dynamic libc_pthread_kill pthread_kill "/usr/lib/libSystem.B.dylib"

var libc_pthread_set_qos_class_self_np_trampoline_addr uintptr

//go:cgo_import_dynamic libc_pthread_set_qos_class_self_np pthread_set_qos_class_self_np "/usr/lib/libSystem.B.dylib"

var libc_os_sync_wait_on_address_trampoline_addr uintptr

//go:cgo_import_dynamic libc_os_sync_wait_on_address os_sync_wait_on_address "/usr/lib/libSystem.B.dylib"

var libc_os_sync_wait_on_address_with_timeout_trampoline_addr uintptr

//go:cgo_import_dynamic libc_os_sync_wait_on_address_with_timeout os_sync_wait_on_address_with_timeout "/usr/lib/libSystem.B.dylib"

var libc_os_sync_wake_by_address_any_trampoline_addr uintptr

//go:cgo_import_dynamic libc_os_sync_wake_by_address_any os_sync_wake_by_address_any "/usr/lib/libSystem.B.dylib"

var libc_os_sync_wake_by_address_all_trampoline_addr uintptr

//go:cgo_import_dynamic libc_os_sync_wake_by_address_all os_sync_wake_by_address_all "/usr/lib/libSystem.B.dylib"

var libc_sched_yield_trampoline_addr uintptr

//go:cgo_import_dynamic libc_sched_yield sched_yield "/usr/lib/libSystem.B.dylib"

var libc_poll_trampoline_addr uintptr

//go:cgo_import_dynamic libc_poll poll "/usr/lib/libSystem.B.dylib"

var libc_accept_trampoline_addr uintptr

//go:cgo_import_dynamic libc_accept accept "/usr/lib/libSystem.B.dylib"

var libc_connect_trampoline_addr uintptr

//go:cgo_import_dynamic libc_connect connect "/usr/lib/libSystem.B.dylib"

var libc_bind_trampoline_addr uintptr

//go:cgo_import_dynamic libc_bind bind "/usr/lib/libSystem.B.dylib"

var libc_getsockopt_trampoline_addr uintptr

//go:cgo_import_dynamic libc_getsockopt getsockopt "/usr/lib/libSystem.B.dylib"

var libc_getsockname_trampoline_addr uintptr

//go:cgo_import_dynamic libc_getsockname getsockname "/usr/lib/libSystem.B.dylib"
