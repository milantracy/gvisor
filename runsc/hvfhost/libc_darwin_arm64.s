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

#include "textflag.h"

// A trampoline for each function of libSystem that this package calls, and a
// variable that has the address of the trampoline.

TEXT libc_read_trampoline<>(SB),NOSPLIT,$0-0
	JMP	libc_read(SB)
GLOBL	·libc_read_trampoline_addr(SB), RODATA, $8
DATA	·libc_read_trampoline_addr(SB)/8, $libc_read_trampoline<>(SB)

TEXT libc_write_trampoline<>(SB),NOSPLIT,$0-0
	JMP	libc_write(SB)
GLOBL	·libc_write_trampoline_addr(SB), RODATA, $8
DATA	·libc_write_trampoline_addr(SB)/8, $libc_write_trampoline<>(SB)

TEXT libc_pread_trampoline<>(SB),NOSPLIT,$0-0
	JMP	libc_pread(SB)
GLOBL	·libc_pread_trampoline_addr(SB), RODATA, $8
DATA	·libc_pread_trampoline_addr(SB)/8, $libc_pread_trampoline<>(SB)

TEXT libc_pwrite_trampoline<>(SB),NOSPLIT,$0-0
	JMP	libc_pwrite(SB)
GLOBL	·libc_pwrite_trampoline_addr(SB), RODATA, $8
DATA	·libc_pwrite_trampoline_addr(SB)/8, $libc_pwrite_trampoline<>(SB)

TEXT libc_readv_trampoline<>(SB),NOSPLIT,$0-0
	JMP	libc_readv(SB)
GLOBL	·libc_readv_trampoline_addr(SB), RODATA, $8
DATA	·libc_readv_trampoline_addr(SB)/8, $libc_readv_trampoline<>(SB)

TEXT libc_writev_trampoline<>(SB),NOSPLIT,$0-0
	JMP	libc_writev(SB)
GLOBL	·libc_writev_trampoline_addr(SB), RODATA, $8
DATA	·libc_writev_trampoline_addr(SB)/8, $libc_writev_trampoline<>(SB)

TEXT libc_preadv_trampoline<>(SB),NOSPLIT,$0-0
	JMP	libc_preadv(SB)
GLOBL	·libc_preadv_trampoline_addr(SB), RODATA, $8
DATA	·libc_preadv_trampoline_addr(SB)/8, $libc_preadv_trampoline<>(SB)

TEXT libc_pwritev_trampoline<>(SB),NOSPLIT,$0-0
	JMP	libc_pwritev(SB)
GLOBL	·libc_pwritev_trampoline_addr(SB), RODATA, $8
DATA	·libc_pwritev_trampoline_addr(SB)/8, $libc_pwritev_trampoline<>(SB)

TEXT libc_sendmsg_trampoline<>(SB),NOSPLIT,$0-0
	JMP	libc_sendmsg(SB)
GLOBL	·libc_sendmsg_trampoline_addr(SB), RODATA, $8
DATA	·libc_sendmsg_trampoline_addr(SB)/8, $libc_sendmsg_trampoline<>(SB)

TEXT libc_recvmsg_trampoline<>(SB),NOSPLIT,$0-0
	JMP	libc_recvmsg(SB)
GLOBL	·libc_recvmsg_trampoline_addr(SB), RODATA, $8
DATA	·libc_recvmsg_trampoline_addr(SB)/8, $libc_recvmsg_trampoline<>(SB)

TEXT libc_kevent_trampoline<>(SB),NOSPLIT,$0-0
	JMP	libc_kevent(SB)
GLOBL	·libc_kevent_trampoline_addr(SB), RODATA, $8
DATA	·libc_kevent_trampoline_addr(SB)/8, $libc_kevent_trampoline<>(SB)

TEXT libc_fcntl_trampoline<>(SB),NOSPLIT,$0-0
	JMP	libc_fcntl(SB)
GLOBL	·libc_fcntl_trampoline_addr(SB), RODATA, $8
DATA	·libc_fcntl_trampoline_addr(SB)/8, $libc_fcntl_trampoline<>(SB)

TEXT libc_sigaction_trampoline<>(SB),NOSPLIT,$0-0
	JMP	libc_sigaction(SB)
GLOBL	·libc_sigaction_trampoline_addr(SB), RODATA, $8
DATA	·libc_sigaction_trampoline_addr(SB)/8, $libc_sigaction_trampoline<>(SB)

TEXT libc_pthread_self_trampoline<>(SB),NOSPLIT,$0-0
	JMP	libc_pthread_self(SB)
GLOBL	·libc_pthread_self_trampoline_addr(SB), RODATA, $8
DATA	·libc_pthread_self_trampoline_addr(SB)/8, $libc_pthread_self_trampoline<>(SB)

TEXT libc_pthread_kill_trampoline<>(SB),NOSPLIT,$0-0
	JMP	libc_pthread_kill(SB)
GLOBL	·libc_pthread_kill_trampoline_addr(SB), RODATA, $8
DATA	·libc_pthread_kill_trampoline_addr(SB)/8, $libc_pthread_kill_trampoline<>(SB)

TEXT libc_pthread_set_qos_class_self_np_trampoline<>(SB),NOSPLIT,$0-0
	JMP	libc_pthread_set_qos_class_self_np(SB)
GLOBL	·libc_pthread_set_qos_class_self_np_trampoline_addr(SB), RODATA, $8
DATA	·libc_pthread_set_qos_class_self_np_trampoline_addr(SB)/8, $libc_pthread_set_qos_class_self_np_trampoline<>(SB)

TEXT libc_os_sync_wait_on_address_trampoline<>(SB),NOSPLIT,$0-0
	JMP	libc_os_sync_wait_on_address(SB)
GLOBL	·libc_os_sync_wait_on_address_trampoline_addr(SB), RODATA, $8
DATA	·libc_os_sync_wait_on_address_trampoline_addr(SB)/8, $libc_os_sync_wait_on_address_trampoline<>(SB)

TEXT libc_os_sync_wait_on_address_with_timeout_trampoline<>(SB),NOSPLIT,$0-0
	JMP	libc_os_sync_wait_on_address_with_timeout(SB)
GLOBL	·libc_os_sync_wait_on_address_with_timeout_trampoline_addr(SB), RODATA, $8
DATA	·libc_os_sync_wait_on_address_with_timeout_trampoline_addr(SB)/8, $libc_os_sync_wait_on_address_with_timeout_trampoline<>(SB)

TEXT libc_os_sync_wake_by_address_any_trampoline<>(SB),NOSPLIT,$0-0
	JMP	libc_os_sync_wake_by_address_any(SB)
GLOBL	·libc_os_sync_wake_by_address_any_trampoline_addr(SB), RODATA, $8
DATA	·libc_os_sync_wake_by_address_any_trampoline_addr(SB)/8, $libc_os_sync_wake_by_address_any_trampoline<>(SB)

TEXT libc_os_sync_wake_by_address_all_trampoline<>(SB),NOSPLIT,$0-0
	JMP	libc_os_sync_wake_by_address_all(SB)
GLOBL	·libc_os_sync_wake_by_address_all_trampoline_addr(SB), RODATA, $8
DATA	·libc_os_sync_wake_by_address_all_trampoline_addr(SB)/8, $libc_os_sync_wake_by_address_all_trampoline<>(SB)

TEXT libc_sched_yield_trampoline<>(SB),NOSPLIT,$0-0
	JMP	libc_sched_yield(SB)
GLOBL	·libc_sched_yield_trampoline_addr(SB), RODATA, $8
DATA	·libc_sched_yield_trampoline_addr(SB)/8, $libc_sched_yield_trampoline<>(SB)

TEXT libc_poll_trampoline<>(SB),NOSPLIT,$0-0
	JMP	libc_poll(SB)
GLOBL	·libc_poll_trampoline_addr(SB), RODATA, $8
DATA	·libc_poll_trampoline_addr(SB)/8, $libc_poll_trampoline<>(SB)

TEXT libc_accept_trampoline<>(SB),NOSPLIT,$0-0
	JMP	libc_accept(SB)
GLOBL	·libc_accept_trampoline_addr(SB), RODATA, $8
DATA	·libc_accept_trampoline_addr(SB)/8, $libc_accept_trampoline<>(SB)

TEXT libc_connect_trampoline<>(SB),NOSPLIT,$0-0
	JMP	libc_connect(SB)
GLOBL	·libc_connect_trampoline_addr(SB), RODATA, $8
DATA	·libc_connect_trampoline_addr(SB)/8, $libc_connect_trampoline<>(SB)

TEXT libc_bind_trampoline<>(SB),NOSPLIT,$0-0
	JMP	libc_bind(SB)
GLOBL	·libc_bind_trampoline_addr(SB), RODATA, $8
DATA	·libc_bind_trampoline_addr(SB)/8, $libc_bind_trampoline<>(SB)

TEXT libc_getsockopt_trampoline<>(SB),NOSPLIT,$0-0
	JMP	libc_getsockopt(SB)
GLOBL	·libc_getsockopt_trampoline_addr(SB), RODATA, $8
DATA	·libc_getsockopt_trampoline_addr(SB)/8, $libc_getsockopt_trampoline<>(SB)

TEXT libc_getsockname_trampoline<>(SB),NOSPLIT,$0-0
	JMP	libc_getsockname(SB)
GLOBL	·libc_getsockname_trampoline_addr(SB), RODATA, $8
DATA	·libc_getsockname_trampoline_addr(SB)/8, $libc_getsockname_trampoline<>(SB)
