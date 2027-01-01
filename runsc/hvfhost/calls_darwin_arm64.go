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

// The calls of the host kernel that the Seatbelt profile of this process
// allows: the calls of this package, of the Go runtime and of
// Hypervisor.framework. The host kernel does not ask Seatbelt about some
// calls, for example close and ioctl, and a profile cannot deny them. The
// numbers are the numbers of the host kernel for arm64.

// unixCalls are the system calls (SYS_* in <sys/syscall.h>).
var unixCalls = []int{
	1,   // exit
	3,   // read
	4,   // write
	6,   // close
	20,  // getpid
	27,  // recvmsg
	28,  // sendmsg
	30,  // accept
	32,  // getsockname
	39,  // getppid
	42,  // pipe
	46,  // sigaction
	48,  // sigprocmask
	53,  // sigaltstack
	54,  // ioctl
	73,  // munmap
	74,  // mprotect
	75,  // madvise
	92,  // fcntl
	95,  // fsync
	97,  // socket
	104, // bind
	106, // listen
	116, // gettimeofday
	118, // getsockopt
	120, // readv
	121, // writev
	134, // shutdown
	135, // socketpair
	153, // pread
	154, // pwrite
	184, // sigreturn
	187, // fdatasync
	194, // getrlimit
	197, // mmap
	199, // lseek
	201, // ftruncate
	202, // sysctl
	203, // mlock
	230, // poll
	301, // psynch_mutexwait
	302, // psynch_mutexdrop
	304, // psynch_cvsignal
	305, // psynch_cvwait
	312, // psynch_cvclrprepost
	328, // __pthread_kill
	329, // __pthread_sigmask
	333, // __pthread_canceled
	334, // __semwait_signal
	339, // fstat64
	346, // fstatfs64
	360, // bsdthread_create
	361, // bsdthread_terminate
	362, // kqueue
	363, // kevent
	372, // thread_selfid
	463, // openat
	466, // faccessat
	470, // fstatat64
	478, // bsdthread_ctl
	500, // getentropy
	515, // ulock_wait
	516, // ulock_wake
	540, // preadv
	541, // pwritev
	544, // ulock_wait2
}

// machTraps are the Mach traps.
var machTraps = []int{
	10, // _kernelrpc_mach_vm_allocate_trap
	12, // _kernelrpc_mach_vm_deallocate_trap
	14, // _kernelrpc_mach_vm_protect_trap
	15, // _kernelrpc_mach_vm_map_trap
	18, // _kernelrpc_mach_port_deallocate_trap
	24, // _kernelrpc_mach_port_construct_trap
	26, // mach_reply_port
	47, // mach_msg2_trap
	50, // thread_get_special_reply_port
	59, // swtch_pri
	60, // swtch
	61, // thread_switch
}

// migRoutines are the MIG routines of the host kernel, with the numbers
// that Seatbelt gives them in its log.
var migRoutines = []int{
	315, // One call for each start of the process.
}
