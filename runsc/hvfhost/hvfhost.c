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

// gvisor_hvf_host runs the Linux build of the Sentry at EL1 of a
// Hypervisor.framework virtual machine, with all memory of the Sentry in
// the virtual machine. The application of the Sentry runs at EL0 of the
// same virtual machine.
//
// This program is a small Linux process layer. The Sentry has a 48-bit
// address space with 4 KiB pages. This program makes the stage-1 page
// tables of the Sentry, and gives pages from the guest RAM when the Sentry
// touches them. An SVC of the Sentry goes to the EL1 vector, which exits
// with HVC, and this program does the system call on the host. Each thread
// of the Sentry is a host thread with its own vCPU.
//
// Environment:
//   HVF_TRACE=FILE  write each system call to FILE.
//   HVF_STATS=1     write the counters of this program at the end.
//   HVF_KEEP_RAM=1  do not give memory of the guest RAM back to the host.
//   HVF_RAM_DEBUG=1 stop at an access to memory that went back to the host.
//
// Usage: gvisor_hvf_host ELF [ARG...]

#include <errno.h>
#include <fcntl.h>
#include <mach/mach_time.h>
#include <os/os_sync_wait_on_address.h>
#include <poll.h>
#include <signal.h>
#include <stdatomic.h>
#include <stdbool.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/ioctl.h>
#include <sys/event.h>
#include <sys/mman.h>
#include <sys/mount.h>
#include <sys/param.h>
#include <sys/random.h>
#include <sys/resource.h>
#include <sys/socket.h>
#include <sys/stat.h>
#include <sys/time.h>
#include <sys/uio.h>
#include <sys/sysctl.h>
#include <sys/un.h>
#include <termios.h>
#include <time.h>
#include <unistd.h>

#include <Hypervisor/Hypervisor.h>
#include <pthread.h>
#include <stdint.h>
#include <sys/qos.h>

// ---- Support for Hypervisor.framework.

// Exception classes of ESR_ELx.
#define EC_HVC64 0x16
#define ESR_EC(esr) (((esr) >> 26) & 0x3f)

static const char* probe_strerror(hv_return_t r) {
  switch (r) {
    case HV_SUCCESS: return "HV_SUCCESS";
    case HV_ERROR: return "HV_ERROR";
    case HV_BUSY: return "HV_BUSY";
    case HV_BAD_ARGUMENT: return "HV_BAD_ARGUMENT";
    case HV_NO_RESOURCES: return "HV_NO_RESOURCES";
    case HV_NO_DEVICE: return "HV_NO_DEVICE";
    case HV_DENIED: return "HV_DENIED";
    case HV_UNSUPPORTED: return "HV_UNSUPPORTED";
  }
  static __thread char buf[16];
  snprintf(buf, sizeof(buf), "0x%x", (unsigned)r);
  return buf;
}

__attribute__((noreturn)) static void probe_die(const char* what, hv_return_t r, const char* file, int line) {
  fprintf(stderr, "%s:%d: %s failed: %s\n", file, line, what,
          probe_strerror(r));
  exit(1);
}

#define CHECK(expr)                                                       \
  do {                                                                    \
    hv_return_t _r = (expr);                                              \
    if (_r != HV_SUCCESS) probe_die(#expr, _r, __FILE__, __LINE__);       \
  } while (0)

// Runs fn on a new thread with QoS USER_INTERACTIVE and returns it.
struct spawn_args {
  void* (*fn)(void*);
  void* arg;
};

static void* spawn_trampoline(void* p) {
  struct spawn_args a = *(struct spawn_args*)p;
  free(p);
  pthread_set_qos_class_self_np(QOS_CLASS_USER_INTERACTIVE, 0);
  return a.fn(a.arg);
}

static pthread_t probe_spawn(void* (*fn)(void*), void* arg) {
  struct spawn_args* a = malloc(sizeof(*a));
  a->fn = fn;
  a->arg = arg;
  pthread_t t;
  if (pthread_create(&t, NULL, spawn_trampoline, a) != 0) {
    perror("pthread_create");
    exit(1);
  }
  return t;
}

// The values of the system registers of a new vCPU, before vcpu_setup
// changes them.
#define GUEST_BASE 0x10000000ULL
#define GUEST_SIZE (1ULL << 20)
#define GUEST_PT_OFF 0x0000
#define GUEST_VEC_OFF 0x4000

struct sysreg_init {
  hv_sys_reg_t reg;
  uint64_t value;
};

static void probe_vcpu_reset(hv_vcpu_t vcpu, uint64_t entry) {
  // SCTLR_EL1: legacy RES1 bits (11, 20, 22, 23, 28, 29) plus M, C, I.
  const uint64_t sctlr = 0x30D00800ULL | (1 << 0) | (1 << 2) | (1 << 12);
  // TCR_EL1: T0SZ=32, IRGN0/ORGN0=WBWA, SH0=inner, TG0=4K, EPD1=1, TG1=4K,
  // IPS=32 bits.
  const uint64_t tcr = 32ULL | (1ULL << 8) | (1ULL << 10) | (3ULL << 12) |
                       (0ULL << 14) | (1ULL << 23) | (2ULL << 30);
  const uint64_t spsr_el1h = 0x3c5;  // EL1h, DAIF masked.

  const struct sysreg_init regs[] = {
      {HV_SYS_REG_SCTLR_EL1, sctlr},
      {HV_SYS_REG_CPACR_EL1, 3ULL << 20},  // FPEN=0b11: no FP/SIMD trap.
      {HV_SYS_REG_TTBR0_EL1, GUEST_BASE + GUEST_PT_OFF},
      {HV_SYS_REG_TTBR1_EL1, 0},
      {HV_SYS_REG_TCR_EL1, tcr},
      {HV_SYS_REG_MAIR_EL1, 0xff},  // attr0 Normal WB, attr1 Device-nGnRnE.
      {HV_SYS_REG_AMAIR_EL1, 0},
      {HV_SYS_REG_VBAR_EL1, GUEST_BASE + GUEST_VEC_OFF},
      {HV_SYS_REG_SP_EL0, 0},
      {HV_SYS_REG_SP_EL1, GUEST_BASE + GUEST_SIZE - 0x10},
      {HV_SYS_REG_ELR_EL1, 0},
      {HV_SYS_REG_SPSR_EL1, 0},
      {HV_SYS_REG_ESR_EL1, 0},
      {HV_SYS_REG_FAR_EL1, 0},
      {HV_SYS_REG_PAR_EL1, 0},
      {HV_SYS_REG_AFSR0_EL1, 0},
      {HV_SYS_REG_AFSR1_EL1, 0},
      {HV_SYS_REG_CONTEXTIDR_EL1, 0},
      {HV_SYS_REG_TPIDR_EL1, 0},
      {HV_SYS_REG_TPIDR_EL0, 0},
      {HV_SYS_REG_TPIDRRO_EL0, 0},
      {HV_SYS_REG_CNTKCTL_EL1, 0},
      {HV_SYS_REG_CNTV_CTL_EL0, 0},  // VTimer disabled.
      {HV_SYS_REG_CNTV_CVAL_EL0, 0},
      {HV_SYS_REG_CSSELR_EL1, 0},
      {HV_SYS_REG_MDSCR_EL1, 0},
      {HV_SYS_REG_MDCCINT_EL1, 0},
      {HV_SYS_REG_APIAKEYLO_EL1, 0},
      {HV_SYS_REG_APIAKEYHI_EL1, 0},
      {HV_SYS_REG_APIBKEYLO_EL1, 0},
      {HV_SYS_REG_APIBKEYHI_EL1, 0},
      {HV_SYS_REG_APDAKEYLO_EL1, 0},
      {HV_SYS_REG_APDAKEYHI_EL1, 0},
      {HV_SYS_REG_APDBKEYLO_EL1, 0},
      {HV_SYS_REG_APDBKEYHI_EL1, 0},
      {HV_SYS_REG_APGAKEYLO_EL1, 0},
      {HV_SYS_REG_APGAKEYHI_EL1, 0},
  };
  for (size_t i = 0; i < sizeof(regs) / sizeof(regs[0]); i++) {
    hv_return_t r = hv_vcpu_set_sys_reg(vcpu, regs[i].reg, regs[i].value);
    if (r != HV_SUCCESS) {
      fprintf(stderr, "set_sys_reg(0x%x) failed: 0x%x\n", regs[i].reg,
              (unsigned)r);
      exit(1);
    }
  }

  // Hardware breakpoints and watchpoints: clear every implemented one.
  // HV_SYS_REG_DBG{B,W}{V,C}Rn_EL1 are spaced 8 apart starting at 0x8004.
  for (int n = 0; n < 16; n++) {
    for (int k = 0; k < 4; k++) {
      hv_sys_reg_t reg = (hv_sys_reg_t)(0x8004 + n * 8 + k);
      (void)hv_vcpu_set_sys_reg(vcpu, reg, 0);  // Unimplemented ones fail.
    }
  }

  for (int i = 0; i <= 30; i++) {
    CHECK(hv_vcpu_set_reg(vcpu, (hv_reg_t)(HV_REG_X0 + i), 0));
  }
  hv_simd_fp_uchar16_t zero = {0};
  for (int i = 0; i < 32; i++) {
    CHECK(hv_vcpu_set_simd_fp_reg(vcpu, (hv_simd_fp_reg_t)(HV_SIMD_FP_REG_Q0 + i),
                                  zero));
  }
  CHECK(hv_vcpu_set_reg(vcpu, HV_REG_FPCR, 0));
  CHECK(hv_vcpu_set_reg(vcpu, HV_REG_FPSR, 0));
  CHECK(hv_vcpu_set_reg(vcpu, HV_REG_CPSR, spsr_el1h));
  CHECK(hv_vcpu_set_reg(vcpu, HV_REG_PC, entry));
  CHECK(hv_vcpu_set_vtimer_mask(vcpu, true));
  CHECK(hv_vcpu_set_trap_debug_exceptions(vcpu, false));
}

// ---- Layout.

#define PAGE 0x1000ULL
#define RAM_SIZE (16ULL << 30)             // Guest RAM at IPA 0: the page pool.
#define TASK_SIZE (1ULL << 48)             // The address space of the program.
#define STACK_TOP 0x0000fffff0000000ULL
#define STACK_SIZE (8ULL << 20)
#define SYS_VA 0xfffffff000000000ULL       // Vectors, for EL1 only (TTBR1).
#define STUB_VA (SYS_VA + PAGE)
#define STUB_SIGRET 0x0                    // "mov x8, #139; svc #0"
#define STUB_FLUSH 0x10                    // "tlbi vmalle1is; dsb ish; isb; hvc"
#define HVC_FLUSHED 0x1f0
#define UPPER_BASE (SYS_VA + 0x100000)     // Pages of the program for EL1 (hvf_map_upper).
#define UPPER_END (SYS_VA + (1ULL << 30))

// System calls that only this layer has. A Sentry platform uses them to run
// an application at EL0.
//
// hvf_map_upper(addr, len, exec): maps the pages of [addr, addr+len) at a
// second address in the upper half, for EL1 only, and returns that address.
// The upper half does not change when the program changes TTBR0_EL1.
//
// hvf_translate(addr, n, out): writes the guest-physical addresses of n
// pages from addr to the array out.
//
// hvf_alloc_contig(len): maps len bytes of new memory whose
// guest-physical pages are adjacent, and returns the address.
enum { L_hvf_map_upper = 1000, L_hvf_translate = 1001, L_hvf_alloc_contig = 1002 };

static uint8_t* ram;
static FILE* trace;

// Linux arm64 system call numbers.
enum {
  L_getcwd = 17, L_eventfd2 = 19, L_epoll_create1 = 20, L_epoll_ctl = 21,
  L_epoll_pwait = 22, L_dup = 23, L_dup3 = 24, L_fcntl = 25, L_ioctl = 29,
  L_ftruncate = 46, L_fallocate = 47, L_fsync = 82, L_fdatasync = 83, L_faccessat = 48, L_chdir = 49,
  L_openat = 56, L_close = 57, L_pipe2 = 59, L_getdents64 = 61, L_lseek = 62,
  L_read = 63, L_write = 64, L_readv = 65, L_writev = 66, L_pread64 = 67,
  L_pwrite64 = 68, L_ppoll = 73, L_readlinkat = 78, L_newfstatat = 79,
  L_fstat = 80, L_capget = 90, L_capset = 91, L_exit = 93, L_exit_group = 94,
  L_set_tid_address = 96, L_futex = 98, L_set_robust_list = 99,
  L_nanosleep = 101, L_clock_gettime = 113, L_clock_getres = 114,
  L_sched_getaffinity = 123, L_sched_yield = 124, L_kill = 129,
  L_tgkill = 131, L_sigaltstack = 132, L_rt_sigaction = 134,
  L_rt_sigprocmask = 135, L_rt_sigreturn = 139, L_setpriority = 140,
  L_getpriority = 141, L_setsid = 157, L_uname = 160, L_getrlimit = 163,
  L_getrusage = 165, L_umask = 166, L_prctl = 167, L_gettimeofday = 169,
  L_getpid = 172, L_getppid = 173, L_getuid = 174, L_geteuid = 175,
  L_getgid = 176, L_getegid = 177, L_gettid = 178, L_sysinfo = 179,
  L_brk = 214, L_munmap = 215, L_mremap = 216, L_clone = 220, L_execve = 221,
  L_mmap = 222, L_mprotect = 226, L_mincore = 232, L_madvise = 233,
  L_socket = 198, L_socketpair = 199, L_bind = 200, L_listen = 201,
  L_accept = 202, L_connect = 203, L_getsockname = 204, L_getpeername = 205,
  L_sendto = 206, L_recvfrom = 207, L_setsockopt = 208, L_getsockopt = 209,
  L_shutdown = 210, L_sendmsg = 211, L_recvmsg = 212, L_accept4 = 242,
  L_fstatfs = 44, L_preadv = 69, L_pwritev = 70, L_preadv2 = 286, L_pwritev2 = 287,
  L_recvmmsg = 243, L_sendmmsg = 269, L_seccomp = 277, L_mseal = 462,
  L_prlimit64 = 261, L_getrandom = 278, L_memfd_create = 279,
  L_membarrier = 283, L_rseq = 293, L_faccessat2 = 439,
};
#define MAX_SYSNO 512
static _Atomic uint64_t sys_count[MAX_SYSNO];
static _Atomic uint64_t sys_unknown[MAX_SYSNO];
static _Atomic uint64_t threads_made = 1;
static _Atomic uint64_t exits_total, demand_faults, flushes, irqs_injected, unknown_total;

// Linux errno values.
#define L_EPERM 1
#define L_ENOENT 2
#define L_ESRCH 3
#define L_EINTR 4
#define L_EBADF 9
#define L_EAGAIN 11
#define L_ENOMEM 12
#define L_EFAULT 14
#define L_EEXIST 17
#define L_ENODEV 19
#define L_EINVAL 22
#define L_EFBIG 27
#define L_EMFILE 24
#define L_ENOTTY 25
#define L_ERANGE 34
#define L_ENOSYS 38
#define L_ETIMEDOUT 110

// Returns the Linux value of a host errno.
static int64_t lerr(int e) {
  if (e <= 10 || (e >= 12 && e <= 34)) return -e;
  switch (e) {
    case EDEADLK: return -35;
    case EAGAIN: return -L_EAGAIN;
    case EINPROGRESS: return -115;
    case EALREADY: return -114;
    case ENOTSOCK: return -88;
    case EDESTADDRREQ: return -89;
    case EMSGSIZE: return -90;
    case EPROTOTYPE: return -91;
    case ENOPROTOOPT: return -92;
    case EPROTONOSUPPORT: return -93;
    case ENOTSUP: return -95;
    case EOPNOTSUPP: return -95;
    case EAFNOSUPPORT: return -97;
    case EADDRINUSE: return -98;
    case EADDRNOTAVAIL: return -99;
    case ENETDOWN: return -100;
    case ENETUNREACH: return -101;
    case ECONNABORTED: return -103;
    case ECONNRESET: return -104;
    case ENOBUFS: return -105;
    case EISCONN: return -106;
    case ENOTCONN: return -107;
    case ETIMEDOUT: return -L_ETIMEDOUT;
    case ECONNREFUSED: return -111;
    case ELOOP: return -40;
    case ENAMETOOLONG: return -36;
    case ENOTEMPTY: return -39;
    case ENOSYS: return -L_ENOSYS;
    case EOVERFLOW: return -75;
    default: return -5;  // EIO
  }
}

struct l_timespec {
  int64_t sec, nsec;
};

struct gthread {
  uint64_t x[31];
  uint64_t pc, cpsr, sp, tpidr;
  uint64_t tid;
  hv_vcpu_t vcpu;
  hv_vcpu_exit_t* ex;
  pthread_t pthread;
  // Signals.
  uint64_t mask;
  _Atomic uint64_t pending;
  uint64_t alt_sp, alt_size;
  uint32_t alt_flags;
  bool irq;  // A virtual IRQ is pending for the next run.
  int ram_faults;  // Stage-2 faults in the RAM with no cause found, in a row.
  // The kqueue that the thread waits on in epoll_pwait, plus 1. 0: none.
  _Atomic int wait_kq;
};

#define MAX_THREADS 4096
static pthread_mutex_t threads_mu = PTHREAD_MUTEX_INITIALIZER;
static struct gthread* threads[MAX_THREADS];

static void* thread_main(void* arg);
static void print_stats(void);

static bool sig_ready(struct gthread* t) {
  return (atomic_load(&t->pending) & ~t->mask) != 0;
}

static uint64_t reg(hv_vcpu_t v, hv_reg_t r) {
  uint64_t x;
  CHECK(hv_vcpu_get_reg(v, r, &x));
  return x;
}
static uint64_t sysreg(hv_vcpu_t v, hv_sys_reg_t r) {
  uint64_t x;
  CHECK(hv_vcpu_get_sys_reg(v, r, &x));
  return x;
}

static void die(const char* what) {
  fprintf(stderr, "gvisor_hvf_host: %s\n", what);
  print_stats();
  exit(3);
}

// ---- Pages of the guest RAM.

static pthread_mutex_t mm_mu = PTHREAD_MUTEX_INITIALIZER;
static uint64_t pool_next = PAGE;  // Page 0 is not used.
static uint32_t* pool_free;
static size_t pool_nfree, pool_cap;
static uint64_t pool_used;

// ---- Return of guest RAM to the host.
//
// A page of the host (16 KiB) has 4 pages of the guest. When none of the 4
// has content that the guest needs, the host page goes out of the
// guest-physical address space and the host can take its memory
// (MADV_FREE_REUSABLE). Hypervisor.framework keeps the memory of a page
// that is in the guest-physical address space, and of a page that this
// process replaces with a new mapping, so these two steps are necessary.
//
// The next access of the guest to the host page is a stage-2 fault, which
// puts the host page back. Before this process or the guest uses a host
// page that the host can take, the page becomes memory of this process
// again (MADV_FREE_REUSE) with zero content. Each access of this process to
// the RAM gets its address from ram_at for that reason.

#define HPAGE 0x4000ULL
#define PG_FREE 1   // The page is in pool_free.
#define PG_PUNCH 2  // The page is in the range of the fallocate call in progress.
static uint8_t page_flags[RAM_SIZE / PAGE];  // Guarded by mm_mu.
#define HP_OUT 1       // The host page is not in the guest-physical address space.
#define HP_REUSABLE 2  // The host can take the memory of the host page.
static _Atomic uint8_t hpage_state[RAM_SIZE / HPAGE];  // Writes are guarded by ram_mu.
static pthread_mutex_t ram_mu = PTHREAD_MUTEX_INITIALIZER;
// Set if no memory goes back to the host.
static bool release_off;
// Set if a host page that the host can take has no access in this process,
// to find an access that does not use ram_at.
static bool release_debug;
static _Atomic uint64_t hpages_released, hpages_restored;

// Returns true if each guest page of host page h has one of the flags.
static bool hpage_all(uint64_t h, uint8_t flags) {
  const uint8_t* f = &page_flags[h / PAGE];
  return (f[0] & flags) && (f[1] & flags) && (f[2] & flags) && (f[3] & flags);
}

// Makes the host pages in [start, end) memory of this process again, with
// zero content. The caller has ram_mu.
static void ram_reuse_locked(uint64_t start, uint64_t end) {
  for (uint64_t h = start; h < end;) {
    if (!(hpage_state[h / HPAGE] & HP_REUSABLE)) {
      h += HPAGE;
      continue;
    }
    uint64_t e = h;
    while (e < end && (hpage_state[e / HPAGE] & HP_REUSABLE)) {
      hpage_state[e / HPAGE] &= (uint8_t)~HP_REUSABLE;
      e += HPAGE;
    }
    if (release_debug && mprotect(ram + h, e - h, PROT_READ | PROT_WRITE) != 0) die("mprotect of the RAM");
    if (madvise(ram + h, e - h, MADV_FREE_REUSE) != 0) die("cannot use a part of the RAM again");
    memset(ram + h, 0, e - h);
    h = e;
  }
}

// Returns the host address of the guest-physical address ipa in the RAM,
// for an access of this process.
static uint8_t* ram_at(uint64_t ipa) {
  uint64_t h = ipa & ~(HPAGE - 1);
  if (atomic_load_explicit(&hpage_state[h / HPAGE], memory_order_relaxed) & HP_REUSABLE) {
    pthread_mutex_lock(&ram_mu);
    ram_reuse_locked(h, h + HPAGE);
    pthread_mutex_unlock(&ram_mu);
  }
  return ram + ipa;
}

// Gives the host pages in [start, end) back to the host. No guest page in
// the range has content that the guest needs. Returns false if that is not
// possible: the pages stay, with zero content.
static bool ram_release(uint64_t start, uint64_t end) {
  if (release_off) return false;
  pthread_mutex_lock(&ram_mu);
  for (uint64_t h = start; h < end;) {
    if (hpage_state[h / HPAGE] & HP_OUT) {
      h += HPAGE;
      continue;
    }
    uint64_t e = h;
    while (e < end && !(hpage_state[e / HPAGE] & HP_OUT)) e += HPAGE;
    if (hv_vm_unmap(h, e - h) != HV_SUCCESS) {
      // Some pages of the range can be out. All can have zero content.
      release_off = true;
      ram_reuse_locked(start, end);
      memset(ram + start, 0, end - start);
      pthread_mutex_unlock(&ram_mu);
      return false;
    }
    for (uint64_t o = h; o < e; o += HPAGE) hpage_state[o / HPAGE] |= HP_OUT;
    atomic_fetch_add(&hpages_released, (e - h) / HPAGE);
    h = e;
  }
  for (uint64_t h = start; h < end;) {
    if (hpage_state[h / HPAGE] & HP_REUSABLE) {
      h += HPAGE;
      continue;
    }
    uint64_t e = h;
    while (e < end && !(hpage_state[e / HPAGE] & HP_REUSABLE)) {
      hpage_state[e / HPAGE] |= HP_REUSABLE;
      e += HPAGE;
    }
    if (madvise(ram + h, e - h, MADV_FREE_REUSABLE) != 0) die("cannot give a part of the RAM to the host");
    if (release_debug && mprotect(ram + h, e - h, PROT_NONE) != 0) die("mprotect of the RAM");
    h = e;
  }
  pthread_mutex_unlock(&ram_mu);
  return true;
}

// Puts the host page of ipa, and the host pages after it that are out, back
// in the guest-physical address space. Returns false if the host page was
// not out.
static bool ram_restore(uint64_t ipa) {
  uint64_t h = ipa & ~(HPAGE - 1);
  pthread_mutex_lock(&ram_mu);
  if (!(hpage_state[h / HPAGE] & HP_OUT)) {
    pthread_mutex_unlock(&ram_mu);
    return false;
  }
  uint64_t e = h;
  while (e < RAM_SIZE && e - h < (2 << 20) && (hpage_state[e / HPAGE] & HP_OUT)) {
    hpage_state[e / HPAGE] &= (uint8_t)~HP_OUT;
    e += HPAGE;
  }
  ram_reuse_locked(h, e);
  CHECK(hv_vm_map(ram + h, h, e - h, HV_MEMORY_READ | HV_MEMORY_WRITE | HV_MEMORY_EXEC));
  atomic_fetch_add(&hpages_restored, (e - h) / HPAGE);
  pthread_mutex_unlock(&ram_mu);
  return true;
}

// Returns the IPA of a zero page.
static uint64_t page_alloc(void) {
  pool_used++;
  if (pool_nfree > 0) {
    uint64_t ipa = (uint64_t)pool_free[--pool_nfree] * PAGE;
    page_flags[ipa / PAGE] &= (uint8_t)~PG_FREE;
    memset(ram_at(ipa), 0, PAGE);
    return ipa;
  }
  if (pool_next >= RAM_SIZE) die("out of guest RAM");
  uint64_t ipa = pool_next;
  pool_next += PAGE;
  return ipa;
}

static void page_free(uint64_t ipa) {
  if (pool_nfree == pool_cap) {
    pool_cap = pool_cap ? pool_cap * 2 : 4096;
    pool_free = realloc(pool_free, pool_cap * sizeof(*pool_free));
  }
  pool_free[pool_nfree++] = (uint32_t)(ipa / PAGE);
  pool_used--;
  page_flags[ipa / PAGE] |= PG_FREE;
  uint64_t h = ipa & ~(HPAGE - 1);
  if (hpage_all(h, PG_FREE)) ram_release(h, h + HPAGE);
}

// ---- Host files in the guest-physical address space.
//
// A shared mapping of a host file must be the memory of the file, not a
// copy: another process of the host can have the same memory (the gofer
// and its flipcall channels, a file that the gofer gave). The host maps
// the file into the window of guest-physical addresses above the RAM, and
// the page tables of the guest point into the window. The host page has
// 16 KiB and the guest page has 4 KiB, so the host maps the range of the
// file that is aligned for the host, and a guest page is one quarter of a
// host page. The host address of the guest-physical address x is ram + x
// in the window also.
#define HOST_PAGE 0x4000ULL
struct hostmap {
  uint64_t ipa, span;
  int refs;  // Areas of the program that use the mapping.
};
static uint64_t window_next = RAM_SIZE, window_end;
static struct { uint64_t ipa, span; } window_free[256];
static int window_nfree;
static struct hostmap* hm_dead[256];  // No area left; a TLB can still have a page.
static int hm_ndead;

static uint64_t window_alloc(uint64_t span) {
  for (int i = 0; i < window_nfree; i++) {
    if (window_free[i].span >= span) {
      uint64_t ipa = window_free[i].ipa;
      window_free[i].ipa += span;
      window_free[i].span -= span;
      if (window_free[i].span == 0) window_free[i] = window_free[--window_nfree];
      return ipa;
    }
  }
  if (window_next + span > window_end) return 0;
  uint64_t ipa = window_next;
  window_next += span;
  return ipa;
}

static void window_release(uint64_t ipa, uint64_t span) {
  if (mmap(ram + ipa, span, PROT_NONE, MAP_ANON | MAP_PRIVATE | MAP_FIXED, -1, 0) == MAP_FAILED) die("cannot release a window range");
  if (ipa + span == window_next) {
    window_next = ipa;
  } else if (window_nfree < 256) {
    window_free[window_nfree].ipa = ipa;
    window_free[window_nfree].span = span;
    window_nfree++;
  }  // Else the range is lost.
}

// Maps [off, off+len) of the host file. *delta is the offset of off in the
// mapping. The caller has mm_mu.
// hostfile_mu keeps the system calls that read, write or change the size of
// a regular host file apart from the calls that map a host file into the
// virtual machine or remove such a mapping. The first group takes the lock
// for reading, and the second group for writing. No known problem makes
// this necessary; it keeps the kernel of the host away from a change of a
// file mapping during I/O on that file.
static pthread_rwlock_t hostfile_mu = PTHREAD_RWLOCK_INITIALIZER;

static struct hostmap* hostmap_new(int host, uint64_t off, uint64_t len, bool writable, uint64_t* delta, int* err) {
  uint64_t fo = off & ~(HOST_PAGE - 1);
  uint64_t span = (off - fo + len + HOST_PAGE - 1) & ~(HOST_PAGE - 1);
  uint64_t ipa = window_alloc(span);
  if (ipa == 0) {
    *err = ENOMEM;
    return NULL;
  }
  // Hypervisor.framework does not take a shared mapping that the host
  // cannot write. A private mapping with no write access is equal to it:
  // no copy of a page is made.
  int kind = writable ? MAP_SHARED : MAP_PRIVATE;
  pthread_rwlock_wrlock(&hostfile_mu);
  if (mmap(ram + ipa, span, PROT_READ | (writable ? PROT_WRITE : 0), kind | MAP_FIXED, host, (off_t)fo) == MAP_FAILED) {
    *err = errno;
    pthread_rwlock_unlock(&hostfile_mu);
    window_release(ipa, span);
    return NULL;
  }
  CHECK(hv_vm_map(ram + ipa, ipa, span, HV_MEMORY_READ | HV_MEMORY_EXEC | (writable ? HV_MEMORY_WRITE : 0)));
  pthread_rwlock_unlock(&hostfile_mu);
  struct hostmap* hm = calloc(1, sizeof(*hm));
  hm->ipa = ipa;
  hm->span = span;
  hm->refs = 1;
  *delta = off - fo;
  return hm;
}

static void hostmap_unref(struct hostmap* hm) {
  if (--hm->refs > 0) return;
  if (hm_ndead == 256) die("too many host file mappings to release");
  hm_dead[hm_ndead++] = hm;
}

// Releases the mappings that no area uses. No TLB has their pages.
static void hostmap_reap(void) {
  if (hm_ndead == 0) return;
  pthread_rwlock_wrlock(&hostfile_mu);
  for (int i = 0; i < hm_ndead; i++) {
    CHECK(hv_vm_unmap(hm_dead[i]->ipa, hm_dead[i]->span));
    window_release(hm_dead[i]->ipa, hm_dead[i]->span);
    free(hm_dead[i]);
  }
  pthread_rwlock_unlock(&hostfile_mu);
  hm_ndead = 0;
}

static bool in_window(const uint8_t* p) { return p >= ram + RAM_SIZE && p < ram + window_end; }

// Pages that have no page table entry now, but that a TLB can still have.
static uint64_t* freeq;
static size_t freeq_n, freeq_cap;

static void freeq_add(uint64_t ipa) {
  if (freeq_n == freeq_cap) {
    freeq_cap = freeq_cap ? freeq_cap * 2 : 1024;
    freeq = realloc(freeq, freeq_cap * sizeof(*freeq));
  }
  freeq[freeq_n++] = ipa;
}

// ---- Memory files (memfd). The pages are in the guest RAM, so a mapping
// of the file is a page table entry and no more.

struct memfile {
  uint64_t size;
  uint32_t* pages;  // Page number in the RAM, or 0.
  size_t npages;
};

// A memory file cannot have more pages than the RAM.
#define MEMFILE_MAX_PAGES (RAM_SIZE / PAGE)
#define NO_PAGE (~0ULL)

// Returns the IPA of page n of the file. Makes the page if create is set.
// Returns NO_PAGE if create is set and the file cannot have a page n.
static uint64_t memfile_page(struct memfile* f, uint64_t n, bool create) {
  if (n >= MEMFILE_MAX_PAGES) return create ? NO_PAGE : 0;
  if (n >= f->npages) {
    if (!create) return 0;
    size_t want = f->npages ? f->npages : 1024;
    while (want <= n) want *= 2;
    f->pages = realloc(f->pages, want * sizeof(*f->pages));
    if (!f->pages) die("out of memory");
    memset(f->pages + f->npages, 0, (want - f->npages) * sizeof(*f->pages));
    f->npages = want;
  }
  if (f->pages[n] == 0 && create) f->pages[n] = (uint32_t)(page_alloc() / PAGE);
  return (uint64_t)f->pages[n] * PAGE;
}

// ---- Stage-1 page tables of the program: 4 levels, 4 KiB pages.

#define PTE_VALID 3ULL
#define PTE_KEPT 2ULL  // The entry has a page, but the access is PROT_NONE.
#define PTE_ADDR 0x0000fffffffff000ULL
#define PTE_AF (1ULL << 10)
#define PTE_SH (3ULL << 8)
#define PTE_RO (1ULL << 7)
#define PTE_NG (1ULL << 11)
#define PTE_PXN (1ULL << 53)
#define PTE_UXN (1ULL << 54)

static uint64_t pt_root;

static uint64_t* pt(uint64_t ipa) { return (uint64_t*)(ram + ipa); }

static uint64_t pte_attrs(int prot) {
  // Not global: the program can use other page tables, with another ASID,
  // for an application.
  uint64_t a = PTE_AF | PTE_SH | PTE_NG | PTE_UXN | PTE_VALID;
  if (!(prot & 2)) a |= PTE_RO;
  if (!(prot & 4)) a |= PTE_PXN;
  return a;
}

static uint64_t* pte_get(uint64_t va, bool create) {
  uint64_t* t = pt(pt_root);
  for (int shift = 39; shift > 12; shift -= 9) {
    uint64_t* e = &t[(va >> shift) & 0x1ff];
    if (!(*e & 1)) {
      if (!create) return NULL;
      pool_used--;  // Not counted as memory of the program.
      *e = page_alloc() | PTE_VALID;
    }
    t = pt(*e & PTE_ADDR);
  }
  return &t[(va >> 12) & 0x1ff];
}

typedef void (*pte_fn)(uint64_t* pte, void* arg);

// Calls fn for each entry in [start, end) that is not zero.
static void pte_walk(uint64_t* t, int shift, uint64_t base, uint64_t start, uint64_t end,
                     pte_fn fn, void* arg) {
  uint64_t span = 1ULL << shift;
  for (uint64_t i = (start - base) >> shift; i < 512; i++) {
    uint64_t va = base + i * span;
    if (va >= end) break;
    if (shift == 12) {
      if (t[i]) fn(&t[i], arg);
    } else if (t[i] & 1) {
      pte_walk(pt(t[i] & PTE_ADDR), shift - 9, va, start > va ? start : va,
               end < va + span ? end : va + span, fn, arg);
    }
  }
}

static void pte_range(uint64_t start, uint64_t end, pte_fn fn, void* arg) {
  pte_walk(pt(pt_root), 39, 0, start, end, fn, arg);
}

// ---- The address space: a sorted list of areas.

struct vma {
  uint64_t start, end;
  int prot;
  struct memfile* file;  // NULL: private memory, or a host file.
  struct hostmap* hm;    // The mapping of a host file, or NULL.
  uint64_t off;          // The offset in file or in hm.
  bool sealed;  // mseal: the area cannot change or go away.
};
static struct vma* vmas;
static int nvma, capvma;
static uint64_t mmap_next = STACK_TOP - STACK_SIZE - (1ULL << 30);

// Returns the index of the first area that ends after addr.
static int vma_lower(uint64_t addr) {
  int lo = 0, hi = nvma;
  while (lo < hi) {
    int mid = (lo + hi) / 2;
    if (vmas[mid].end > addr) hi = mid;
    else lo = mid + 1;
  }
  return lo;
}

static void vma_insert(int i, struct vma v) {
  if (nvma == capvma) {
    capvma = capvma ? capvma * 2 : 256;
    vmas = realloc(vmas, (size_t)capvma * sizeof(*vmas));
  }
  memmove(&vmas[i + 1], &vmas[i], (size_t)(nvma - i) * sizeof(*vmas));
  vmas[i] = v;
  nvma++;
}

// Makes addr a border between areas.
static void vma_split(uint64_t addr) {
  int i = vma_lower(addr);
  if (i < nvma && vmas[i].start < addr) {
    struct vma hi = vmas[i];
    hi.start = addr;
    if (hi.file || hi.hm) hi.off += addr - vmas[i].start;
    if (hi.hm) hi.hm->refs++;
    vmas[i].end = addr;
    vma_insert(i + 1, hi);
  }
}

static bool range_free(uint64_t start, uint64_t end) {
  int i = vma_lower(start);
  return i == nvma || vmas[i].start >= end;
}

static bool range_sealed(uint64_t start, uint64_t end) {
  for (int i = vma_lower(start); i < nvma && vmas[i].start < end; i++) {
    if (vmas[i].sealed) return true;
  }
  return false;
}

struct clear_arg {
  bool private;
  bool any;
};

static void pte_clear(uint64_t* pte, void* varg) {
  struct clear_arg* a = varg;
  if (a->private) freeq_add(*pte & PTE_ADDR);
  if (*pte & 1) a->any = true;
  *pte = 0;
}

// Removes the areas in [start, end). Returns true if a valid page table
// entry was removed: the caller must flush the TLB and then free the pages
// in freeq.
static bool unmap_range(uint64_t start, uint64_t end) {
  bool any = false;
  vma_split(start);
  vma_split(end);
  int i = vma_lower(start);
  int j = i;
  while (j < nvma && vmas[j].start < end) {
    struct clear_arg a = {.private = vmas[j].file == NULL && vmas[j].hm == NULL};
    pte_range(vmas[j].start, vmas[j].end, pte_clear, &a);
    any |= a.any;
    if (vmas[j].hm) hostmap_unref(vmas[j].hm);
    j++;
  }
  memmove(&vmas[i], &vmas[j], (size_t)(nvma - j) * sizeof(*vmas));
  nvma -= j - i;
  return any;
}

// Runs the flush code in the guest, then frees the pages in freeq. The
// vCPU must be at EL1.
static void guest_flush(struct gthread* t) {
  if (t != NULL) {
    uint64_t pc = reg(t->vcpu, HV_REG_PC);
    CHECK(hv_vcpu_set_reg(t->vcpu, HV_REG_PC, STUB_VA + STUB_FLUSH));
    for (;;) {
      CHECK(hv_vcpu_run(t->vcpu));
      if (t->ex->reason == HV_EXIT_REASON_EXCEPTION && ESR_EC(t->ex->exception.syndrome) == EC_HVC64 &&
          (t->ex->exception.syndrome & 0xffff) == HVC_FLUSHED) {
        break;
      }
      if (t->ex->reason != HV_EXIT_REASON_CANCELED && t->ex->reason != HV_EXIT_REASON_VTIMER_ACTIVATED &&
          t->ex->reason != HV_EXIT_REASON_UNKNOWN) {
        die("unexpected exit in the flush code");
      }
    }
    CHECK(hv_vcpu_set_reg(t->vcpu, HV_REG_PC, pc));
    atomic_fetch_add(&flushes, 1);
  }
  for (size_t i = 0; i < freeq_n; i++) page_free(freeq[i]);
  freeq_n = 0;
  hostmap_reap();
}

#define SEGV_MAPERR 1
#define SEGV_ACCERR 2

// Gives the page at va to the program, if an access of the given type is
// permitted. Returns 0, or the code of the SIGSEGV. *stale is set if the
// page table entry was valid before: a TLB has an old entry.
static int handle_fault(uint64_t va, bool write, bool exec, bool* stale) {
  int ret = 0;
  pthread_mutex_lock(&mm_mu);
  int i = va < TASK_SIZE ? vma_lower(va) : nvma;
  if (i == nvma || vmas[i].start > va) {
    ret = SEGV_MAPERR;
  } else if (!(vmas[i].prot & (exec ? 4 : write ? 2 : 3))) {
    ret = SEGV_ACCERR;
  } else {
    struct vma* v = &vmas[i];
    uint64_t* pte = pte_get(va, true);
    if ((*pte & 1) && stale) *stale = true;
    if (*pte == 0) {
      uint64_t in_area = (va & ~(PAGE - 1)) - v->start;
      uint64_t page = v->hm     ? v->hm->ipa + v->off + in_area
                      : v->file ? memfile_page(v->file, (v->off + in_area) / PAGE, true)
                                : page_alloc();
      if (page == NO_PAGE) {
        ret = SEGV_MAPERR;
      } else {
        *pte = page | pte_attrs(v->prot);
        atomic_fetch_add(&demand_faults, 1);
      }
    } else if (!(*pte & 1)) {
      *pte = (*pte & PTE_ADDR) | pte_attrs(v->prot);
    }
  }
  pthread_mutex_unlock(&mm_mu);
  return ret;
}

// ---- Access to the memory of the program from the host.

// Returns the host address of va, for an access to the end of its page.
// Returns NULL if the program has no such access.
static uint8_t* uptr(uint64_t va, bool write) {
  for (int try = 0; try < 2; try++) {
    uint64_t* pte = va < TASK_SIZE ? pte_get(va, false) : NULL;
    if (pte) {
      uint64_t e = *pte;
      if ((e & 1) && !(write && (e & PTE_RO))) {
        // The page can be in the window, which is after the RAM.
        uint64_t ipa = e & PTE_ADDR;
        return (ipa < RAM_SIZE ? ram_at(ipa) : ram + ipa) + (va & (PAGE - 1));
      }
    }
    if (handle_fault(va, write, false, NULL) != 0) return NULL;
  }
  return NULL;
}

static bool copy_out(uint64_t va, const void* src, size_t n) {
  const uint8_t* s = src;
  while (n > 0) {
    size_t chunk = PAGE - (va & (PAGE - 1));
    if (chunk > n) chunk = n;
    uint8_t* p = uptr(va, true);
    if (!p) return false;
    memcpy(p, s, chunk);
    va += chunk, s += chunk, n -= chunk;
  }
  return true;
}

static bool copy_in(uint64_t va, void* dst, size_t n) {
  uint8_t* d = dst;
  while (n > 0) {
    size_t chunk = PAGE - (va & (PAGE - 1));
    if (chunk > n) chunk = n;
    uint8_t* p = uptr(va, false);
    if (!p) return false;
    memcpy(d, p, chunk);
    va += chunk, d += chunk, n -= chunk;
  }
  return true;
}

static bool str_in(uint64_t va, char* dst, size_t max) {
  for (size_t i = 0; i < max; i++) {
    uint8_t* p = uptr(va + i, false);
    if (!p) return false;
    dst[i] = (char)*p;
    if (!*p) return true;
  }
  return false;
}

#define MAX_IOV 256

// Makes host I/O vectors for [va, va+n). Returns the count, or -1. *got is
// the number of bytes that the vectors have.
static int uiov(uint64_t va, size_t n, bool write, struct iovec* iov, size_t* got) {
  int cnt = 0;
  *got = 0;
  while (n > 0) {
    size_t chunk = PAGE - (va & (PAGE - 1));
    if (chunk > n) chunk = n;
    uint8_t* p = uptr(va, write);
    if (!p) return cnt > 0 ? cnt : -1;
    if (cnt > 0 && (uint8_t*)iov[cnt - 1].iov_base + iov[cnt - 1].iov_len == p) {
      iov[cnt - 1].iov_len += chunk;
    } else {
      if (cnt == MAX_IOV) break;
      iov[cnt].iov_base = p;
      iov[cnt].iov_len = chunk;
      cnt++;
    }
    va += chunk, n -= chunk, *got += chunk;
  }
  return cnt;
}

// Makes host I/O vectors for the n I/O vectors of the program at va.
// Returns the count, or -1.
static int uiovs(uint64_t va, uint64_t n, bool write, struct iovec* iov) {
  int cnt = 0;
  for (uint64_t i = 0; i < n && cnt < MAX_IOV; i++) {
    uint64_t v[2];
    size_t got;
    struct iovec part[MAX_IOV];
    if (!copy_in(va + i * 16, v, 16)) return -1;
    if (v[1] == 0) continue;
    int k = uiov(v[0], v[1], write, part, &got);
    if (k < 0) return cnt > 0 ? cnt : -1;
    for (int j = 0; j < k && cnt < MAX_IOV; j++) iov[cnt++] = part[j];
    if (got < v[1]) break;
  }
  return cnt;
}

// ---- mmap and others.

#define L_MAP_SHARED 0x01
#define L_MAP_FIXED 0x10
#define L_MAP_ANONYMOUS 0x20
#define L_MAP_FIXED_NOREPLACE 0x100000

static uint64_t round_up(uint64_t x) { return (x + PAGE - 1) & ~(PAGE - 1); }

// Adds an area. The caller has mm_mu.
static void map_region(uint64_t start, uint64_t end, int prot, struct memfile* file, uint64_t off) {
  struct vma v = {.start = start, .end = end, .prot = prot, .file = file, .off = off};
  vma_insert(vma_lower(start), v);
}

// Finds a free range of len bytes. The caller has mm_mu.
static uint64_t find_range(uint64_t hint, uint64_t len) {
  hint &= ~(PAGE - 1);
  if (hint >= 0x10000 && hint + len <= TASK_SIZE && range_free(hint, hint + len)) return hint;
  uint64_t cand = mmap_next - len;
  for (;;) {
    if (cand < (1ULL << 32)) return 0;
    int i = vma_lower(cand);
    if (i == nvma || vmas[i].start >= cand + len) break;
    cand = vmas[i].start - len;
  }
  mmap_next = cand;
  return cand;
}

static struct memfile* fd_memfile(int fd);
static int fd_host(int fd);

static int64_t do_mmap(struct gthread* t, uint64_t addr, uint64_t len, int prot, int flags, int fd, uint64_t off) {
  bool fixed = flags & (L_MAP_FIXED | L_MAP_FIXED_NOREPLACE);
  if (len == 0) return -L_EINVAL;
  if (fixed) {
    if (addr + len > TASK_SIZE || addr + len < addr) return -L_ENOMEM;
    if (addr & (PAGE - 1)) return -L_EINVAL;
  }
  len = round_up(len);
  struct memfile* file = NULL;
  int host = -1;
  bool shared_host = false, writable = false;
  if (!(flags & L_MAP_ANONYMOUS)) {
    if (off & (PAGE - 1)) return -L_EINVAL;
    file = fd_memfile(fd);
    host = fd_host(fd);
    if (!file && host < 0) return -L_EBADF;
    if (!file && (flags & L_MAP_SHARED)) {
      shared_host = true;
      writable = (fcntl(host, F_GETFL) & O_ACCMODE) != O_RDONLY;
      if ((prot & 2) && !writable) return -13;  // EACCES
    }
  }
  int64_t ret;
  bool flush = false;
  pthread_mutex_lock(&mm_mu);
  if (fixed) {
    if ((flags & L_MAP_FIXED_NOREPLACE) && !range_free(addr, addr + len)) {
      pthread_mutex_unlock(&mm_mu);
      return -L_EEXIST;
    }
    if (range_sealed(addr, addr + len)) {
      pthread_mutex_unlock(&mm_mu);
      return -L_EPERM;
    }
    flush = unmap_range(addr, addr + len);
  } else {
    addr = find_range(addr, len);
  }
  if (addr == 0) {
    ret = -L_ENOMEM;
  } else if (shared_host) {
    uint64_t delta = 0;
    int err = 0;
    struct hostmap* hm = hostmap_new(host, off, len, writable, &delta, &err);
    if (hm == NULL) {
      ret = lerr(err);
    } else {
      map_region(addr, addr + len, prot, NULL, delta);
      vmas[vma_lower(addr)].hm = hm;
      ret = (int64_t)addr;
    }
  } else {
    map_region(addr, addr + len, prot, file, off);
    ret = (int64_t)addr;
  }
  if (flush) guest_flush(t);
  else guest_flush(NULL);
  pthread_mutex_unlock(&mm_mu);
  if (ret > 0 && host >= 0 && !shared_host) {
    // A private mapping of a host file: a copy of the content.
    for (uint64_t o = 0; o < len; o += PAGE) {
      uint8_t* p = NULL;
      bool stale;
      pthread_mutex_lock(&mm_mu);
      uint64_t* pte = pte_get(addr + o, true);
      if (*pte == 0) *pte = page_alloc() | pte_attrs(prot);
      p = ram_at(*pte & PTE_ADDR);
      pthread_mutex_unlock(&mm_mu);
      (void)stale;
      if (pread(host, p, PAGE, (off_t)(off + o)) <= 0) break;
    }
  }
  return ret;
}

static int64_t do_munmap(struct gthread* t, uint64_t addr, uint64_t len) {
  if ((addr & (PAGE - 1)) || len == 0 || addr + len > TASK_SIZE) return -L_EINVAL;
  pthread_mutex_lock(&mm_mu);
  if (range_sealed(addr, addr + round_up(len))) {
    pthread_mutex_unlock(&mm_mu);
    return -L_EPERM;
  }
  bool flush = unmap_range(addr, addr + round_up(len));
  guest_flush(flush ? t : NULL);
  pthread_mutex_unlock(&mm_mu);
  return 0;
}

// mseal: the areas of the range cannot change. All of the range must have
// areas.
static int64_t do_mseal(uint64_t addr, uint64_t len, uint64_t flags) {
  if ((addr & (PAGE - 1)) || flags != 0 || addr + len > TASK_SIZE || addr + len < addr) return -L_EINVAL;
  uint64_t end = addr + round_up(len), at = addr;
  int64_t ret = 0;
  pthread_mutex_lock(&mm_mu);
  for (int i = vma_lower(addr); at < end; i++) {
    if (i == nvma || vmas[i].start > at) {
      ret = -L_ENOMEM;
      break;
    }
    at = vmas[i].end;
  }
  if (ret == 0) {
    vma_split(addr);
    vma_split(end);
    for (int i = vma_lower(addr); i < nvma && vmas[i].start < end; i++) vmas[i].sealed = true;
  }
  pthread_mutex_unlock(&mm_mu);
  return ret;
}

static void pte_protect(uint64_t* pte, void* arg) {
  int prot = *(int*)arg;
  *pte = (*pte & PTE_ADDR) | (prot ? pte_attrs(prot) : PTE_KEPT);
}

static int64_t do_mprotect(struct gthread* t, uint64_t addr, uint64_t len, int prot) {
  if ((addr & (PAGE - 1)) || addr + len > TASK_SIZE) return -L_EINVAL;
  uint64_t end = addr + round_up(len);
  pthread_mutex_lock(&mm_mu);
  if (range_sealed(addr, end)) {
    pthread_mutex_unlock(&mm_mu);
    return -L_EPERM;
  }
  vma_split(addr);
  vma_split(end);
  for (int i = vma_lower(addr); i < nvma && vmas[i].start < end; i++) {
    vmas[i].prot = prot;
    pte_range(vmas[i].start, vmas[i].end, pte_protect, &prot);
  }
  guest_flush(t);
  pthread_mutex_unlock(&mm_mu);
  return 0;
}

// MADV_DONTNEED: the next access gets a zero page (private memory) or the
// page of the file.
static int64_t do_dontneed(struct gthread* t, uint64_t addr, uint64_t len) {
  if (addr & (PAGE - 1)) return -L_EINVAL;
  uint64_t end = addr + round_up(len);
  bool flush = false;
  pthread_mutex_lock(&mm_mu);
  // A sealed area that the program cannot write keeps its content.
  for (int i = vma_lower(addr); i < nvma && vmas[i].start < end; i++) {
    if (vmas[i].sealed && !(vmas[i].prot & 2)) {
      pthread_mutex_unlock(&mm_mu);
      return -L_EPERM;
    }
  }
  for (int i = vma_lower(addr); i < nvma && vmas[i].start < end; i++) {
    struct clear_arg a = {.private = vmas[i].file == NULL && vmas[i].hm == NULL};
    pte_range(vmas[i].start > addr ? vmas[i].start : addr, vmas[i].end < end ? vmas[i].end : end, pte_clear, &a);
    flush |= a.any;
  }
  guest_flush(flush ? t : NULL);
  pthread_mutex_unlock(&mm_mu);
  return 0;
}

// ---- Services for a platform in the program.

uint64_t sys_root;
static uint64_t upper_next = UPPER_BASE;

// Returns the entry for va in the upper half: 3 levels, 36 bits.
static uint64_t* upper_pte(uint64_t va) {
  uint64_t* t = pt(sys_root);
  for (int shift = 30; shift > 12; shift -= 9) {
    uint64_t* e = &t[(va >> shift) & (shift == 30 ? 0x3f : 0x1ff)];
    if (!(*e & 1)) {
      pool_used--;
      *e = page_alloc() | PTE_VALID;
    }
    t = pt(*e & PTE_ADDR);
  }
  return &t[(va >> 12) & 0x1ff];
}

static int64_t do_map_upper(uint64_t addr, uint64_t len, bool exec) {
  if ((addr & (PAGE - 1)) || len == 0) return -L_EINVAL;
  len = round_up(len);
  // Make the pages.
  for (uint64_t o = 0; o < len; o += PAGE) {
    if (!uptr(addr + o, true)) return -L_EFAULT;
  }
  pthread_mutex_lock(&mm_mu);
  if (upper_next + len > UPPER_END) {
    pthread_mutex_unlock(&mm_mu);
    return -L_ENOMEM;
  }
  uint64_t base = upper_next;
  upper_next += len;
  for (uint64_t o = 0; o < len; o += PAGE) {
    uint64_t* pte = pte_get(addr + o, false);
    *upper_pte(base + o) = (*pte & PTE_ADDR) | PTE_AF | PTE_SH | PTE_UXN | (exec ? 0 : PTE_PXN) | PTE_VALID;
  }
  pthread_mutex_unlock(&mm_mu);
  return (int64_t)base;
}

static int64_t do_translate(uint64_t addr, uint64_t n, uint64_t out) {
  if (addr & (PAGE - 1)) return -L_EINVAL;
  for (uint64_t i = 0; i < n; i++) {
    uint8_t* p = uptr(addr + i * PAGE, false);
    if (!p) return -L_EFAULT;
    uint64_t ipa = (uint64_t)(p - ram);
    if (!copy_out(out + i * 8, &ipa, 8)) return -L_EFAULT;
  }
  return 0;
}

static int64_t do_alloc_contig(uint64_t len) {
  len = round_up(len);
  pthread_mutex_lock(&mm_mu);
  uint64_t addr = find_range(0, len);
  if (addr == 0 || pool_next + len > RAM_SIZE) {
    pthread_mutex_unlock(&mm_mu);
    return -L_ENOMEM;
  }
  map_region(addr, addr + len, 3, NULL, 0);
  // Take the pages first: pte_get can take pages for page tables.
  uint64_t base = pool_next;
  pool_next += len;
  pool_used += len / PAGE;
  for (uint64_t o = 0; o < len; o += PAGE) {
    *pte_get(addr + o, true) = (base + o) | pte_attrs(3);
  }
  pthread_mutex_unlock(&mm_mu);
  return (int64_t)addr;
}

// ---- File descriptors.

// FD_HOST: a file, pipe or socket of the host. FD_EVENT: an eventfd, made
// from a counter and a host pipe that has a byte while the counter is not
// zero. FD_EPOLL: an epoll instance, made from a host kqueue. FD_MEMFD: a
// memory file.
enum fd_kind { FD_FREE, FD_HOST, FD_EVENT, FD_EPOLL, FD_MEMFD };
struct evobj {
  pthread_mutex_t mu;
  uint64_t count;
  int rd, wr;
};
struct gfd {
  enum fd_kind kind;
  int host;
  struct memfile* file;
  uint64_t pos;
  struct evobj* ev;
  bool nonblock;
  int8_t regular;  // 0: not known. 1: a regular host file. -1: not one.
};
#define MAX_FDS 65536
static pthread_mutex_t fd_mu = PTHREAD_MUTEX_INITIALIZER;
static struct gfd fds[MAX_FDS];

static int fd_new(enum fd_kind kind, int host, struct memfile* file, int min) {
  if (min < 0 || min >= MAX_FDS) return -L_EINVAL;
  pthread_mutex_lock(&fd_mu);
  int fd = -L_EMFILE;
  for (int i = min; i < MAX_FDS; i++) {
    if (fds[i].kind == FD_FREE) {
      fds[i] = (struct gfd){.kind = kind, .host = host, .file = file};
      fd = i;
      break;
    }
  }
  pthread_mutex_unlock(&fd_mu);
  return fd;
}

static struct gfd* fd_get(int fd) {
  if (fd < 0 || fd >= MAX_FDS || fds[fd].kind == FD_FREE) return NULL;
  return &fds[fd];
}

static struct memfile* fd_memfile(int fd) {
  struct gfd* f = fd_get(fd);
  return f && f->kind == FD_MEMFD ? f->file : NULL;
}

// Returns the host file that is ready when the file is ready, or -1.
static int fd_pollable(int fd) {
  struct gfd* f = fd_get(fd);
  if (!f) return -1;
  if (f->kind == FD_HOST || f->kind == FD_EPOLL) return f->host;
  if (f->kind == FD_EVENT) return f->ev->rd;
  return -1;
}

static int fd_host(int fd) {
  struct gfd* f = fd_get(fd);
  return f && f->kind == FD_HOST ? f->host : -1;
}

// Returns the host flags for Linux arm64 open flags.
static int open_flags(uint64_t l) {
  int h = (int)(l & 3);
  if (l & 0100) h |= O_CREAT;
  if (l & 0200) h |= O_EXCL;
  if (l & 0400) h |= O_NOCTTY;
  if (l & 01000) h |= O_TRUNC;
  if (l & 02000) h |= O_APPEND;
  if (l & 04000) h |= O_NONBLOCK;
  if (l & 040000) h |= O_DIRECTORY;
  if (l & 0100000) h |= O_NOFOLLOW;
  return h | O_CLOEXEC;
}

struct l_stat {
  uint64_t dev, ino;
  uint32_t mode, nlink, uid, gid;
  uint64_t rdev, pad1;
  int64_t size;
  int32_t blksize, pad2;
  int64_t blocks;
  struct l_timespec atime, mtime, ctime;
  uint32_t unused[2];
};
_Static_assert(sizeof(struct l_stat) == 128, "struct stat of Linux on arm64");

static void stat_to_linux(const struct stat* st, struct l_stat* l) {
  memset(l, 0, sizeof(*l));
  l->dev = (uint64_t)st->st_dev;
  l->ino = st->st_ino;
  l->mode = st->st_mode;
  l->nlink = st->st_nlink;
  l->uid = st->st_uid;
  l->gid = st->st_gid;
  l->rdev = (uint64_t)st->st_rdev;
  l->size = st->st_size;
  l->blksize = st->st_blksize;
  l->blocks = st->st_blocks;
  l->atime = (struct l_timespec){st->st_atimespec.tv_sec, st->st_atimespec.tv_nsec};
  l->mtime = (struct l_timespec){st->st_mtimespec.tv_sec, st->st_mtimespec.tv_nsec};
  l->ctime = (struct l_timespec){st->st_ctimespec.tv_sec, st->st_ctimespec.tv_nsec};
}

// Reads or writes a memory file.
static int64_t memfile_io(struct memfile* f, uint64_t va, uint64_t n, uint64_t off, bool write) {
  uint64_t done = 0;
  if (!write) {
    if (off >= f->size) return 0;
    if (n > f->size - off) n = f->size - off;
  }
  while (done < n) {
    uint64_t chunk = PAGE - ((off + done) & (PAGE - 1));
    if (chunk > n - done) chunk = n - done;
    pthread_mutex_lock(&mm_mu);
    uint64_t page = off + done < off ? NO_PAGE : memfile_page(f, (off + done) / PAGE, true);
    pthread_mutex_unlock(&mm_mu);
    if (page == NO_PAGE) {
      if (!done) return -L_EFBIG;
      break;
    }
    uint8_t* p = ram_at(page) + ((off + done) & (PAGE - 1));
    bool ok = write ? copy_in(va + done, p, chunk) : copy_out(va + done, p, chunk);
    if (!ok) return done ? (int64_t)done : -L_EFAULT;
    done += chunk;
  }
  if (write && off + done > f->size) f->size = off + done;
  return (int64_t)done;
}

// ---- futex. The key is the host address of the word, so that two
// mappings of one page have one key.

struct waiter {
  uint8_t* key;
  struct gthread* t;
  pthread_cond_t cond;
  bool woken;
  struct waiter* next;
};
static pthread_mutex_t futex_mu = PTHREAD_MUTEX_INITIALIZER;
static struct waiter* waiters;

static int64_t futex_wait(struct gthread* t, uint64_t addr, uint32_t val, uint64_t timeout) {
  uint8_t* key = uptr(addr, false);
  struct l_timespec ts = {0, 0};
  if (!key || (addr & 3) || (timeout && !copy_in(timeout, &ts, sizeof(ts)))) return -L_EFAULT;
  if (in_window(key)) {
    // Memory of a host file: a process of the host can be the one that
    // wakes this thread. Wait in slices, because a signal for the thread
    // can come immediately before the wait starts.
    uint64_t left = timeout ? (uint64_t)ts.sec * 1000000000ULL + (uint64_t)ts.nsec : UINT64_MAX;
    if (atomic_load((_Atomic uint32_t*)key) != val) return -L_EAGAIN;
    for (;;) {
      if (sig_ready(t)) return -L_EINTR;
      uint64_t slice = left < 5000000 ? left : 5000000;
      if (slice == 0) return -L_ETIMEDOUT;
      int r = os_sync_wait_on_address_with_timeout(key, val, 4, OS_SYNC_WAIT_ON_ADDRESS_SHARED, OS_CLOCK_MACH_ABSOLUTE_TIME, slice);
      if (r >= 0 || atomic_load((_Atomic uint32_t*)key) != val) return 0;
      if (errno == ETIMEDOUT && left != UINT64_MAX) left -= slice;
    }
  }
  struct waiter w = {.key = key, .t = t, .woken = false};
  pthread_cond_init(&w.cond, NULL);
  int64_t ret = -L_EINTR;
  pthread_mutex_lock(&futex_mu);
  if (atomic_load((_Atomic uint32_t*)key) != val) {
    pthread_mutex_unlock(&futex_mu);
    return -L_EAGAIN;
  }
  w.next = waiters;
  waiters = &w;
  if (timeout != 0) {
    struct timespec rel = {.tv_sec = ts.sec, .tv_nsec = ts.nsec};
    while (!w.woken && !sig_ready(t)) {
      if (pthread_cond_timedwait_relative_np(&w.cond, &futex_mu, &rel) == ETIMEDOUT) {
        ret = -L_ETIMEDOUT;
        break;
      }
    }
  } else {
    while (!w.woken && !sig_ready(t)) pthread_cond_wait(&w.cond, &futex_mu);
  }
  if (w.woken) {
    ret = 0;
  } else {
    for (struct waiter** p = &waiters; *p; p = &(*p)->next) {
      if (*p == &w) {
        *p = w.next;
        break;
      }
    }
  }
  pthread_mutex_unlock(&futex_mu);
  pthread_cond_destroy(&w.cond);
  return ret;
}

static int64_t futex_wake(uint64_t addr, uint32_t n) {
  uint8_t* key = uptr(addr, false);
  if (!key) return -L_EFAULT;
  if (in_window(key)) {
    int r = n > 1 ? os_sync_wake_by_address_all(key, 4, OS_SYNC_WAKE_BY_ADDRESS_SHARED)
                  : os_sync_wake_by_address_any(key, 4, OS_SYNC_WAKE_BY_ADDRESS_SHARED);
    return r == 0 ? 1 : 0;
  }
  int64_t woke = 0;
  pthread_mutex_lock(&futex_mu);
  struct waiter** p = &waiters;
  while (*p && (uint32_t)woke < n) {
    struct waiter* w = *p;
    if (w->key == key) {
      *p = w->next;
      w->woken = true;
      pthread_cond_signal(&w->cond);
      woke++;
    } else {
      p = &w->next;
    }
  }
  pthread_mutex_unlock(&futex_mu);
  return woke;
}

// ---- eventfd, epoll, sockets.

static int64_t event_io(struct gfd* f, uint64_t va, bool wr) {
  struct evobj* ev = f->ev;
  uint64_t v;
  char byte = 0;
  if (wr) {
    if (!copy_in(va, &v, 8)) return -L_EFAULT;
    pthread_mutex_lock(&ev->mu);
    if (ev->count == 0 && v != 0) (void)!write(ev->wr, &byte, 1);
    ev->count += v;
    pthread_mutex_unlock(&ev->mu);
    return 8;
  }
  for (;;) {
    pthread_mutex_lock(&ev->mu);
    v = ev->count;
    if (v != 0) {
      ev->count = 0;
      (void)!read(ev->rd, &byte, 1);
    }
    pthread_mutex_unlock(&ev->mu);
    if (v != 0) return copy_out(va, &v, 8) ? 8 : -L_EFAULT;
    if (f->nonblock) return -L_EAGAIN;
    struct pollfd p = {.fd = ev->rd, .events = POLLIN};
    if (poll(&p, 1, -1) < 0) return lerr(errno);
  }
}

static int64_t do_eventfd(uint64_t init, uint64_t flags) {
  int p[2];
  if (pipe(p) != 0) return lerr(errno);
  fcntl(p[0], F_SETFL, O_NONBLOCK);
  fcntl(p[1], F_SETFL, O_NONBLOCK);
  struct evobj* ev = calloc(1, sizeof(*ev));
  pthread_mutex_init(&ev->mu, NULL);
  ev->rd = p[0];
  ev->wr = p[1];
  ev->count = init;
  char byte = 0;
  if (init != 0) (void)!write(ev->wr, &byte, 1);
  int fd = fd_new(FD_EVENT, -1, NULL, 0);
  if (fd >= 0) {
    fds[fd].ev = ev;
    fds[fd].nonblock = flags & 04000;
  }
  return fd;
}

#define L_EPOLLIN 0x1u
#define L_EPOLLOUT 0x4u
#define L_EPOLLERR 0x8u
#define L_EPOLLHUP 0x10u
#define L_EPOLLRDHUP 0x2000u
#define L_EPOLLONESHOT (1u << 30)
#define L_EPOLLET (1u << 31)

struct l_epoll_event {
  uint32_t events;
  uint32_t pad;
  uint64_t data;
};

static int64_t do_epoll_create(void) {
  int kq = kqueue();
  if (kq < 0) return lerr(errno);
  // The event that stops a wait when a signal comes.
  struct kevent ke;
  EV_SET(&ke, 0, EVFILT_USER, EV_ADD | EV_CLEAR, 0, 0, NULL);
  kevent(kq, &ke, 1, NULL, 0, NULL);
  return fd_new(FD_EPOLL, kq, NULL, 0);
}

static int64_t do_epoll_ctl(int epfd, int op, int fd, uint64_t evp) {
  struct gfd* e = fd_get(epfd);
  struct gfd* f = fd_get(fd);
  if (!e || !f || e->kind != FD_EPOLL) return -L_EBADF;
  int host = fd_pollable(fd);
  struct stat st;
  // EPERM is the result of Linux for a file that epoll cannot wait for.
  if (host < 0 || (f->kind == FD_HOST && fstat(host, &st) == 0 && (S_ISREG(st.st_mode) || S_ISDIR(st.st_mode)))) {
    return -L_EPERM;
  }
  struct l_epoll_event ev = {0, 0, 0};
  const int ctl_del = 2;
  if (op != ctl_del && !copy_in(evp, &ev, sizeof(ev))) return -L_EFAULT;
  uint16_t flags = EV_ADD | ((ev.events & L_EPOLLET) ? EV_CLEAR : 0) | ((ev.events & L_EPOLLONESHOT) ? EV_ONESHOT : 0);
  struct kevent ke;
  bool rd = ev.events & (L_EPOLLIN | L_EPOLLRDHUP), wr = ev.events & L_EPOLLOUT;
  EV_SET(&ke, host, EVFILT_READ, rd ? flags : EV_DELETE, 0, 0, (void*)ev.data);
  if (kevent(e->host, &ke, 1, NULL, 0, NULL) < 0 && rd) return lerr(errno);
  EV_SET(&ke, host, EVFILT_WRITE, wr ? flags : EV_DELETE, 0, 0, (void*)ev.data);
  if (kevent(e->host, &ke, 1, NULL, 0, NULL) < 0 && wr) return lerr(errno);
  return 0;
}

static int64_t do_epoll_wait(struct gthread* t, int epfd, uint64_t out, int max, int64_t timeout_ms) {
  struct gfd* e = fd_get(epfd);
  if (!e || e->kind != FD_EPOLL) return -L_EBADF;
  struct kevent kev[64];
  if (max > 64) max = 64;
  int64_t ret;
  atomic_store(&t->wait_kq, e->host + 1);
  for (;;) {
    if (sig_ready(t)) {
      ret = -L_EINTR;
      break;
    }
    struct timespec ts = {.tv_sec = timeout_ms / 1000, .tv_nsec = (timeout_ms % 1000) * 1000000};
    int n = kevent(e->host, NULL, 0, kev, max, timeout_ms < 0 ? NULL : &ts);
    if (n < 0) {
      ret = lerr(errno);
      break;
    }
    int cnt = 0;
    for (int i = 0; i < n; i++) {
      if (kev[i].filter == EVFILT_USER) continue;
      struct l_epoll_event ev = {.data = (uint64_t)kev[i].udata};
      bool eof = kev[i].flags & EV_EOF;
      if (kev[i].filter == EVFILT_READ) ev.events = L_EPOLLIN | (eof ? L_EPOLLRDHUP | L_EPOLLHUP : 0);
      else ev.events = L_EPOLLOUT | (eof ? L_EPOLLERR | L_EPOLLHUP : 0);
      if (!copy_out(out + (uint64_t)cnt * sizeof(ev), &ev, sizeof(ev))) {
        atomic_store(&t->wait_kq, 0);
        return -L_EFAULT;
      }
      cnt++;
    }
    if (cnt > 0 || n == 0) {
      ret = cnt;
      break;
    }
  }
  atomic_store(&t->wait_kq, 0);
  return ret;
}

static void set_fd_flags(int host, uint64_t l_flags) {
  if (l_flags & 04000) fcntl(host, F_SETFL, fcntl(host, F_GETFL) | O_NONBLOCK);
  fcntl(host, F_SETFD, FD_CLOEXEC);
}

// Makes a host address from a Linux address. Only AF_UNIX with a path.
static int64_t sockaddr_in(uint64_t va, uint64_t len, struct sockaddr_un* un) {
  uint8_t buf[110];
  if (len < 3 || len > sizeof(buf) || !copy_in(va, buf, len)) return -L_EINVAL;
  if (buf[0] != AF_UNIX || buf[1] != 0) return -97;  // EAFNOSUPPORT
  if (len - 2 >= sizeof(un->sun_path)) return -36;   // ENAMETOOLONG
  memset(un, 0, sizeof(*un));
  un->sun_family = AF_UNIX;
  memcpy(un->sun_path, buf + 2, len - 2);
  un->sun_len = (uint8_t)sizeof(*un);
  return 0;
}

// Writes the address of a socket with no name.
static bool sockaddr_out(uint64_t va, uint64_t lenp) {
  uint32_t len;
  uint16_t family = AF_UNIX;
  if (!va || !lenp) return true;
  if (!copy_in(lenp, &len, 4)) return false;
  if (len >= 2 && !copy_out(va, &family, 2)) return false;
  len = 2;
  return copy_out(lenp, &len, 4);
}

// Linux message flags.
#define L_MSG_PEEK 0x2
#define L_MSG_CTRUNC 0x8
#define L_MSG_TRUNC 0x20
#define L_MSG_DONTWAIT 0x40
#define L_MSG_EOR 0x80
#define L_MSG_WAITALL 0x100

static int msg_flags_in(uint64_t l) {
  return ((l & L_MSG_PEEK) ? MSG_PEEK : 0) | ((l & L_MSG_DONTWAIT) ? MSG_DONTWAIT : 0) |
         ((l & L_MSG_WAITALL) ? MSG_WAITALL : 0) | ((l & L_MSG_EOR) ? MSG_EOR : 0);
}

struct l_msghdr {
  uint64_t name;
  uint32_t namelen, pad;
  uint64_t iov, iovlen;
  uint64_t control, controllen;
  int32_t flags, pad2;
};
struct l_cmsghdr {
  uint64_t len;
  int32_t level, type;
};
#define L_SOL_SOCKET 1
#define MAX_PASS_FDS 32

// sendmsg and recvmsg. File descriptors in a control message (SCM_RIGHTS)
// change between the numbers of the program and the numbers of the host.
static int64_t do_msg(bool send, int fd, uint64_t msgp, uint64_t l_flags) {
  int host = fd_host(fd);
  struct l_msghdr m;
  if (host < 0) return -L_EBADF;
  if (!copy_in(msgp, &m, sizeof(m))) return -L_EFAULT;
  struct iovec iov[MAX_IOV];
  int cnt = uiovs(m.iov, m.iovlen, !send, iov);
  if (cnt < 0) return -L_EFAULT;
  union {
    struct cmsghdr hdr;
    uint8_t buf[CMSG_SPACE(MAX_PASS_FDS * sizeof(int))];
  } ctl;
  struct msghdr h = {.msg_iov = iov, .msg_iovlen = cnt};
  // macOS fails with EMSGSIZE if a message has no iovec. A message that
  // has only a control message gets one iovec: with no bytes to send, or
  // with space for one byte to receive, because recvmsg with no space
  // returns at once and does not wait for a datagram.
  char no_data;
  bool no_iov = cnt == 0;
  if (no_iov) {
    iov[0] = (struct iovec){.iov_base = &no_data, .iov_len = send ? 0 : 1};
    h.msg_iovlen = 1;
  }
  if (send) {
    if (m.control && m.controllen >= sizeof(struct l_cmsghdr)) {
      struct l_cmsghdr c;
      int32_t gfds[MAX_PASS_FDS];
      if (!copy_in(m.control, &c, sizeof(c))) return -L_EFAULT;
      uint64_t n = (c.len - sizeof(c)) / 4;
      if (c.level != L_SOL_SOCKET || c.type != SCM_RIGHTS || n > MAX_PASS_FDS) return -L_EINVAL;
      if (!copy_in(m.control + sizeof(c), gfds, n * 4)) return -L_EFAULT;
      int* hfds = (int*)CMSG_DATA(&ctl.hdr);
      for (uint64_t i = 0; i < n; i++) {
        hfds[i] = fd_pollable(gfds[i]);
        if (hfds[i] < 0) return -L_EBADF;
      }
      ctl.hdr.cmsg_level = SOL_SOCKET;
      ctl.hdr.cmsg_type = SCM_RIGHTS;
      ctl.hdr.cmsg_len = (socklen_t)CMSG_LEN(n * sizeof(int));
      h.msg_control = ctl.buf;
      h.msg_controllen = (socklen_t)CMSG_SPACE(n * sizeof(int));
    }
    ssize_t r = sendmsg(host, &h, msg_flags_in(l_flags));
    return r < 0 ? lerr(errno) : r;
  }
  if (m.control && m.controllen > 0) {
    h.msg_control = ctl.buf;
    h.msg_controllen = sizeof(ctl.buf);
  }
  ssize_t r = recvmsg(host, &h, msg_flags_in(l_flags));
  if (r < 0) return lerr(errno);
  if (no_iov) r = 0;
  uint64_t outlen = 0;
  m.flags = ((h.msg_flags & MSG_TRUNC) ? L_MSG_TRUNC : 0) | ((h.msg_flags & MSG_CTRUNC) ? L_MSG_CTRUNC : 0) |
            ((h.msg_flags & MSG_EOR) ? L_MSG_EOR : 0);
  for (struct cmsghdr* c = h.msg_controllen ? CMSG_FIRSTHDR(&h) : NULL; c; c = CMSG_NXTHDR(&h, c)) {
    if (c->cmsg_level != SOL_SOCKET || c->cmsg_type != SCM_RIGHTS) continue;
    size_t n = (c->cmsg_len - CMSG_LEN(0)) / sizeof(int);
    int* hfds = (int*)CMSG_DATA(c);
    int32_t gfds[MAX_PASS_FDS];
    for (size_t i = 0; i < n; i++) {
      fcntl(hfds[i], F_SETFD, FD_CLOEXEC);
      gfds[i] = fd_new(FD_HOST, hfds[i], NULL, 0);
    }
    struct l_cmsghdr lc = {.len = sizeof(lc) + n * 4, .level = L_SOL_SOCKET, .type = SCM_RIGHTS};
    // As on Linux, the last control message fits without the padding
    // after it.
    if (outlen + lc.len > m.controllen) {
      m.flags |= L_MSG_CTRUNC;
      for (size_t i = 0; i < n; i++) {
        close(hfds[i]);
        fds[gfds[i]].kind = FD_FREE;
      }
      continue;
    }
    if (!copy_out(m.control + outlen, &lc, sizeof(lc)) || !copy_out(m.control + outlen + sizeof(lc), gfds, n * 4)) {
      return -L_EFAULT;
    }
    outlen += (lc.len + 7) & ~7ULL;
  }
  if (outlen < m.controllen) m.controllen = outlen;
  m.namelen = 0;
  if (!copy_out(msgp, &m, sizeof(m))) return -L_EFAULT;
  return r;
}

static int64_t do_socket_call(uint64_t nr, uint64_t a[6]) {
  struct sockaddr_un un;
  int host = nr == L_socket || nr == L_socketpair ? 0 : fd_host((int)a[0]);
  if (host < 0) return -L_EBADF;
  switch (nr) {
    case L_socket: {
      if (a[0] != AF_UNIX) return -97;  // EAFNOSUPPORT
      int s = socket(AF_UNIX, (int)(a[1] & 0xf), 0);
      if (s < 0) return lerr(errno);
      set_fd_flags(s, a[1]);
      return fd_new(FD_HOST, s, NULL, 0);
    }
    case L_socketpair: {
      int sv[2];
      if (a[0] != AF_UNIX) return -97;
      if (socketpair(AF_UNIX, (int)(a[1] & 0xf), 0, sv) != 0) return lerr(errno);
      set_fd_flags(sv[0], a[1]);
      set_fd_flags(sv[1], a[1]);
      int32_t g[2] = {fd_new(FD_HOST, sv[0], NULL, 0), fd_new(FD_HOST, sv[1], NULL, 0)};
      return copy_out(a[3], g, sizeof(g)) ? 0 : -L_EFAULT;
    }
    case L_bind:
    case L_connect: {
      int64_t r = sockaddr_in(a[1], a[2], &un);
      if (r != 0) return r;
      r = nr == L_bind ? bind(host, (struct sockaddr*)&un, sizeof(un)) : connect(host, (struct sockaddr*)&un, sizeof(un));
      return r < 0 ? lerr(errno) : 0;
    }
    case L_listen:
      return listen(host, (int)a[1]) ? lerr(errno) : 0;
    case L_shutdown: {
      if (shutdown(host, (int)a[1]) == 0) return 0;
      int e = errno;
      // On Linux, the shutdown of a connected Unix socket does not fail
      // after the peer closed its end. On macOS it fails with ENOTCONN.
      struct sockaddr_storage ss;
      socklen_t sl = sizeof(ss);
      if (e == ENOTCONN && getsockname(host, (struct sockaddr*)&ss, &sl) == 0 && ss.ss_family == AF_UNIX) return 0;
      return lerr(e);
    }
    case L_accept:
    case L_accept4: {
      int s = accept(host, NULL, NULL);
      if (s < 0) return lerr(errno);
      // The new socket of the host has the flags of the first socket.
      fcntl(s, F_SETFL, fcntl(s, F_GETFL) & ~O_NONBLOCK);
      set_fd_flags(s, nr == L_accept4 ? a[3] : 0);
      if (!sockaddr_out(a[1], a[2])) {
        close(s);
        return -L_EFAULT;
      }
      return fd_new(FD_HOST, s, NULL, 0);
    }
    case L_getsockname:
    case L_getpeername:
      return sockaddr_out(a[1], a[2]) ? 0 : -L_EFAULT;
    case L_sendto:
    case L_recvfrom: {
      struct iovec iov[MAX_IOV];
      size_t got;
      bool send = nr == L_sendto;
      int cnt = uiov(a[1], a[2], !send, iov, &got);
      if (cnt < 0) return a[2] == 0 ? 0 : -L_EFAULT;
      struct msghdr h = {.msg_iov = iov, .msg_iovlen = cnt};
      ssize_t r = send ? sendmsg(host, &h, msg_flags_in(a[3])) : recvmsg(host, &h, msg_flags_in(a[3]));
      return r < 0 ? lerr(errno) : r;
    }
    case L_sendmsg:
    case L_recvmsg:
      return do_msg(nr == L_sendmsg, (int)a[0], a[1], a[2]);
    case L_sendmmsg:
    case L_recvmmsg: {
      // One message for each call. Linux permits a smaller count than the
      // program gave.
      if (a[2] == 0) return 0;
      int64_t r = do_msg(nr == L_sendmmsg, (int)a[0], a[1], a[3]);
      if (r < 0) return r;
      uint32_t len = (uint32_t)r;
      return copy_out(a[1] + sizeof(struct l_msghdr), &len, 4) ? 1 : -L_EFAULT;
    }
    case L_setsockopt:
      return 0;
    case L_getsockopt: {
      // SOL_SOCKET options of Linux: SO_TYPE 3, SO_ERROR 4, SO_SNDBUF 7,
      // SO_RCVBUF 8, SO_PASSCRED 16, SO_PEERCRED 17, SO_ACCEPTCONN 30, SO_DOMAIN 39.
      uint32_t len;
      int32_t val[3] = {0, 0, 0};
      socklen_t hl = sizeof(int);
      if (a[1] != L_SOL_SOCKET || !copy_in(a[4], &len, 4)) return -92;  // ENOPROTOOPT
      uint32_t need = 4;
      int opt = 0;
      switch (a[2]) {
        case 3: opt = SO_TYPE; break;
        case 4: opt = SO_ERROR; break;
        case 7: opt = SO_SNDBUF; break;
        case 8: opt = SO_RCVBUF; break;
        case 30: opt = SO_ACCEPTCONN; break;
        case 39: val[0] = AF_UNIX; break;
        case 16: break;             // SO_PASSCRED: off.
        case 17: need = 12; break;  // PID 0, UID 0, GID 0.
        default:
          // ENOTSOCK comes before ENOPROTOOPT.
          if (getsockopt(host, SOL_SOCKET, SO_TYPE, &opt, &hl) != 0) return lerr(errno);
          return -92;
      }
      if (opt != 0 && getsockopt(host, SOL_SOCKET, opt, &val[0], &hl) != 0) return lerr(errno);
      if (opt == 0 && getsockopt(host, SOL_SOCKET, SO_TYPE, &opt, &hl) != 0) return lerr(errno);
      if (len < need) return -L_EINVAL;
      return copy_out(a[3], val, need) && copy_out(a[4], &need, 4) ? 0 : -L_EFAULT;
    }
  }
  return -L_ENOSYS;
}

// ppoll, on a kqueue of its own: poll of the host does not report the
// shutdown of a socket that has unread data, and has no POLLRDHUP.
static int64_t do_ppoll(struct gthread* t, uint64_t fdsp, uint64_t n, uint64_t tsp) {
  const int16_t l_in = 0x1, l_out = 0x4, l_err = 0x8, l_hup = 0x10, l_nval = 0x20, l_rdhup = 0x2000;
  struct {
    int32_t fd;
    int16_t events, revents;
  } l[64];
  struct l_timespec ts;
  if (n > 64) return -L_EINVAL;
  if (n && !copy_in(fdsp, l, n * 8)) return -L_EFAULT;
  if (tsp && !copy_in(tsp, &ts, sizeof(ts))) return -L_EFAULT;
  int kq = kqueue();
  if (kq < 0) return lerr(errno);
  struct kevent ke;
  EV_SET(&ke, 0, EVFILT_USER, EV_ADD | EV_CLEAR, 0, 0, NULL);
  kevent(kq, &ke, 1, NULL, 0, NULL);
  int ready = 0;
  for (uint64_t i = 0; i < n; i++) {
    l[i].revents = 0;
    if (l[i].fd < 0) continue;
    int host = fd_pollable(l[i].fd);
    if (host < 0) {
      l[i].revents = l_nval;
      ready++;
      continue;
    }
    // Without POLLIN, the read filter reports only the end of the file:
    // the low-water mark is above the size of all buffers.
    bool in = l[i].events & l_in;
    EV_SET(&ke, host, EVFILT_READ, EV_ADD, in ? 0 : NOTE_LOWAT, in ? 0 : INT32_MAX, (void*)(uintptr_t)i);
    if (kevent(kq, &ke, 1, NULL, 0, NULL) < 0 && in) {
      // A file that is always ready, as a regular file.
      l[i].revents = l[i].events & (l_in | l_out);
      ready++;
      continue;
    }
    if (l[i].events & l_out) {
      EV_SET(&ke, host, EVFILT_WRITE, EV_ADD, 0, 0, (void*)(uintptr_t)i);
      kevent(kq, &ke, 1, NULL, 0, NULL);
    }
  }
  int64_t ret = 0;
  atomic_store(&t->wait_kq, kq + 1);
  while (ready == 0) {
    if (sig_ready(t)) {
      ret = -L_EINTR;
      break;
    }
    struct kevent kev[64];
    struct timespec hts = {.tv_sec = tsp ? ts.sec : 0, .tv_nsec = tsp ? ts.nsec : 0};
    int got = kevent(kq, NULL, 0, kev, 64, tsp ? &hts : NULL);
    if (got < 0) {
      ret = lerr(errno);
      break;
    }
    if (got == 0) break;  // Timeout.
    for (int k = 0; k < got; k++) {
      if (kev[k].filter == EVFILT_USER) continue;
      uint64_t i = (uint64_t)(uintptr_t)kev[k].udata;
      bool eof = kev[k].flags & EV_EOF;
      int16_t r = 0;
      if (kev[k].filter == EVFILT_READ) {
        if (l[i].events & l_in) r |= l_in;
        if (eof) r |= (l[i].events & l_rdhup) | l_hup;
      } else {
        r |= eof ? l_err | l_hup : l_out;
      }
      if (r != 0 && l[i].revents == 0) ready++;
      l[i].revents |= r;
    }
  }
  atomic_store(&t->wait_kq, 0);
  close(kq);
  if (ret < 0) return ret;
  if (n && !copy_out(fdsp, l, n * 8)) return -L_EFAULT;
  return ready;
}

// ---- Signals.
//
// A signal for a thread is a bit in pending. The thread gets it at its next
// exit: post_signal makes the vCPU exit, and stops a wait in the host. To
// start a handler, the host writes the Linux signal frame to the stack of
// the thread and changes the registers of the vCPU. rt_sigreturn loads the
// registers from the frame.

#define L_SIGILL 4
#define L_SIGTRAP 5
#define L_SIGBUS 7
#define L_SIGSEGV 11
#define L_SIGCHLD 17
#define L_SIGURG 23
#define L_SIGWINCH 28
#define L_SA_NODEFER 0x40000000ULL
#define L_SA_ONSTACK 0x08000000ULL
#define L_SA_RESTORER 0x04000000ULL
#define L_SS_DISABLE 2

struct l_sigaction {
  uint64_t handler, flags, restorer, mask;
};
static pthread_mutex_t sig_mu = PTHREAD_MUTEX_INITIALIZER;
static struct l_sigaction sigactions[65];
static _Atomic uint64_t signals_sent, signals_delivered, faults_delivered;

struct l_stack {
  uint64_t sp;
  uint32_t flags, pad;
  uint64_t size;
};

// The frame that a handler gets: struct rt_sigframe of Linux on arm64.
struct l_sigframe {
  struct {
    int32_t signo, err, code, pad;
    uint64_t addr;  // Or the PID and UID of the sender.
    uint8_t rest[104];
  } info;
  struct {
    uint64_t flags, link;
    struct l_stack stack;
    uint64_t sigmask;
    uint8_t unused[120];
    uint64_t pad;
    // struct sigcontext.
    uint64_t fault_address;
    uint64_t regs[31];
    uint64_t sp, pc, pstate;
    uint64_t pad2;
    // struct fpsimd_context, in the reserved space.
    struct {
      uint32_t magic, size, fpsr, fpcr;
      hv_simd_fp_uchar16_t vregs[32];
    } fp;
    uint8_t reserved[4096 - 528];
  } uc;
};
_Static_assert(offsetof(struct l_sigframe, uc) == 128, "siginfo size");
_Static_assert(offsetof(struct l_sigframe, uc.fault_address) == 128 + 176, "ucontext layout");
_Static_assert(offsetof(struct l_sigframe, uc.fp) == 128 + 176 + 288, "sigcontext layout");
#define FPSIMD_MAGIC 0x46508001
// The part of the frame that has data.
#define FRAME_USED (offsetof(struct l_sigframe, uc.reserved) + 16)

static void post_signal(struct gthread* target, int sig) {
  atomic_fetch_add(&signals_sent, 1);
  atomic_fetch_or(&target->pending, 1ULL << (sig - 1));
  hv_vcpu_t v = target->vcpu;
  hv_vcpus_exit(&v, 1);
  // Stop a wait of the thread.
  pthread_mutex_lock(&futex_mu);
  for (struct waiter* w = waiters; w; w = w->next) {
    if (w->t == target) pthread_cond_signal(&w->cond);
  }
  pthread_mutex_unlock(&futex_mu);
  int kq = atomic_load(&target->wait_kq);
  if (kq != 0) {
    struct kevent ke;
    EV_SET(&ke, 0, EVFILT_USER, 0, NOTE_TRIGGER, 0, NULL);
    kevent(kq - 1, &ke, 1, NULL, 0, NULL);
  }
  pthread_kill(target->pthread, SIGUSR1);
}

enum intr_state {
  INTR_CLEAN,   // A handler can start. *pc and *cpsr have the state.
  INTR_WAIT,    // Before the HVC of a vector: the vCPU exits again at once.
  INTR_INJECT,  // In an application, or in code that enters or leaves one.
};

// Gets the state of the program at the last exit.
static enum intr_state interrupted_state(hv_vcpu_t vcpu, uint64_t* pc, uint64_t* cpsr) {
  uint64_t at, vbar;
  CHECK(hv_vcpu_get_reg(vcpu, HV_REG_PC, &at));
  CHECK(hv_vcpu_get_reg(vcpu, HV_REG_CPSR, cpsr));
  if ((*cpsr & 0xf) != 5) return INTR_INJECT;
  *pc = at;
  if (at < SYS_VA) return INTR_CLEAN;
  if (at - STUB_VA < STUB_FLUSH) return INTR_CLEAN;
  // The program can have its own vectors. The vectors for EL1 have the
  // code of this layer: "hvc; eret".
  CHECK(hv_vcpu_get_sys_reg(vcpu, HV_SYS_REG_VBAR_EL1, &vbar));
  if (at - vbar >= 0x400) return INTR_INJECT;
  if ((at & 0x7f) != 4) return INTR_WAIT;
  // At the ERET of a vector: the state is in ELR_EL1 and SPSR_EL1.
  CHECK(hv_vcpu_get_sys_reg(vcpu, HV_SYS_REG_ELR_EL1, pc));
  CHECK(hv_vcpu_get_sys_reg(vcpu, HV_SYS_REG_SPSR_EL1, cpsr));
  return (*cpsr & 0xf) == 5 && *pc < SYS_VA ? INTR_CLEAN : INTR_INJECT;
}

// Starts the handler of sig in thread t. pc and cpsr are the state to
// return to. Returns false if the signal has no handler and is ignored.
static bool deliver(struct gthread* t, int sig, int code, uint64_t addr, uint64_t pc, uint64_t cpsr, bool sync) {
  hv_vcpu_t vcpu = t->vcpu;
  pthread_mutex_lock(&sig_mu);
  struct l_sigaction act = sigactions[sig];
  pthread_mutex_unlock(&sig_mu);
  if (act.handler == 1 || (act.handler == 0 && (sig == L_SIGURG || sig == L_SIGCHLD || sig == L_SIGWINCH))) {
    if (!sync) return false;
    act.handler = 0;
  }
  uint64_t sp = sysreg(vcpu, HV_SYS_REG_SP_EL1);
  uint64_t top = sp;
  if ((act.flags & L_SA_ONSTACK) && t->alt_size != 0 && !(t->alt_flags & L_SS_DISABLE) &&
      !(sp > t->alt_sp && sp <= t->alt_sp + t->alt_size)) {
    top = t->alt_sp + t->alt_size;
  }
  uint64_t frame = (top - sizeof(struct l_sigframe)) & ~0xfULL;
  static _Thread_local struct l_sigframe f;
  memset(&f, 0, FRAME_USED);
  f.info.signo = sig;
  f.info.code = code;
  f.info.addr = sync ? addr : 1;  // Sender: PID 1, UID 0.
  f.uc.stack.sp = t->alt_sp;
  f.uc.stack.flags = t->alt_flags;
  f.uc.stack.size = t->alt_size;
  f.uc.sigmask = t->mask;
  f.uc.fault_address = sync ? addr : 0;
  for (int i = 0; i < 31; i++) CHECK(hv_vcpu_get_reg(vcpu, (hv_reg_t)(HV_REG_X0 + i), &f.uc.regs[i]));
  f.uc.sp = sp;
  f.uc.pc = pc;
  f.uc.pstate = cpsr;
  f.uc.fp.magic = FPSIMD_MAGIC;
  f.uc.fp.size = 528;
  f.uc.fp.fpsr = (uint32_t)reg(vcpu, HV_REG_FPSR);
  f.uc.fp.fpcr = (uint32_t)reg(vcpu, HV_REG_FPCR);
  for (int i = 0; i < 32; i++) {
    CHECK(hv_vcpu_get_simd_fp_reg(vcpu, (hv_simd_fp_reg_t)(HV_SIMD_FP_REG_Q0 + i), &f.uc.fp.vregs[i]));
  }
  if (act.handler == 0 || !copy_out(frame, &f, FRAME_USED)) {
    fprintf(stderr, "thread %llu: signal %d and %s: code %d, address %#llx, PC %#llx, SP %#llx, LR %#llx\n",
            (unsigned long long)t->tid, sig, act.handler ? "no stack for the frame" : "no handler", code,
            (unsigned long long)addr, (unsigned long long)pc, (unsigned long long)sp,
            (unsigned long long)f.uc.regs[30]);
    print_stats();
    exit(128 + sig);
  }

  t->mask |= act.mask;
  if (!(act.flags & L_SA_NODEFER)) t->mask |= 1ULL << (sig - 1);
  CHECK(hv_vcpu_set_reg(vcpu, HV_REG_X0, (uint64_t)sig));
  CHECK(hv_vcpu_set_reg(vcpu, HV_REG_X1, frame));
  CHECK(hv_vcpu_set_reg(vcpu, HV_REG_X2, frame + offsetof(struct l_sigframe, uc)));
  CHECK(hv_vcpu_set_reg(vcpu, HV_REG_X30, (act.flags & L_SA_RESTORER) ? act.restorer : STUB_VA + STUB_SIGRET));
  CHECK(hv_vcpu_set_sys_reg(vcpu, HV_SYS_REG_SP_EL1, frame));
  CHECK(hv_vcpu_set_reg(vcpu, HV_REG_PC, act.handler));
  CHECK(hv_vcpu_set_reg(vcpu, HV_REG_CPSR, cpsr));
  atomic_fetch_add(sync ? &faults_delivered : &signals_delivered, 1);
  return true;
}

// Loads the state that the frame at SP has.
static void sigreturn(struct gthread* t) {
  hv_vcpu_t vcpu = t->vcpu;
  static _Thread_local struct l_sigframe f;
  if (!copy_in(sysreg(vcpu, HV_SYS_REG_SP_EL1), &f, FRAME_USED)) die("rt_sigreturn: no frame");
  t->mask = f.uc.sigmask;
  for (int i = 0; i < 31; i++) CHECK(hv_vcpu_set_reg(vcpu, (hv_reg_t)(HV_REG_X0 + i), f.uc.regs[i]));
  CHECK(hv_vcpu_set_sys_reg(vcpu, HV_SYS_REG_SP_EL1, f.uc.sp));
  CHECK(hv_vcpu_set_reg(vcpu, HV_REG_PC, f.uc.pc));
  // The program can change the flags only.
  CHECK(hv_vcpu_set_reg(vcpu, HV_REG_CPSR, (f.uc.pstate & 0xf0000000ULL) | 0x3c5));
  if (f.uc.fp.magic == FPSIMD_MAGIC) {
    CHECK(hv_vcpu_set_reg(vcpu, HV_REG_FPSR, f.uc.fp.fpsr));
    CHECK(hv_vcpu_set_reg(vcpu, HV_REG_FPCR, f.uc.fp.fpcr));
    for (int i = 0; i < 32; i++) {
      CHECK(hv_vcpu_set_simd_fp_reg(vcpu, (hv_simd_fp_reg_t)(HV_SIMD_FP_REG_Q0 + i), f.uc.fp.vregs[i]));
    }
  }
}

// Starts the handler of a pending signal, if the thread can get one now.
// If the thread is in an application, makes a virtual IRQ pending: the
// vectors of the program get it, and the program comes back to its EL1
// code.
static void deliver_pending(struct gthread* t) {
  for (;;) {
    uint64_t ready = atomic_load(&t->pending) & ~t->mask;
    if (ready == 0) return;
    uint64_t pc, cpsr;
    enum intr_state st = interrupted_state(t->vcpu, &pc, &cpsr);
    if (st == INTR_INJECT) {
      CHECK(hv_vcpu_set_pending_interrupt(t->vcpu, HV_INTERRUPT_TYPE_IRQ, true));
      t->irq = true;
      atomic_fetch_add(&irqs_injected, 1);
    }
    if (st != INTR_CLEAN) return;
    int sig = __builtin_ctzll(ready) + 1;
    atomic_fetch_and(&t->pending, ~(1ULL << (sig - 1)));
    const int si_tkill = -6;
    if (deliver(t, sig, si_tkill, 0, pc, cpsr, false)) return;
  }
}

// print_stats writes the counters of this program. It does so only with
// HVF_TRACE or HVF_STATS, because the standard error of this program is the
// standard error of the sandbox.
static void print_stats(void) {
  if (!trace && !getenv("HVF_STATS")) return;
  fprintf(stderr, "\n# host: %llu exits, %llu threads, %llu MiB of guest RAM in use, %d areas\n",
          (unsigned long long)exits_total, (unsigned long long)threads_made,
          (unsigned long long)(pool_used * PAGE >> 20), nvma);
  fprintf(stderr, "# memory: %llu pages given on the first access, %llu TLB flushes\n",
          (unsigned long long)demand_faults, (unsigned long long)flushes);
  fprintf(stderr, "# RAM: %llu MiB given back to the host%s, %llu MiB taken again\n",
          (unsigned long long)(hpages_released * HPAGE >> 20), release_off ? " (now off)" : "",
          (unsigned long long)(hpages_restored * HPAGE >> 20));
  fprintf(stderr, "# signals: %llu sent, %llu handlers started; %llu faults given to a handler; %llu IRQs\n",
          (unsigned long long)signals_sent, (unsigned long long)signals_delivered,
          (unsigned long long)faults_delivered, (unsigned long long)irqs_injected);
  fprintf(stderr, "# %llu exits with an unknown reason, run again\n", (unsigned long long)unknown_total);
  fprintf(stderr, "# system calls (number: count):");
  int kinds = 0;
  for (int i = 0; i < MAX_SYSNO; i++) {
    if (sys_count[i]) {
      fprintf(stderr, " %d:%llu", i, (unsigned long long)sys_count[i]);
      kinds++;
    }
  }
  fprintf(stderr, "\n# %d different system calls\n# not implemented (returned ENOSYS):", kinds);
  for (int i = 0; i < MAX_SYSNO; i++) {
    if (sys_unknown[i]) fprintf(stderr, " %d:%llu", i, (unsigned long long)sys_unknown[i]);
  }
  fprintf(stderr, "\n");
}

// ---- System calls.

#define PATH_LEN 1024

static bool host_regular(struct gfd* f) {
  if (f->regular == 0) {
    struct stat st;
    f->regular = fstat(f->host, &st) == 0 && S_ISREG(st.st_mode) ? 1 : -1;
  }
  return f->regular > 0;
}

#define BOUNCE_SIZE (1 << 20)
static _Thread_local uint8_t* bounce;

// Reads or writes the n areas vec of the program, each an address and a
// length, on a regular host file. off < 0: at the file position.
//
// The data goes through a buffer of this process, and not directly to the
// memory of the program. That memory can be a mapping of the same file.
// XNU does not return from a write to a file if a page of the source is a
// shared mapping of a page that the write changes, and the process then
// cannot end.
static int64_t regular_io(int host, uint64_t (*vec)[2], size_t n, int64_t off, bool wr) {
  if (!bounce && !(bounce = malloc(BOUNCE_SIZE))) return -L_ENOMEM;
  int64_t total = 0;
  size_t i = 0;
  uint64_t pos = 0;  // In vec[i].
  for (;;) {
    size_t fill = 0;
    bool fault = false;
    if (wr) {
      while (fill < BOUNCE_SIZE && i < n) {
        size_t take = vec[i][1] - pos < BOUNCE_SIZE - fill ? vec[i][1] - pos : BOUNCE_SIZE - fill;
        if (take == 0) {
          i++, pos = 0;
          continue;
        }
        if (!copy_in(vec[i][0] + pos, bounce + fill, take)) {
          fault = true;
          break;
        }
        fill += take, pos += take;
      }
    } else {
      for (size_t j = i; j < n && fill < BOUNCE_SIZE; j++) {
        uint64_t left = vec[j][1] - (j == i ? pos : 0);
        fill += left < BOUNCE_SIZE - fill ? left : BOUNCE_SIZE - fill;
      }
    }
    if (fill == 0) return total > 0 ? total : fault ? -L_EFAULT : 0;
    pthread_rwlock_rdlock(&hostfile_mu);
    ssize_t r;
    if (off < 0) r = wr ? write(host, bounce, fill) : read(host, bounce, fill);
    else r = wr ? pwrite(host, bounce, fill, off + total) : pread(host, bounce, fill, off + total);
    int e = errno;
    pthread_rwlock_unlock(&hostfile_mu);
    if (r < 0) return total > 0 ? total : lerr(e);
    if (!wr) {
      for (size_t left = (size_t)r, done = 0; left > 0;) {
        size_t take = vec[i][1] - pos < left ? vec[i][1] - pos : left;
        if (take == 0) {
          i++, pos = 0;
          continue;
        }
        if (!copy_out(vec[i][0] + pos, bounce + done, take)) return total > 0 ? total : -L_EFAULT;
        pos += take, done += take, left -= take;
      }
    }
    total += r;
    if ((size_t)r < fill || fault) return total;
  }
}

// Reads or writes [va, va+n) on a host file. off < 0: at the file position.
static int64_t host_io(int host, uint64_t va, uint64_t n, int64_t off, bool write) {
  struct iovec iov[MAX_IOV];
  size_t got;
  if (n == 0) return 0;
  // A write to the file reads the memory of the program.
  int cnt = uiov(va, n, !write, iov, &got);
  if (cnt < 0) return -L_EFAULT;
  ssize_t r;
  if (off < 0) r = write ? writev(host, iov, cnt) : readv(host, iov, cnt);
  else r = write ? pwritev(host, iov, cnt, off) : preadv(host, iov, cnt, off);
  return r < 0 ? lerr(errno) : r;
}

static int64_t do_rw(uint64_t nr, uint64_t a[6]) {
  bool write = nr == L_write || nr == L_pwrite64;
  bool at = nr == L_pread64 || nr == L_pwrite64;
  struct gfd* f = fd_get((int)a[0]);
  if (!f) return -L_EBADF;
  switch (f->kind) {
    case FD_HOST:
      if (host_regular(f)) {
        uint64_t vec[1][2] = {{a[1], a[2]}};
        return regular_io(f->host, vec, 1, at ? (int64_t)a[3] : -1, write);
      }
      return host_io(f->host, a[1], a[2], at ? (int64_t)a[3] : -1, write);
    case FD_EVENT:
      return event_io(f, a[1], write);
    case FD_MEMFD: {
      int64_t r = memfile_io(f->file, a[1], a[2], at ? a[3] : f->pos, write);
      if (r > 0 && !at) f->pos += (uint64_t)r;
      return r;
    }
    default:
      return -L_EINVAL;
  }
}

// Files of Linux that the host does not have. The program gets a memory
// file with the content.
static struct {
  const char* path;
  const char* content;
  size_t len;
} linux_files[] = {
    {"/proc/sys/vm/mmap_min_addr", "65536\n", 6},
    {"/proc/self/auxv", NULL, 0},
    {"/proc/cpuinfo", NULL, 0},
};

// The HWCAP bits of Linux and the sysctl of the host for each feature. The
// program runs on the CPU of the host.
static const struct {
  int bit;
  const char* sysctl;
} hwcaps[] = {
    {0, "hw.optional.floatingpoint"},  {1, "hw.optional.arm.AdvSIMD"},     {3, "hw.optional.arm.FEAT_AES"},
    {4, "hw.optional.arm.FEAT_PMULL"}, {5, "hw.optional.arm.FEAT_SHA1"},   {6, "hw.optional.arm.FEAT_SHA256"},
    {7, "hw.optional.arm.FEAT_CRC32"}, {8, "hw.optional.arm.FEAT_LSE"},    {9, "hw.optional.arm.FEAT_FP16"},
    {10, "hw.optional.arm.FEAT_FP16"}, {12, "hw.optional.arm.FEAT_RDM"},   {13, "hw.optional.arm.FEAT_JSCVT"},
    {14, "hw.optional.arm.FEAT_FCMA"}, {15, "hw.optional.arm.FEAT_LRCPC"}, {16, "hw.optional.arm.FEAT_DPB"},
    {17, "hw.optional.arm.FEAT_SHA3"}, {20, "hw.optional.arm.FEAT_DotProd"}, {21, "hw.optional.arm.FEAT_SHA512"},
    {23, "hw.optional.arm.FEAT_FHM"},  {24, "hw.optional.arm.FEAT_DIT"},   {25, "hw.optional.arm.FEAT_LSE2"},
    {26, "hw.optional.arm.FEAT_LRCPC2"}, {27, "hw.optional.arm.FEAT_FlagM"},
};

static uint64_t host_hwcap(void) {
  uint64_t cap = 0;
  for (size_t i = 0; i < sizeof(hwcaps) / sizeof(hwcaps[0]); i++) {
    uint32_t v = 0;
    size_t n = sizeof(v);
    if (sysctlbyname(hwcaps[i].sysctl, &v, &n, NULL, 0) == 0 && v != 0) cap |= 1ULL << hwcaps[i].bit;
  }
  return cap;
}

// Makes /proc/self/auxv and /proc/cpuinfo.
static void linux_files_init(const uint64_t* auxv, size_t auxv_len) {
  static uint8_t auxv_copy[256];
  static char cpuinfo[256];
  uint64_t tb = 0;
  size_t n = sizeof(tb);
  if (auxv_len > sizeof(auxv_copy)) die("the auxiliary vector is too long");
  memcpy(auxv_copy, auxv, auxv_len);
  linux_files[1].content = (const char*)auxv_copy;
  linux_files[1].len = auxv_len;
  sysctlbyname("hw.tbfrequency", &tb, &n, NULL, 0);
  // Linux shows two times the frequency of the timer as BogoMIPS. 0x61 is Apple.
  linux_files[2].len = (size_t)snprintf(cpuinfo, sizeof(cpuinfo),
                                        "processor\t: 0\nBogoMIPS\t: %.2f\nCPU implementer\t: 0x61\n"
                                        "CPU architecture: 8\nCPU variant\t: 0x0\nCPU part\t: 0x000\nCPU revision\t: 0\n",
                                        (double)(2 * tb) / 1e6);
  linux_files[2].content = cpuinfo;
}

// Returns true if the host must not see the path.
static bool linux_only(const char* path) {
  return strncmp(path, "/proc/", 6) == 0 || strncmp(path, "/sys/", 5) == 0 || strcmp(path, "/proc") == 0 ||
         strcmp(path, "/sys") == 0;
}

static int64_t do_open(uint64_t a[6]) {
  char path[PATH_LEN];
  if (!str_in(a[1], path, sizeof(path))) return -L_EFAULT;
  if (trace) fprintf(trace, "    open %s\n", path);
  for (size_t i = 0; i < sizeof(linux_files) / sizeof(linux_files[0]); i++) {
    if (strcmp(path, linux_files[i].path) != 0) continue;
    struct memfile* f = calloc(1, sizeof(*f));
    size_t n = linux_files[i].len;
    pthread_mutex_lock(&mm_mu);
    for (size_t o = 0; o < n; o += PAGE) {
      memcpy(ram_at(memfile_page(f, o / PAGE, true)), linux_files[i].content + o, n - o < PAGE ? n - o : PAGE);
    }
    pthread_mutex_unlock(&mm_mu);
    f->size = n;
    return fd_new(FD_MEMFD, -1, f, 0);
  }
  // The host is not Linux: it has no /proc and no /sys.
  if (linux_only(path)) return -L_ENOENT;
  int dirfd = (int)a[0] == -100 ? AT_FDCWD : fd_host((int)a[0]);
  int host = openat(dirfd, path, open_flags(a[2]), (mode_t)a[3]);
  if (host < 0) return lerr(errno);
  int fd = fd_new(FD_HOST, host, NULL, 0);
  if (fd < 0) close(host);
  return fd;
}

static int64_t do_stat(uint64_t nr, uint64_t a[6]) {
  struct stat st;
  struct l_stat l;
  uint64_t out;
  if (nr == L_fstat) {
    struct gfd* f = fd_get((int)a[0]);
    if (!f) return -L_EBADF;
    out = a[1];
    if (f->kind == FD_HOST) {
      if (fstat(f->host, &st) != 0) return lerr(errno);
    } else {
      memset(&st, 0, sizeof(st));
      st.st_mode = S_IFREG | 0600;
      st.st_blksize = PAGE;
      if (f->kind == FD_MEMFD) st.st_size = (off_t)f->file->size;
    }
  } else {
    char path[PATH_LEN];
    if (!str_in(a[1], path, sizeof(path))) return -L_EFAULT;
    out = a[2];
    const int l_at_empty_path = 0x1000, l_at_symlink_nofollow = 0x100;
    if (path[0] == 0 && (a[3] & l_at_empty_path)) {
      uint64_t b[6] = {a[0], a[2]};
      return do_stat(L_fstat, b);
    }
    if (trace) fprintf(trace, "    stat %s\n", path);
    if (linux_only(path)) return -L_ENOENT;
    int dirfd = (int)a[0] == -100 ? AT_FDCWD : fd_host((int)a[0]);
    if (fstatat(dirfd, path, &st, (a[3] & l_at_symlink_nofollow) ? AT_SYMLINK_NOFOLLOW : 0) != 0) return lerr(errno);
  }
  stat_to_linux(&st, &l);
  return copy_out(out, &l, sizeof(l)) ? 0 : -L_EFAULT;
}

static int64_t do_clock(uint64_t id, uint64_t out) {
  struct timespec now;
  // Linux clock IDs: 0 and 5 are the real time. The others count from the
  // start.
  clock_gettime(id == 0 || id == 5 ? CLOCK_REALTIME : CLOCK_MONOTONIC, &now);
  struct l_timespec ts = {now.tv_sec, now.tv_nsec};
  return copy_out(out, &ts, sizeof(ts)) ? 0 : -L_EFAULT;
}

// Stops this process when the parent process with the given ID ends.
static void* parent_watch(void* arg) {
  pid_t parent = (pid_t)(intptr_t)arg;
  int kq = kqueue();
  struct kevent ke;
  EV_SET(&ke, parent, EVFILT_PROC, EV_ADD | EV_ONESHOT, NOTE_EXIT, 0, NULL);
  if (kevent(kq, &ke, 1, NULL, 0, NULL) < 0 || getppid() != parent) _exit(137);
  while (kevent(kq, NULL, 0, &ke, 1, NULL) != 1) {
  }
  _exit(137);
}

// Does system call nr of thread t. Returns the result for X0.
// ---- Terminals.
//
// The termios of Linux and the termios of the host have different
// layouts, flag values and indexes of control characters. A set reads the
// termios of the host first and changes only what Linux can express.

struct flag_pair {
  uint32_t l;   // Linux
  tcflag_t h;   // host
};
static const struct flag_pair tty_iflags[] = {
    {01, IGNBRK}, {02, BRKINT}, {04, IGNPAR}, {010, PARMRK}, {020, INPCK}, {040, ISTRIP}, {0100, INLCR},
    {0200, IGNCR}, {0400, ICRNL}, {02000, IXON}, {04000, IXANY}, {010000, IXOFF}, {020000, IMAXBEL},
    {040000, IUTF8}, {0, 0}};
static const struct flag_pair tty_oflags[] = {{01, OPOST}, {04, ONLCR}, {010, OCRNL}, {020, ONOCR}, {040, ONLRET}, {0, 0}};
static const struct flag_pair tty_cflags[] = {
    {0100, CSTOPB}, {0200, CREAD}, {0400, PARENB}, {01000, PARODD}, {02000, HUPCL}, {04000, CLOCAL}, {0, 0}};
static const struct flag_pair tty_lflags[] = {
    {01, ISIG}, {02, ICANON}, {010, ECHO}, {020, ECHOE}, {040, ECHOK}, {0100, ECHONL}, {0200, NOFLSH},
    {0400, TOSTOP}, {01000, ECHOCTL}, {02000, ECHOPRT}, {04000, ECHOKE}, {010000, FLUSHO}, {040000, PENDIN},
    {0100000, IEXTEN}, {0200000, EXTPROC}, {0, 0}};
// Linux index, host index.
static const int tty_cc[][2] = {{0, VINTR}, {1, VQUIT}, {2, VERASE}, {3, VKILL}, {4, VEOF}, {5, VTIME},
                                {6, VMIN}, {8, VSTART}, {9, VSTOP}, {10, VSUSP}, {11, VEOL}, {12, VREPRINT},
                                {13, VDISCARD}, {14, VWERASE}, {15, VLNEXT}, {16, VEOL2}};

static uint32_t flags_to_linux(const struct flag_pair* p, tcflag_t h) {
  uint32_t l = 0;
  for (; p->l; p++) {
    if (h & p->h) l |= p->l;
  }
  return l;
}

static tcflag_t flags_to_host(const struct flag_pair* p, uint32_t l, tcflag_t h) {
  for (; p->l; p++) {
    if (l & p->l) h |= p->h;
    else h &= ~p->h;
  }
  return h;
}

struct l_termios2 {
  uint32_t iflag, oflag, cflag, lflag;
  uint8_t line, cc[19];
  uint32_t ispeed, ospeed;
};

static int64_t do_ioctl(int fd, uint64_t req, uint64_t arg) {
  struct gfd* f = fd_get(fd);
  if (!f) return -L_EBADF;
  if (f->kind != FD_HOST) return -L_ENOTTY;
  int host = f->host;
  struct termios t;
  struct l_termios2 l;
  switch (req) {
    case 0x5401:        // TCGETS
    case 0x802c542a: {  // TCGETS2
      if (tcgetattr(host, &t) != 0) return lerr(errno);
      memset(&l, 0, sizeof(l));
      l.iflag = flags_to_linux(tty_iflags, t.c_iflag);
      l.oflag = flags_to_linux(tty_oflags, t.c_oflag);
      // CSIZE of Linux is 060. B38400 is 017.
      tcflag_t size = t.c_cflag & CSIZE;
      l.cflag = flags_to_linux(tty_cflags, t.c_cflag) | (size == CS8 ? 060 : size == CS7 ? 040 : size == CS6 ? 020 : 0) | 017;
      l.lflag = flags_to_linux(tty_lflags, t.c_lflag);
      for (size_t i = 0; i < sizeof(tty_cc) / sizeof(tty_cc[0]); i++) l.cc[tty_cc[i][0]] = t.c_cc[tty_cc[i][1]];
      l.ispeed = l.ospeed = 38400;
      return copy_out(arg, &l, req == 0x5401 ? 36 : 44) ? 0 : -L_EFAULT;
    }
    case 0x5402: case 0x5403: case 0x5404:                  // TCSETS, TCSETSW, TCSETSF
    case 0x402c542b: case 0x402c542c: case 0x402c542d: {    // TCSETS2, TCSETSW2, TCSETSF2
      int how = (req & 0xff) == 0x02 || (req & 0xff) == 0x2b ? TCSANOW : (req & 0xff) == 0x03 || (req & 0xff) == 0x2c ? TCSADRAIN : TCSAFLUSH;
      if (!copy_in(arg, &l, 36)) return -L_EFAULT;
      if (tcgetattr(host, &t) != 0) return lerr(errno);
      t.c_iflag = flags_to_host(tty_iflags, l.iflag, t.c_iflag);
      t.c_oflag = flags_to_host(tty_oflags, l.oflag, t.c_oflag);
      t.c_cflag = flags_to_host(tty_cflags, l.cflag, t.c_cflag) & ~(tcflag_t)CSIZE;
      uint32_t size = l.cflag & 060;
      t.c_cflag |= size == 060 ? CS8 : size == 040 ? CS7 : size == 020 ? CS6 : CS5;
      t.c_lflag = flags_to_host(tty_lflags, l.lflag, t.c_lflag);
      for (size_t i = 0; i < sizeof(tty_cc) / sizeof(tty_cc[0]); i++) t.c_cc[tty_cc[i][1]] = l.cc[tty_cc[i][0]];
      return tcsetattr(host, how, &t) != 0 ? lerr(errno) : 0;
    }
    case 0x5413: {  // TIOCGWINSZ
      struct winsize w;
      if (ioctl(host, TIOCGWINSZ, &w) != 0) return lerr(errno);
      return copy_out(arg, &w, sizeof(w)) ? 0 : -L_EFAULT;
    }
    case 0x5414: {  // TIOCSWINSZ
      struct winsize w;
      if (!copy_in(arg, &w, sizeof(w))) return -L_EFAULT;
      return ioctl(host, TIOCSWINSZ, &w) != 0 ? lerr(errno) : 0;
    }
    case 0x541b:    // FIONREAD
    case 0x5411: {  // TIOCOUTQ
      int n = 0;
      if (ioctl(host, req == 0x541b ? FIONREAD : TIOCOUTQ, &n) != 0) return lerr(errno);
      return copy_out(arg, &n, sizeof(n)) ? 0 : -L_EFAULT;
    }
    case 0x540f: {  // TIOCGPGRP
      int32_t pg = tcgetpgrp(host);
      if (pg < 0) return lerr(errno);
      return copy_out(arg, &pg, sizeof(pg)) ? 0 : -L_EFAULT;
    }
    case 0x5410: {  // TIOCSPGRP
      int32_t pg;
      if (!copy_in(arg, &pg, sizeof(pg))) return -L_EFAULT;
      return tcsetpgrp(host, pg) != 0 ? lerr(errno) : 0;
    }
    default:
      return -L_ENOTTY;
  }
}

// ---- Confinement.

// Not in a public header that has no deprecation mark.
extern int sandbox_init(const char* profile, uint64_t flags, char** errorbuf);

// Adds an SBPL rule that allows the metadata of path to be read. kind is
// "literal" or "subpath".
static void profile_allow(char** buf, size_t* len, size_t* cap, const char* kind, const char* path) {
  size_t need = *len + 2 * strlen(path) + 64;
  if (need > *cap) {
    *cap = 2 * need;
    *buf = realloc(*buf, *cap);
    if (!*buf) die("out of memory");
  }
  char* p = *buf + *len;
  p += snprintf(p, *cap - *len, "(allow file-read-metadata (%s \"", kind);
  for (const char* c = path; *c; c++) {
    if (*c == '"' || *c == '\\') *p++ = '\\';
    *p++ = *c;
  }
  p += snprintf(p, *cap - (size_t)(p - *buf), "\"))\n");
  *len = (size_t)(p - *buf);
}

// Applies a Seatbelt profile to this process, at the time when the Sentry
// installs its seccomp filter on Linux. The profile denies all access to
// files by path, the start of programs, the network and IPC. Open file
// descriptors continue to work, and the Sentry gets more from the gofer.
//
// Seatbelt checks fstat of a file descriptor that is not open for reading
// as file-read-metadata of its path. Thus the profile allows that
// operation, and no other, for the files that are open now and for the
// directories in HVF_GOFER_DIRS (one real path on each line), which the
// gofer serves.
static int64_t confine(void) {
  static pthread_mutex_t mu = PTHREAD_MUTEX_INITIALIZER;
  static bool done;
  int64_t ret = 0;
  pthread_mutex_lock(&mu);
  if (!done) {
    size_t len = 0, cap = 4096;
    char* profile = malloc(cap);
    char path[MAXPATHLEN];
    char* err = NULL;
    if (!profile) die("out of memory");
    len = (size_t)snprintf(profile, cap, "(version 1)\n(deny default)\n");
    for (int fd = 0; fd < 4096; fd++) {
      if (fcntl(fd, F_GETPATH, path) == 0 && path[0] == '/') profile_allow(&profile, &len, &cap, "literal", path);
    }
    const char* dirs = getenv("HVF_GOFER_DIRS");
    while (dirs && *dirs) {
      size_t n = strcspn(dirs, "\n");
      if (n > 0 && n < sizeof(path) && dirs[0] == '/') {
        memcpy(path, dirs, n);
        path[n] = 0;
        profile_allow(&profile, &len, &cap, "subpath", path);
      }
      dirs += n + (dirs[n] != 0);
    }
    profile[len] = 0;
    if (sandbox_init(profile, 0, &err) != 0) {
      fprintf(stderr, "gvisor_hvf_host: cannot apply the Seatbelt profile: %s\n", err ? err : "?");
      ret = -L_EPERM;
    } else {
      // A check that the profile has effect.
      int fd = open("/etc/hosts", O_RDONLY);
      if (fd >= 0 || errno != EPERM) die("the Seatbelt profile does not deny the open of a file");
      done = true;
    }
    free(profile);
  }
  pthread_mutex_unlock(&mu);
  return ret;
}

static int64_t do_syscall(struct gthread* t, uint64_t nr, uint64_t a[6]) {
  hv_vcpu_t vcpu = t->vcpu;
  switch (nr) {
    case L_read:
    case L_write:
    case L_pread64:
    case L_pwrite64:
      return do_rw(nr, a);
    case L_writev:
    case L_readv:
    case L_pwritev:
    case L_preadv:
    case L_pwritev2:
    case L_preadv2: {
      int64_t total = 0;
      bool wr = nr == L_writev || nr == L_pwritev || nr == L_pwritev2;
      // An offset of -1 in preadv2 and pwritev2: the file position.
      bool at = nr != L_writev && nr != L_readv && (int64_t)a[3] != -1;
      struct gfd* vf = fd_get((int)a[0]);
      if (vf && vf->kind == FD_HOST && host_regular(vf)) {
        uint64_t vec[MAX_IOV][2];
        size_t n = a[2] < MAX_IOV ? a[2] : MAX_IOV;
        if (n > 0 && !copy_in(a[1], vec, n * 16)) return -L_EFAULT;
        return regular_io(vf->host, vec, n, at ? (int64_t)a[3] : -1, wr);
      }
      if (vf && vf->kind == FD_HOST) {
        // One call of the host: a socket gives one message for all vectors.
        struct iovec iov[MAX_IOV];
        int cnt = uiovs(a[1], a[2], !wr, iov);
        if (cnt < 0) return -L_EFAULT;
        ssize_t r;
        if (at) r = wr ? pwritev(vf->host, iov, cnt, (off_t)a[3]) : preadv(vf->host, iov, cnt, (off_t)a[3]);
        else r = wr ? writev(vf->host, iov, cnt) : readv(vf->host, iov, cnt);
        return r < 0 ? lerr(errno) : r;
      }
      for (uint64_t i = 0; i < a[2]; i++) {
        uint64_t v[2];
        if (!copy_in(a[1] + i * 16, v, 16)) return total ? total : -L_EFAULT;
        uint64_t b[6] = {a[0], v[0], v[1], a[3] + (uint64_t)total};
        int64_t r = do_rw(at ? (wr ? L_pwrite64 : L_pread64) : (wr ? L_write : L_read), b);
        if (r < 0) return total ? total : r;
        total += r;
        if ((uint64_t)r < v[1]) break;
      }
      return total;
    }
    case L_fstatfs: {
      // struct statfs of Linux: 15 fields of 8 bytes. The type is that of
      // a tmpfs for a memory file, and that of ext4 for a host file.
      uint64_t out[15] = {0};
      struct gfd* f = fd_get((int)a[0]);
      struct statfs sf;
      if (!f) return -L_EBADF;
      out[0] = f->kind == FD_MEMFD ? 0x01021994 : 0xef53;
      out[1] = PAGE;
      out[8] = 255;
      out[9] = PAGE;
      if (f->kind == FD_HOST && fstatfs(f->host, &sf) == 0) {
        out[2] = sf.f_blocks * sf.f_bsize / PAGE;
        out[3] = sf.f_bfree * sf.f_bsize / PAGE;
        out[4] = sf.f_bavail * sf.f_bsize / PAGE;
        out[5] = sf.f_files;
        out[6] = sf.f_ffree;
      }
      return copy_out(a[1], out, sizeof(out)) ? 0 : -L_EFAULT;
    }
    case L_lseek: {
      struct gfd* f = fd_get((int)a[0]);
      if (!f) return -L_EBADF;
      if (f->kind == FD_HOST) {
        off_t r = lseek(f->host, (off_t)a[1], (int)a[2]);
        return r < 0 ? lerr(errno) : r;
      }
      if (f->kind != FD_MEMFD) return -29;  // ESPIPE
      f->pos = a[2] == 0 ? a[1] : a[2] == 1 ? f->pos + a[1] : f->file->size + a[1];
      return (int64_t)f->pos;
    }
    case L_openat:
      return do_open(a);
    case L_fstat:
    case L_newfstatat:
      return do_stat(nr, a);
    case L_faccessat:
    case L_faccessat2: {
      char path[PATH_LEN];
      if (!str_in(a[1], path, sizeof(path))) return -L_EFAULT;
      if (trace) fprintf(trace, "    access %s\n", path);
      if (linux_only(path)) return -L_ENOENT;
      return faccessat((int)a[0] == -100 ? AT_FDCWD : fd_host((int)a[0]), path, (int)a[2], 0) ? lerr(errno) : 0;
    }
    case L_readlinkat: {
      char path[PATH_LEN];
      if (!str_in(a[1], path, sizeof(path))) return -L_EFAULT;
      if (trace) fprintf(trace, "    readlink %s\n", path);
      if (strcmp(path, "/proc/self/exe") == 0) {
        const char exe[] = "/runsc";
        size_t n = sizeof(exe) - 1 < a[3] ? sizeof(exe) - 1 : a[3];
        return copy_out(a[2], exe, n) ? (int64_t)n : -L_EFAULT;
      }
      return -L_ENOENT;
    }
    case L_getcwd: {
      const char cwd[] = "/";
      if (a[1] < sizeof(cwd)) return -L_ERANGE;
      return copy_out(a[0], cwd, sizeof(cwd)) ? (int64_t)sizeof(cwd) : -L_EFAULT;
    }
    case L_close: {
      pthread_mutex_lock(&fd_mu);
      struct gfd* f = fd_get((int)a[0]);
      int64_t r = -L_EBADF;
      if (f) {
        if (f->kind == FD_HOST && f->host > 2) close(f->host);
        f->kind = FD_FREE;
        r = 0;
      }
      pthread_mutex_unlock(&fd_mu);
      return r;
    }
    case L_dup:
    case L_dup3: {
      struct gfd* f = fd_get((int)a[0]);
      if (!f) return -L_EBADF;
      struct gfd copy = *f;
      if (copy.kind == FD_HOST) copy.host = dup(copy.host);
      if (nr == L_dup) {
        int fd = fd_new(copy.kind, copy.host, copy.file, 0);
        if (fd >= 0) fds[fd] = copy;
        return fd;
      }
      if (a[1] >= MAX_FDS) return -L_EBADF;
      uint64_t b[6] = {a[1]};
      do_syscall(t, L_close, b);
      fds[a[1]] = copy;
      return (int64_t)a[1];
    }
    case L_fcntl: {
      struct gfd* f = fd_get((int)a[0]);
      if (!f) return -L_EBADF;
      const uint64_t f_dupfd = 0, f_getfl = 3, f_setfl = 4, f_dupfd_cloexec = 1030, l_nonblock = 04000;
      if (a[1] == f_dupfd || a[1] == f_dupfd_cloexec) {
        int host = f->kind == FD_HOST ? dup(f->host) : f->host;
        int fd = fd_new(f->kind, host, f->file, (int)a[2]);
        if (fd >= 0) {
          fds[fd].ev = f->ev;
        } else if (f->kind == FD_HOST && host >= 0) {
          close(host);
        }
        return fd;
      }
      if (a[1] == f_getfl) {
        if (f->kind != FD_HOST) return 2 | (f->nonblock ? l_nonblock : 0);
        int h = fcntl(f->host, F_GETFL);
        return (h & O_ACCMODE) | ((h & O_NONBLOCK) ? l_nonblock : 0) | ((h & O_APPEND) ? 02000 : 0);
      }
      if (a[1] == f_setfl) {
        f->nonblock = a[2] & l_nonblock;
        if (f->kind == FD_HOST) {
          int h = fcntl(f->host, F_GETFL) & ~O_NONBLOCK;
          fcntl(f->host, F_SETFL, h | (f->nonblock ? O_NONBLOCK : 0));
        }
      }
      return 0;
    }
    case L_ioctl:
      return do_ioctl((int)a[0], a[1], a[2]);
    case L_pipe2: {
      int p[2];
      if (pipe(p) != 0) return lerr(errno);
      int32_t g[2] = {fd_new(FD_HOST, p[0], NULL, 0), fd_new(FD_HOST, p[1], NULL, 0)};
      return copy_out(a[0], g, sizeof(g)) ? 0 : -L_EFAULT;
    }
    case L_epoll_create1:
      return do_epoll_create();
    case L_eventfd2:
      return do_eventfd(a[0], a[1]);
    case L_epoll_ctl:
      return do_epoll_ctl((int)a[0], (int)a[1], (int)a[2], a[3]);
    case L_epoll_pwait:
      return do_epoll_wait(t, (int)a[0], a[1], (int)a[2], (int32_t)a[3]);
    case L_ppoll:
      return do_ppoll(t, a[0], a[1], a[2]);
    case L_socket: case L_socketpair: case L_bind: case L_listen: case L_accept: case L_connect:
    case L_getsockname: case L_getpeername: case L_sendto: case L_recvfrom: case L_setsockopt:
    case L_getsockopt: case L_shutdown: case L_sendmsg: case L_recvmsg: case L_accept4:
    case L_recvmmsg: case L_sendmmsg:
      return do_socket_call(nr, a);
    case L_seccomp:
      // A filter of Linux system calls has no function on this host. This
      // process confines itself in its place.
      return confine();
    case L_memfd_create: {
      struct memfile* f = calloc(1, sizeof(*f));
      return fd_new(FD_MEMFD, -1, f, 0);
    }
    case L_fsync:
    case L_fdatasync: {
      if (fd_memfile((int)a[0])) return 0;
      int host = fd_host((int)a[0]);
      if (host < 0) return -L_EBADF;
      return fsync(host) ? lerr(errno) : 0;
    }
    case L_ftruncate: {
      struct memfile* f = fd_memfile((int)a[0]);
      if (!f) {
        int host = fd_host((int)a[0]);
        if (host < 0) return -L_EBADF;
        pthread_rwlock_rdlock(&hostfile_mu);
        int64_t r = ftruncate(host, (off_t)a[1]) ? lerr(errno) : 0;
        pthread_rwlock_unlock(&hostfile_mu);
        return r;
      }
      f->size = a[1];
      return 0;
    }
    case L_fallocate: {
      struct memfile* f = fd_memfile((int)a[0]);
      const uint64_t punch_hole = 2;
      if (!f) {
        int host = fd_host((int)a[0]);
        struct stat st;
        if (host < 0) return -L_EBADF;
        if (a[1] & punch_hole) {
          // The range has full blocks of the file system (4 KiB on APFS).
          fpunchhole_t hole = {.fp_offset = (off_t)a[2], .fp_length = (off_t)a[3]};
          pthread_rwlock_rdlock(&hostfile_mu);
          int64_t r = fcntl(host, F_PUNCHHOLE, &hole) != 0 ? lerr(errno) : 0;
          pthread_rwlock_unlock(&hostfile_mu);
          return r;
        }
        if (a[1] != 0) return -95;  // EOPNOTSUPP
        // Mode 0: the file has the range. The file is sparse on the host.
        if (fstat(host, &st) != 0) return lerr(errno);
        if ((off_t)(a[2] + a[3]) > st.st_size && ftruncate(host, (off_t)(a[2] + a[3])) != 0) return lerr(errno);
        return 0;
      }
      if (a[1] & punch_hole) {
        // The pages stay in the file, with zero content. If the range is
        // large, a host page whose guest pages are all in the range, or
        // free, goes back to the host. The Sentry uses the pages of a
        // small range again soon, and the cost to take a host page back
        // is more than the cost to make its content zero.
        const uint64_t release_min = 1 << 20;
        bool release = !release_off && a[3] >= release_min;
        if (a[2] + a[3] < a[2]) return -L_EINVAL;
        pthread_mutex_lock(&mm_mu);
        uint64_t first = round_up(a[2]) / PAGE, last = (a[2] + a[3]) / PAGE;
        if (last > f->npages) last = f->npages;
        for (uint64_t n = first; n < last; n++) {
          if (f->pages[n]) page_flags[f->pages[n]] |= PG_PUNCH;
        }
        uint64_t run = 0, run_end = 0;
        for (uint64_t n = first; n < last; n++) {
          uint64_t page = (uint64_t)f->pages[n] * PAGE;
          if (!page) continue;
          uint64_t h = page & ~(HPAGE - 1);
          if (!release || !hpage_all(h, PG_PUNCH | PG_FREE)) {
            memset(ram_at(page), 0, PAGE);
          } else if (h == run_end) {
            run_end += HPAGE;
          } else if (h < run || h >= run_end) {
            if (run_end > run) ram_release(run, run_end);
            run = h;
            run_end = h + HPAGE;
          }
        }
        if (run_end > run) ram_release(run, run_end);
        for (uint64_t n = first; n < last; n++) {
          if (f->pages[n]) page_flags[f->pages[n]] &= (uint8_t)~PG_PUNCH;
        }
        pthread_mutex_unlock(&mm_mu);
      } else if (a[2] + a[3] > f->size) {
        f->size = a[2] + a[3];
      }
      return 0;
    }
    case L_mmap:
      return do_mmap(t, a[0], a[1], (int)a[2], (int)a[3], (int)a[4], a[5]);
    case L_munmap:
      return do_munmap(t, a[0], a[1]);
    case L_mprotect:
      return do_mprotect(t, a[0], a[1], (int)a[2]);
    case L_mseal:
      return do_mseal(a[0], a[1], a[2]);
    case L_madvise: {
      const uint64_t dontneed = 4, madv_free = 8;
      if (a[2] == dontneed || a[2] == madv_free) return do_dontneed(t, a[0], a[1]);
      return 0;
    }
    case L_brk:
      return 0;
    case L_rt_sigaction: {
      if (a[0] < 1 || a[0] > 64) return -L_EINVAL;
      struct l_sigaction new, old;
      if (a[1] && !copy_in(a[1], &new, sizeof(new))) return -L_EFAULT;
      pthread_mutex_lock(&sig_mu);
      old = sigactions[a[0]];
      if (a[1]) sigactions[a[0]] = new;
      pthread_mutex_unlock(&sig_mu);
      if (a[2] && !copy_out(a[2], &old, sizeof(old))) return -L_EFAULT;
      return 0;
    }
    case L_rt_sigprocmask: {
      uint64_t old = t->mask, set;
      if (a[1]) {
        if (!copy_in(a[1], &set, 8)) return -L_EFAULT;
        if (a[0] == 0) t->mask |= set;
        else if (a[0] == 1) t->mask &= ~set;
        else t->mask = set;
      }
      if (a[2] && !copy_out(a[2], &old, 8)) return -L_EFAULT;
      return 0;
    }
    case L_sigaltstack: {
      struct l_stack o = {t->alt_sp, t->alt_size ? t->alt_flags : L_SS_DISABLE, 0, t->alt_size}, n;
      if (a[0]) {
        if (!copy_in(a[0], &n, sizeof(n))) return -L_EFAULT;
        t->alt_sp = n.sp;
        t->alt_flags = n.flags;
        t->alt_size = (n.flags & L_SS_DISABLE) ? 0 : n.size;
      }
      if (a[1] && !copy_out(a[1], &o, sizeof(o))) return -L_EFAULT;
      return 0;
    }
    case L_kill:
    case L_tgkill: {
      uint64_t tid = nr == L_kill ? t->tid : a[1];
      int sig = (int)(nr == L_kill ? a[1] : a[2]);
      if (sig < 0 || sig > 64) return -L_EINVAL;
      pthread_mutex_lock(&threads_mu);
      struct gthread* target = tid < MAX_THREADS ? threads[tid] : NULL;
      if (target && sig != 0) post_signal(target, sig);
      pthread_mutex_unlock(&threads_mu);
      return target ? 0 : -L_ESRCH;
    }
    case L_getpid:
      return 1;
    case L_getppid:
    case L_getuid:
    case L_geteuid:
    case L_getgid:
    case L_getegid:
    case L_setsid:
    case L_umask:
    case L_set_robust_list:
    case L_setpriority:
    case L_getpriority:
    case L_chdir:
      return 0;
    case L_gettid:
    case L_set_tid_address:
      return (int64_t)t->tid;
    case L_sched_yield:
      sched_yield();
      return 0;
    case L_futex: {
      int op = (int)a[1] & 0x7f;
      if (op == 0) return futex_wait(t, a[0], (uint32_t)a[2], a[3]);
      if (op == 1) return futex_wake(a[0], (uint32_t)a[2]);
      return -L_ENOSYS;
    }
    case L_nanosleep: {
      struct l_timespec ts;
      if (!copy_in(a[0], &ts, sizeof(ts))) return -L_EFAULT;
      struct timespec req = {.tv_sec = ts.sec, .tv_nsec = ts.nsec};
      nanosleep(&req, NULL);
      return 0;
    }
    case L_clock_gettime:
      return do_clock(a[0], a[1]);
    case L_clock_getres: {
      struct l_timespec ts = {0, 1};
      return !a[1] || copy_out(a[1], &ts, sizeof(ts)) ? 0 : -L_EFAULT;
    }
    case L_gettimeofday: {
      struct timeval tv;
      gettimeofday(&tv, NULL);
      int64_t out[2] = {tv.tv_sec, tv.tv_usec};
      return copy_out(a[0], out, sizeof(out)) ? 0 : -L_EFAULT;
    }
    case L_sched_getaffinity: {
      // 4 CPUs.
      uint64_t set = 0xf;
      if (a[1] < 8) return -L_EINVAL;
      return copy_out(a[2], &set, 8) ? 8 : -L_EFAULT;
    }
    case L_getrandom: {
      uint8_t buf[256];
      for (uint64_t done = 0; done < a[1];) {
        size_t n = a[1] - done < sizeof(buf) ? a[1] - done : sizeof(buf);
        arc4random_buf(buf, n);
        if (!copy_out(a[0] + done, buf, n)) return -L_EFAULT;
        done += n;
      }
      return (int64_t)a[1];
    }
    case L_uname: {
      char u[6][65];
      memset(u, 0, sizeof(u));
      strcpy(u[0], "Linux");
      strcpy(u[1], "gvisor");
      strcpy(u[2], "6.12.0");
      strcpy(u[3], "#1 SMP");
      strcpy(u[4], "aarch64");
      return copy_out(a[0], u, sizeof(u)) ? 0 : -L_EFAULT;
    }
    case L_getrlimit:
    case L_prlimit64: {
      uint64_t out = nr == L_getrlimit ? a[1] : a[3];
      uint64_t res = nr == L_getrlimit ? a[0] : a[1];
      const uint64_t rlimit_nofile = 7;
      uint64_t lim[2] = {~0ULL, ~0ULL};
      if (res == rlimit_nofile) {
        // The limit of the host. The Sentry makes the limit of the
        // application from it.
        struct rlimit rl;
        if (getrlimit(RLIMIT_NOFILE, &rl) != 0) return lerr(errno);
        // Linux has no limit larger than this value (fs.nr_open).
        const uint64_t nr_open = 1 << 20;
        lim[0] = rl.rlim_cur < nr_open ? rl.rlim_cur : nr_open;
        lim[1] = rl.rlim_max < nr_open ? rl.rlim_max : nr_open;
      }
      return !out || copy_out(out, lim, sizeof(lim)) ? 0 : -L_EFAULT;
    }
    case L_prctl: {
      const uint64_t pr_set_name = 15, pr_set_no_new_privs = 38, pr_get_no_new_privs = 39, pr_set_dumpable = 4, pr_set_pdeathsig = 1;
      if (a[0] == pr_set_name || a[0] == pr_set_no_new_privs || a[0] == pr_set_dumpable) return 0;
      if (a[0] == pr_get_no_new_privs) return 1;
      if (a[0] == pr_set_pdeathsig) {
        // The host has no such signal. A thread waits for the end of the
        // parent process, and then stops this process.
        static atomic_flag started = ATOMIC_FLAG_INIT;
        pthread_t th;
        if (a[1] != 0 && !atomic_flag_test_and_set(&started)) {
          pthread_create(&th, NULL, parent_watch, (void*)(intptr_t)getppid());
        }
        return 0;
      }
      return -L_EINVAL;
    }
    case L_clone: {
      const uint64_t clone_vm = 0x100, clone_settls = 0x80000;
      if (!(a[0] & clone_vm)) {
        if (nr < MAX_SYSNO) atomic_fetch_add(&sys_unknown[nr], 1);
        return -L_ENOSYS;  // fork
      }
      struct gthread* c = calloc(1, sizeof(*c));
      c->mask = t->mask;
      for (int i = 0; i < 31; i++) c->x[i] = reg(vcpu, (hv_reg_t)(HV_REG_X0 + i));
      c->x[0] = 0;
      c->pc = sysreg(vcpu, HV_SYS_REG_ELR_EL1);
      c->cpsr = sysreg(vcpu, HV_SYS_REG_SPSR_EL1);
      c->sp = a[1];
      c->tpidr = (a[0] & clone_settls) ? a[3] : sysreg(vcpu, HV_SYS_REG_TPIDR_EL0);
      c->tid = atomic_fetch_add(&threads_made, 1) + 1;
      probe_spawn(thread_main, c);
      return (int64_t)c->tid;
    }
    case L_hvf_map_upper:
      return do_map_upper(a[0], a[1], a[2] != 0);
    case L_hvf_translate:
      return do_translate(a[0], a[1], a[2]);
    case L_hvf_alloc_contig:
      return do_alloc_contig(a[0]);
    case L_exit_group:
      print_stats();
      exit((int)a[0]);
    default:
      if (nr < MAX_SYSNO) atomic_fetch_add(&sys_unknown[nr], 1);
      return -L_ENOSYS;
  }
}

static void vcpu_setup(hv_vcpu_t vcpu, struct gthread* t) {
  probe_vcpu_reset(vcpu, t->pc);
  // TTBR0: 48 bits. TTBR1: 36 bits. 4 KiB granules, 36-bit IPA.
  const uint64_t tcr = 16ULL | (1ULL << 8) | (1ULL << 10) | (3ULL << 12) |
                       (28ULL << 16) | (1ULL << 24) | (1ULL << 26) | (3ULL << 28) | (2ULL << 30) |
                       (1ULL << 32);
  CHECK(hv_vcpu_set_sys_reg(vcpu, HV_SYS_REG_TCR_EL1, tcr));
  // As Linux does, EL0 can read CTR_EL0 (UCT), use DC ZVA (DZE) and use
  // the cache instructions (UCI). The other bits are RES1, M, C and I.
  const uint64_t sctlr = 0x30D00800ULL | (1 << 0) | (1 << 2) | (1 << 12) | (1 << 14) | (1 << 15) | (1 << 26);
  CHECK(hv_vcpu_set_sys_reg(vcpu, HV_SYS_REG_SCTLR_EL1, sctlr));
  CHECK(hv_vcpu_set_sys_reg(vcpu, HV_SYS_REG_TTBR0_EL1, pt_root));
  CHECK(hv_vcpu_set_sys_reg(vcpu, HV_SYS_REG_TTBR1_EL1, sys_root));
  CHECK(hv_vcpu_set_sys_reg(vcpu, HV_SYS_REG_VBAR_EL1, SYS_VA));
  CHECK(hv_vcpu_set_sys_reg(vcpu, HV_SYS_REG_SP_EL1, t->sp));
  CHECK(hv_vcpu_set_sys_reg(vcpu, HV_SYS_REG_TPIDR_EL0, t->tpidr));
  for (int i = 0; i < 31; i++) {
    CHECK(hv_vcpu_set_reg(vcpu, (hv_reg_t)(HV_REG_X0 + i), t->x[i]));
  }
  CHECK(hv_vcpu_set_reg(vcpu, HV_REG_CPSR, t->cpsr));
  // All memory types are normal memory. The program can read its thread
  // ID from TPIDR_EL1.
  CHECK(hv_vcpu_set_sys_reg(vcpu, HV_SYS_REG_MAIR_EL1, 0xffffffffffffffffULL));
  CHECK(hv_vcpu_set_sys_reg(vcpu, HV_SYS_REG_TPIDR_EL1, t->tid));
}

static void* thread_main(void* arg) {
  struct gthread* t = arg;
  hv_vcpu_t vcpu;
  hv_vcpu_exit_t* ex;
  CHECK(hv_vcpu_create(&vcpu, &ex, NULL));
  vcpu_setup(vcpu, t);
  t->vcpu = vcpu;
  t->ex = ex;
  t->pthread = pthread_self();
  pthread_mutex_lock(&threads_mu);
  if (t->tid < MAX_THREADS) threads[t->tid] = t;
  pthread_mutex_unlock(&threads_mu);
  int unknown_exits = 0;
  for (;;) {
    if (atomic_load(&t->pending) != 0) deliver_pending(t);
    CHECK(hv_vcpu_run(vcpu));
    atomic_fetch_add(&exits_total, 1);
    if (t->irq) {
      CHECK(hv_vcpu_set_pending_interrupt(vcpu, HV_INTERRUPT_TYPE_IRQ, false));
      t->irq = false;
    }
    if (ex->reason == HV_EXIT_REASON_VTIMER_ACTIVATED || ex->reason == HV_EXIT_REASON_CANCELED) {
      continue;
    }
    // Hypervisor.framework gives this exit, which has no documentation,
    // when the host must read a page of a file. The next run continues.
    if (ex->reason == HV_EXIT_REASON_UNKNOWN && ++unknown_exits <= 1000) {
      atomic_fetch_add(&unknown_total, 1);
      continue;
    }
    if (ex->reason != HV_EXIT_REASON_UNKNOWN) unknown_exits = 0;
    uint64_t esr = ex->exception.syndrome;
    uint64_t esr1 = sysreg(vcpu, HV_SYS_REG_ESR_EL1);
    uint64_t ec = ESR_EC(esr1);
    // A stage-2 fault in the RAM: the host page went back to the host.
    if (ex->reason == HV_EXIT_REASON_EXCEPTION && (ESR_EC(esr) == 0x24 || ESR_EC(esr) == 0x20) &&
        ex->exception.physical_address < RAM_SIZE) {
      // A second thread can have the same fault at the same time. The
      // counter stops a loop if the fault has another cause.
      if (ram_restore(ex->exception.physical_address)) {
        t->ram_faults = 0;
        continue;
      }
      if (++t->ram_faults < 64) continue;
    }
    // A stage-2 fault in the window: the program used a page of a mapping
    // of a host file that the file does not have, because the page is
    // after the end of the file. Linux gives SIGBUS.
    if (ex->reason == HV_EXIT_REASON_EXCEPTION && (ESR_EC(esr) == 0x24 || ESR_EC(esr) == 0x20) &&
        ex->exception.physical_address >= RAM_SIZE && ex->exception.physical_address < window_end) {
      uint64_t pc = reg(vcpu, HV_REG_PC), cpsr = reg(vcpu, HV_REG_CPSR);
      if ((cpsr & 0xf) == 5) {
        // From EL1: the signal goes to the handler of the program.
        const int bus_adrerr = 2;
        deliver(t, L_SIGBUS, bus_adrerr, ex->exception.virtual_address, pc, cpsr, true);
        continue;
      }
      if ((cpsr & 0xf) == 0) {
        // From EL0: the program gets a synchronous external abort from a
        // lower exception level, as from a processor that cannot read
        // the memory.
        const uint64_t il = 1ULL << 25, wnr = 1ULL << 6, external_abort = 0x10;
        CHECK(hv_vcpu_set_sys_reg(vcpu, HV_SYS_REG_ELR_EL1, pc));
        CHECK(hv_vcpu_set_sys_reg(vcpu, HV_SYS_REG_SPSR_EL1, cpsr));
        CHECK(hv_vcpu_set_sys_reg(vcpu, HV_SYS_REG_FAR_EL1, ex->exception.virtual_address));
        CHECK(hv_vcpu_set_sys_reg(vcpu, HV_SYS_REG_ESR_EL1, (ESR_EC(esr) << 26) | il | (esr & wnr) | external_abort));
        CHECK(hv_vcpu_set_reg(vcpu, HV_REG_PC, sysreg(vcpu, HV_SYS_REG_VBAR_EL1) + 0x400));
        CHECK(hv_vcpu_set_reg(vcpu, HV_REG_CPSR, 0x3c5));
        continue;
      }
    }
    // Vector 4: a synchronous exception from EL1 with SP_EL1.
    if (ex->reason != HV_EXIT_REASON_EXCEPTION || ESR_EC(esr) != EC_HVC64 || (esr & 0xffff) != 0x104) {
      fprintf(stderr,
              "thread %llu: unexpected exit: reason %u, syndrome %#llx, VA %#llx, IPA %#llx, PC %#llx; "
              "ESR_EL1 %#llx, ELR_EL1 %#llx, FAR_EL1 %#llx, SP_EL1 %#llx\n",
              (unsigned long long)t->tid, ex->reason, (unsigned long long)esr,
              (unsigned long long)ex->exception.virtual_address,
              (unsigned long long)ex->exception.physical_address,
              (unsigned long long)reg(vcpu, HV_REG_PC), (unsigned long long)esr1,
              (unsigned long long)sysreg(vcpu, HV_SYS_REG_ELR_EL1),
              (unsigned long long)sysreg(vcpu, HV_SYS_REG_FAR_EL1),
              (unsigned long long)sysreg(vcpu, HV_SYS_REG_SP_EL1));
      print_stats();
      exit(3);
    }
    if (ec == 0x25 || ec == 0x21) {
      // A page fault of the program.
      uint64_t far = sysreg(vcpu, HV_SYS_REG_FAR_EL1);
      bool stale = false;
      int code = handle_fault(far, ec == 0x25 && (esr1 & (1 << 6)), ec == 0x21, &stale);
      if (code == 0) {
        if (stale) {
          pthread_mutex_lock(&mm_mu);
          guest_flush(t);
          pthread_mutex_unlock(&mm_mu);
        }
        continue;  // The ERET of the vector does the access again.
      }
      deliver(t, L_SIGSEGV, code, far, sysreg(vcpu, HV_SYS_REG_ELR_EL1), sysreg(vcpu, HV_SYS_REG_SPSR_EL1), true);
      continue;
    }
    if (ec != 0x15) {
      // An exception of the program that is not a system call.
      int sig = ec == 0x3c ? L_SIGTRAP : ec == 0x22 || ec == 0x26 ? L_SIGBUS : L_SIGILL;
      deliver(t, sig, 1, sysreg(vcpu, HV_SYS_REG_FAR_EL1), sysreg(vcpu, HV_SYS_REG_ELR_EL1),
              sysreg(vcpu, HV_SYS_REG_SPSR_EL1), true);
      continue;
    }
    uint64_t nr = reg(vcpu, HV_REG_X8);
    uint64_t a[6];
    for (int i = 0; i < 6; i++) a[i] = reg(vcpu, (hv_reg_t)(HV_REG_X0 + i));
    if (nr < MAX_SYSNO) atomic_fetch_add(&sys_count[nr], 1);
    if (nr == L_exit) {
      if (trace) fprintf(trace, "[%llu] exit\n", (unsigned long long)t->tid);
      pthread_mutex_lock(&threads_mu);
      if (t->tid < MAX_THREADS) threads[t->tid] = NULL;
      pthread_mutex_unlock(&threads_mu);
      CHECK(hv_vcpu_destroy(vcpu));
      return NULL;
    }
    if (nr == L_rt_sigreturn) {
      sigreturn(t);
      continue;
    }
    int64_t ret = do_syscall(t, nr, a);
    if (trace) {
      fprintf(trace, "[%llu] syscall %llu(%#llx, %#llx, %#llx, %#llx, %#llx, %#llx) = %lld\n",
              (unsigned long long)t->tid, (unsigned long long)nr, (unsigned long long)a[0],
              (unsigned long long)a[1], (unsigned long long)a[2], (unsigned long long)a[3],
              (unsigned long long)a[4], (unsigned long long)a[5], (long long)ret);
    }
    CHECK(hv_vcpu_set_reg(vcpu, HV_REG_X0, (uint64_t)ret));
    // The vCPU continues at the ERET after the HVC.
  }
}

// ---- ELF.

struct elf_hdr {
  uint8_t ident[16];
  uint16_t type, machine;
  uint32_t version;
  uint64_t entry, phoff, shoff;
  uint32_t flags;
  uint16_t ehsize, phentsize, phnum, shentsize, shnum, shstrndx;
};
struct elf_phdr {
  uint32_t type, flags;
  uint64_t offset, vaddr, paddr, filesz, memsz, align;
};

static uint64_t elf_phdr_va, elf_phnum;

static uint64_t load_elf(const char* path) {
  int fd = open(path, O_RDONLY);
  struct stat st;
  if (fd < 0 || fstat(fd, &st) != 0) {
    perror(path);
    exit(1);
  }
  uint8_t* f = mmap(NULL, (size_t)st.st_size, PROT_READ, MAP_PRIVATE, fd, 0);
  if (f == MAP_FAILED) {
    perror("mmap ELF");
    exit(1);
  }
  struct elf_hdr* h = (struct elf_hdr*)f;
  if (memcmp(h->ident, "\x7f" "ELF", 4) != 0 || h->machine != 183 || h->type != 2) {
    fprintf(stderr, "%s: not a static arm64 ELF executable\n", path);
    exit(1);
  }
  for (int i = 0; i < h->phnum; i++) {
    struct elf_phdr* p = (struct elf_phdr*)(f + h->phoff + (uint64_t)i * h->phentsize);
    if (p->type == 6) elf_phdr_va = p->vaddr;  // PT_PHDR
    if (p->type != 1) continue;
    if (elf_phdr_va == 0 && p->offset <= h->phoff && h->phoff < p->offset + p->filesz) {
      elf_phdr_va = p->vaddr + h->phoff - p->offset;
    }
    // ELF flags: 1 execute, 2 write, 4 read.
    int prot = (p->flags & 4 ? 1 : 0) | (p->flags & 2 ? 2 : 0) | (p->flags & 1 ? 4 : 0);
    uint64_t start = p->vaddr & ~(PAGE - 1), end = round_up(p->vaddr + p->memsz);
    map_region(start, end, 3, NULL, 0);
    if (!copy_out(p->vaddr, f + p->offset, p->filesz)) die("cannot load a segment");
    do_mprotect(NULL, start, end - start, prot);
    if (trace) fprintf(trace, "# segment %#llx-%#llx, access %d\n", (unsigned long long)start, (unsigned long long)end, prot);
  }
  uint64_t entry = h->entry;
  elf_phnum = h->phnum;
  munmap(f, (size_t)st.st_size);
  close(fd);
  return entry;
}

static void nop_handler(int sig) { (void)sig; }

// SIGTERM: print the counts and stop.
static void term_handler(int sig) {
  (void)sig;
  print_stats();
  _exit(143);
}

#define MAX_ENV 128

int main(int argc, char** argv) {
  setvbuf(stdout, NULL, _IONBF, 0);
  if (argc < 2) {
    fprintf(stderr, "usage: %s ELF [ARG...]\n", argv[0]);
    return 2;
  }
  if (getenv("HVF_TRACE")) {
    trace = fopen(getenv("HVF_TRACE"), "w");
    if (trace) setvbuf(trace, NULL, _IOLBF, 0);
  }
  // The program gets the files that this process got from its parent, with
  // the same numbers.
  for (int fd = 3; fd < 64; fd++) {
    if (fcntl(fd, F_GETFD) != -1) fds[fd] = (struct gfd){.kind = FD_HOST, .host = fd};
  }
  // SIGUSR1 stops a system call of the host that waits. No SA_RESTART.
  struct sigaction sa = {.sa_handler = nop_handler};
  sigaction(SIGUSR1, &sa, NULL);
  signal(SIGPIPE, SIG_IGN);
  signal(SIGTERM, term_handler);
  CHECK(hv_vm_create(NULL));

  // Addresses of the host for all guest-physical addresses: the RAM, then
  // the window for host files.
  uint32_t ipa_bits = 36;
  hv_vm_config_get_default_ipa_size(&ipa_bits);
  window_end = 1ULL << (ipa_bits > 40 ? 40 : ipa_bits);
  if (window_end < RAM_SIZE) die("the guest-physical address space is too small");
  ram = mmap(NULL, window_end, PROT_NONE, MAP_ANON | MAP_PRIVATE, -1, 0);
  if (ram == MAP_FAILED || mprotect(ram, RAM_SIZE, PROT_READ | PROT_WRITE) != 0) {
    perror("mmap");
    return 1;
  }
  CHECK(hv_vm_map(ram, 0, RAM_SIZE, HV_MEMORY_READ | HV_MEMORY_WRITE | HV_MEMORY_EXEC));
  if ((uint64_t)getpagesize() != HPAGE || getenv("HVF_KEEP_RAM")) release_off = true;
  release_debug = getenv("HVF_RAM_DEBUG") != NULL;

  // The upper half: the vectors and the stub code, for EL1.
  uint64_t l1 = page_alloc(), l2 = page_alloc(), l3 = page_alloc();
  uint64_t vec_page = page_alloc(), stub_page = page_alloc();
  sys_root = l1;
  pt(l1)[0] = l2 | PTE_VALID;
  pt(l2)[0] = l3 | PTE_VALID;
  pt(l3)[0] = vec_page | PTE_AF | PTE_SH | PTE_RO | PTE_UXN | PTE_VALID;
  pt(l3)[1] = stub_page | PTE_AF | PTE_SH | PTE_RO | PTE_UXN | PTE_VALID;
  // Vectors: "hvc #(0x100+n); eret".
  uint32_t* vec = (uint32_t*)(ram + vec_page);
  for (uint32_t n = 0; n < 16; n++) {
    vec[n * 32] = 0xd4000002 | (0x100 + n) << 5;
    vec[n * 32 + 1] = 0xd69f03e0;
  }
  uint32_t* stub = (uint32_t*)(ram + stub_page);
  stub[STUB_SIGRET / 4] = 0xd2801168;      // mov x8, #139
  stub[STUB_SIGRET / 4 + 1] = 0xd4000001;  // svc #0
  stub[STUB_FLUSH / 4] = 0xd508831f;       // tlbi vmalle1is
  stub[STUB_FLUSH / 4 + 1] = 0xd5033b9f;   // dsb ish
  stub[STUB_FLUSH / 4 + 2] = 0xd5033fdf;   // isb
  stub[STUB_FLUSH / 4 + 3] = 0xd4000002 | HVC_FLUSHED << 5;
  pt_root = page_alloc();
  pool_used = 0;

  fds[0] = (struct gfd){.kind = FD_HOST, .host = 0};
  fds[1] = (struct gfd){.kind = FD_HOST, .host = 1};
  fds[2] = (struct gfd){.kind = FD_HOST, .host = 2};

  uint64_t entry = load_elf(argv[1]);

  // The initial stack: argc, argv, envp, auxv.
  map_region(STACK_TOP - STACK_SIZE, STACK_TOP, 3, NULL, 0);
  uint64_t strs = STACK_TOP - 0x10000;
  uint64_t init[64 + MAX_ENV + 24];
  int n = 0;
  if (argc - 1 > 64) {
    fprintf(stderr, "too many arguments\n");
    return 2;
  }
  uint8_t rnd[16];
  arc4random_buf(rnd, sizeof(rnd));
  copy_out(strs, rnd, sizeof(rnd));
  uint64_t str = strs + 16;
  init[n++] = (uint64_t)(argc - 1);
  for (int i = 1; i < argc; i++) {
    init[n++] = str;
    copy_out(str, argv[i], strlen(argv[i]) + 1);
    str += strlen(argv[i]) + 1;
  }
  init[n++] = 0;  // The end of argv.
  // The environment of this process is the environment of the program.
  extern char** environ;
  for (char** e = environ; *e && n < 64 + MAX_ENV; e++) {
    if (strncmp(*e, "HVF_", 4) == 0) continue;  // Settings of this layer.
    if (str + strlen(*e) + 1 > STACK_TOP - 16) break;
    init[n++] = str;
    copy_out(str, *e, strlen(*e) + 1);
    str += strlen(*e) + 1;
  }
  init[n++] = 0;  // The end of envp.
  const uint64_t auxv[] = {
      3, elf_phdr_va,  // AT_PHDR
      4, 56,           // AT_PHENT
      5, elf_phnum,    // AT_PHNUM
      9, entry,        // AT_ENTRY
      6, PAGE,    // AT_PAGESZ
      16, host_hwcap(),  // AT_HWCAP
      25, strs,   // AT_RANDOM
      0, 0,       // AT_NULL
  };
  linux_files_init(auxv, sizeof(auxv));
  memcpy(&init[n], auxv, sizeof(auxv));
  n += (int)(sizeof(auxv) / 8);
  uint64_t sp = (strs - (uint64_t)n * 8) & ~0xfULL;
  copy_out(sp, init, (size_t)n * 8);

  struct gthread* t = calloc(1, sizeof(*t));
  t->pc = entry;
  t->cpsr = 0x3c5;  // EL1h, interrupts masked.
  t->sp = sp;
  t->tid = 1;
  thread_main(t);
  // The main thread of the program called exit. Wait for exit_group.
  for (;;) pause();
}
