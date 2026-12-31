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

// Probe 12: a static linux/arm64 Go program at guest EL1.
//
// Question: can a Go program that is built for Linux run at guest EL1, with
// all of its memory in the guest, if the host does its Linux system calls?
// This is the base of a Sentry that is always in the guest.
//
// The guest has RAM at IPA 0 with an identity stage-1 map. The probe loads
// the ELF file into the RAM and starts it at EL1. An SVC of the program goes
// to the EL1 vector, which exits with HVC. The host does the system call,
// sets X0, and the vector returns with ERET. Each thread of the program
// (clone) is a host thread with its own vCPU.
//
// Usage: el1go ELF

#include <errno.h>
#include <fcntl.h>
#include <signal.h>
#include <mach/mach_time.h>
#include <stdatomic.h>
#include <stdbool.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/mman.h>
#include <sys/random.h>
#include <sys/stat.h>
#include <time.h>
#include <unistd.h>

#include "probe.h"

// Guest layout.
#define RAM_SIZE (16ULL << 30)
#define SYS_IPA (48ULL << 30)  // Page table and vectors.
#define SYS_SIZE 0x10000ULL
#define SYS_PT 0x0000ULL
#define SYS_VEC 0x4000ULL
#define SYS_SIGRET 0x8000ULL  // The code that returns from a signal handler.
#define MMAP_BASE (1ULL << 30)
#define GUEST_PAGE 0x4000ULL  // The page size that the program sees.

static uint8_t* ram;
static uint8_t* sysmem;

// Linux arm64 system call numbers.
enum {
  L_eventfd2 = 19, L_epoll_create1 = 20, L_epoll_ctl = 21, L_epoll_pwait = 22,
  L_fcntl = 25, L_openat = 56, L_close = 57, L_pipe2 = 59, L_read = 63,
  L_write = 64, L_readlinkat = 78, L_exit = 93, L_exit_group = 94,
  L_set_tid_address = 96, L_futex = 98, L_nanosleep = 101,
  L_clock_gettime = 113, L_sched_getaffinity = 123, L_sched_yield = 124,
  L_kill = 129, L_tgkill = 131, L_sigaltstack = 132, L_rt_sigaction = 134,
  L_rt_sigprocmask = 135, L_rt_sigreturn = 139, L_uname = 160, L_getpid = 172, L_gettid = 178,
  L_brk = 214, L_munmap = 215, L_clone = 220, L_mmap = 222, L_mprotect = 226,
  L_madvise = 233, L_prlimit64 = 261, L_getrandom = 278,
};
#define MAX_SYSNO 512
static _Atomic uint64_t sys_count[MAX_SYSNO];
static _Atomic uint64_t sys_unknown[MAX_SYSNO];
static _Atomic uint64_t threads_made = 1;
static _Atomic uint64_t exits_total;

// Linux errno values.
#define L_ENOENT 2
#define L_ESRCH 3
#define L_EINTR 4
#define L_EAGAIN 11
#define L_ENOMEM 12
#define L_EINVAL 22
#define L_ENOSYS 38
#define L_ETIMEDOUT 110

struct l_timespec {
  int64_t sec, nsec;
};

static void* g2h(uint64_t addr) { return ram + addr; }

struct gthread {
  uint64_t x[31];
  uint64_t pc, cpsr, sp, tpidr;
  uint64_t tid;
  hv_vcpu_t vcpu;
  pthread_t pthread;
  // Signals.
  uint64_t mask;
  _Atomic uint64_t pending;
  uint64_t alt_sp, alt_size;
  uint32_t alt_flags;
};

#define MAX_THREADS 4096
static pthread_mutex_t threads_mu = PTHREAD_MUTEX_INITIALIZER;
static struct gthread* threads[MAX_THREADS];

// Returns true if thread t has a signal that it can get now.
static bool sig_ready(struct gthread* t) {
  return (atomic_load(&t->pending) & ~t->mask) != 0;
}

// Sets the access of [addr, addr+len) in the RAM. prot has Linux PROT_*
// bits.
static void protect(uint64_t addr, uint64_t len, int prot) {
  hv_memory_flags_t f = 0;
  if (prot & 1) f |= HV_MEMORY_READ;
  if (prot & 2) f |= HV_MEMORY_WRITE;
  if (prot & 4) f |= HV_MEMORY_EXEC;
  CHECK(hv_vm_protect(addr, len, f));
}

// ---- mmap: a bump allocator in the RAM. The newest mapping can be removed.

static pthread_mutex_t mm_mu = PTHREAD_MUTEX_INITIALIZER;
static uint64_t mm_next = MMAP_BASE;
static uint64_t mm_peak = MMAP_BASE;
// Addresses at and above mm_dirty were never given out with access, so
// they are zero.
static uint64_t mm_dirty = MMAP_BASE;

static uint64_t round_up(uint64_t x) {
  return (x + GUEST_PAGE - 1) & ~(GUEST_PAGE - 1);
}

static int64_t do_mmap(uint64_t addr, uint64_t len, int prot, int flags) {
  const int l_map_fixed = 0x10;
  len = round_up(len);
  pthread_mutex_lock(&mm_mu);
  int64_t ret;
  if (flags & l_map_fixed) {
    // A new mapping over a range that the program has: its content is
    // zero.
    if (addr + len > mm_next || addr < MMAP_BASE) {
      ret = -L_ENOMEM;
    } else {
      if (addr < mm_dirty) {
        memset(g2h(addr), 0, (addr + len < mm_dirty ? addr + len : mm_dirty) - addr);
      }
      if (prot != 0 && addr + len > mm_dirty) mm_dirty = addr + len;
      ret = (int64_t)addr;
      protect(addr, len, prot);
    }
  } else if (mm_next + len > RAM_SIZE) {
    ret = -L_ENOMEM;
  } else {
    ret = (int64_t)mm_next;
    if (mm_next < mm_dirty) memset(g2h(mm_next), 0, (mm_next + len < mm_dirty ? mm_next + len : mm_dirty) - mm_next);
    mm_next += len;
    if (prot != 0 && mm_next > mm_dirty) mm_dirty = mm_next;
    protect((uint64_t)ret, len, prot);
    if (mm_next > mm_peak) mm_peak = mm_next;
  }
  pthread_mutex_unlock(&mm_mu);
  return ret;
}

static int64_t do_mprotect(uint64_t addr, uint64_t len, int prot) {
  len = round_up(len);
  if (addr % GUEST_PAGE != 0 || addr + len > RAM_SIZE) return -L_EINVAL;
  pthread_mutex_lock(&mm_mu);
  if (prot != 0 && addr >= MMAP_BASE && addr + len > mm_dirty) mm_dirty = addr + len;
  protect(addr, len, prot);
  pthread_mutex_unlock(&mm_mu);
  return 0;
}

static int64_t do_munmap(uint64_t addr, uint64_t len) {
  len = round_up(len);
  pthread_mutex_lock(&mm_mu);
  if (addr >= MMAP_BASE && addr + len <= mm_next) protect(addr, len, 0);
  if (addr + len == mm_next && addr >= MMAP_BASE) mm_next = addr;
  pthread_mutex_unlock(&mm_mu);
  return 0;
}

// ---- futex.

struct waiter {
  uint64_t addr;
  struct gthread* t;
  pthread_cond_t cond;
  bool woken;
  struct waiter* next;
};
static pthread_mutex_t futex_mu = PTHREAD_MUTEX_INITIALIZER;
static struct waiter* waiters;

static int64_t futex_wait(struct gthread* t, uint64_t addr, uint32_t val, uint64_t timeout) {
  struct waiter w = {.addr = addr, .t = t, .woken = false};
  pthread_cond_init(&w.cond, NULL);
  int64_t ret = 0;
  pthread_mutex_lock(&futex_mu);
  if (atomic_load((_Atomic uint32_t*)g2h(addr)) != val) {
    pthread_mutex_unlock(&futex_mu);
    return -L_EAGAIN;
  }
  w.next = waiters;
  waiters = &w;
  if (timeout != 0) {
    struct l_timespec* ts = g2h(timeout);
    struct timespec rel = {.tv_sec = ts->sec, .tv_nsec = ts->nsec};
    ret = -L_EINTR;
    while (!w.woken && !sig_ready(t)) {
      if (pthread_cond_timedwait_relative_np(&w.cond, &futex_mu, &rel) == ETIMEDOUT) {
        ret = -L_ETIMEDOUT;
        break;
      }
    }
  } else {
    ret = -L_EINTR;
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
  int64_t woke = 0;
  pthread_mutex_lock(&futex_mu);
  struct waiter** p = &waiters;
  while (*p && (uint32_t)woke < n) {
    struct waiter* w = *p;
    if (w->addr == addr) {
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

// ---- epoll with one eventfd. The Go runtime waits in epoll_pwait for
// timers, and writes to the eventfd to stop the wait.

#define FD_EPOLL 100
#define FD_EVENT 101
static pthread_mutex_t ep_mu = PTHREAD_MUTEX_INITIALIZER;
static pthread_cond_t ep_cond = PTHREAD_COND_INITIALIZER;
static bool ep_pending;
static uint64_t ep_data;

struct l_epoll_event {
  uint32_t events;
  uint32_t pad;
  uint64_t data;
};

static int64_t epoll_wait_event(struct gthread* t, uint64_t events, int64_t timeout_ms) {
  int64_t n = 0;
  pthread_mutex_lock(&ep_mu);
  if (!ep_pending && timeout_ms != 0 && !sig_ready(t)) {
    if (timeout_ms < 0) {
      while (!ep_pending && !sig_ready(t)) pthread_cond_wait(&ep_cond, &ep_mu);
    } else {
      struct timespec rel = {.tv_sec = timeout_ms / 1000, .tv_nsec = (timeout_ms % 1000) * 1000000};
      pthread_cond_timedwait_relative_np(&ep_cond, &ep_mu, &rel);
    }
  }
  if (ep_pending) {
    struct l_epoll_event* e = g2h(events);
    e->events = 1;  // EPOLLIN
    e->data = ep_data;
    n = 1;
  } else if (sig_ready(t)) {
    n = -L_EINTR;
  }
  pthread_mutex_unlock(&ep_mu);
  return n;
}

static void event_set(bool pending) {
  pthread_mutex_lock(&ep_mu);
  ep_pending = pending;
  if (pending) pthread_cond_broadcast(&ep_cond);
  pthread_mutex_unlock(&ep_mu);
}

// ---- Threads.

static void* thread_main(void* arg);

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

static void print_stats(void);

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
  pthread_mutex_lock(&ep_mu);
  pthread_cond_broadcast(&ep_cond);
  pthread_mutex_unlock(&ep_mu);
  pthread_kill(target->pthread, SIGUSR1);
}

// Gets the state of the program at the last exit. Returns false if the
// vCPU is at a place where a handler cannot start: before the HVC of a
// vector, or not in EL1 code of the program.
static bool interrupted_state(hv_vcpu_t vcpu, uint64_t* pc, uint64_t* cpsr) {
  uint64_t vbar, at;
  CHECK(hv_vcpu_get_reg(vcpu, HV_REG_PC, &at));
  CHECK(hv_vcpu_get_sys_reg(vcpu, HV_SYS_REG_VBAR_EL1, &vbar));
  if (at - vbar < 0x800) {
    if ((at & 0x7f) != 4) return false;
    // At the ERET of a vector: the state is in ELR_EL1 and SPSR_EL1.
    CHECK(hv_vcpu_get_sys_reg(vcpu, HV_SYS_REG_ELR_EL1, pc));
    CHECK(hv_vcpu_get_sys_reg(vcpu, HV_SYS_REG_SPSR_EL1, cpsr));
    return (*cpsr & 0xf) == 5;
  }
  if (at - vbar < 0x4000) return false;
  *pc = at;
  CHECK(hv_vcpu_get_reg(vcpu, HV_REG_CPSR, cpsr));
  return (*cpsr & 0xf) == 5;
}

// Starts the handler of sig in thread t. pc and cpsr are the state to
// return to. Returns false if the signal has no handler and is ignored.
static bool deliver(hv_vcpu_t vcpu, struct gthread* t, int sig, int code, uint64_t addr,
                    uint64_t pc, uint64_t cpsr, bool sync) {
  pthread_mutex_lock(&sig_mu);
  struct l_sigaction act = sigactions[sig];
  pthread_mutex_unlock(&sig_mu);
  if (act.handler == 1 || (act.handler == 0 && (sig == L_SIGURG || sig == L_SIGCHLD || sig == L_SIGWINCH))) {
    if (!sync) return false;
    act.handler = 0;
  }
  uint64_t sp;
  CHECK(hv_vcpu_get_sys_reg(vcpu, HV_SYS_REG_SP_EL1, &sp));
  if (act.handler == 0) {
    fprintf(stderr, "thread %llu: signal %d with no handler: code %d, address %#llx, PC %#llx, SP %#llx\n",
            (unsigned long long)t->tid, sig, code, (unsigned long long)addr,
            (unsigned long long)pc, (unsigned long long)sp);
    print_stats();
    exit(128 + sig);
  }
  uint64_t top = sp;
  if ((act.flags & L_SA_ONSTACK) && t->alt_size != 0 && !(t->alt_flags & L_SS_DISABLE) &&
      !(sp > t->alt_sp && sp <= t->alt_sp + t->alt_size)) {
    top = t->alt_sp + t->alt_size;
  }
  uint64_t frame = (top - sizeof(struct l_sigframe)) & ~0xfULL;
  struct l_sigframe* f = g2h(frame);
  memset(f, 0, sizeof(*f));
  f->info.signo = sig;
  f->info.code = code;
  f->info.addr = sync ? addr : 1;  // Sender: PID 1, UID 0.
  f->uc.stack.sp = t->alt_sp;
  f->uc.stack.flags = t->alt_flags;
  f->uc.stack.size = t->alt_size;
  f->uc.sigmask = t->mask;
  f->uc.fault_address = sync ? addr : 0;
  for (int i = 0; i < 31; i++) CHECK(hv_vcpu_get_reg(vcpu, (hv_reg_t)(HV_REG_X0 + i), &f->uc.regs[i]));
  f->uc.sp = sp;
  f->uc.pc = pc;
  f->uc.pstate = cpsr;
  f->uc.fp.magic = FPSIMD_MAGIC;
  f->uc.fp.size = 528;
  uint64_t r;
  CHECK(hv_vcpu_get_reg(vcpu, HV_REG_FPSR, &r));
  f->uc.fp.fpsr = (uint32_t)r;
  CHECK(hv_vcpu_get_reg(vcpu, HV_REG_FPCR, &r));
  f->uc.fp.fpcr = (uint32_t)r;
  for (int i = 0; i < 32; i++) {
    CHECK(hv_vcpu_get_simd_fp_reg(vcpu, (hv_simd_fp_reg_t)(HV_SIMD_FP_REG_Q0 + i), &f->uc.fp.vregs[i]));
  }

  t->mask |= act.mask;
  if (!(act.flags & L_SA_NODEFER)) t->mask |= 1ULL << (sig - 1);
  CHECK(hv_vcpu_set_reg(vcpu, HV_REG_X0, (uint64_t)sig));
  CHECK(hv_vcpu_set_reg(vcpu, HV_REG_X1, frame));
  CHECK(hv_vcpu_set_reg(vcpu, HV_REG_X2, frame + offsetof(struct l_sigframe, uc)));
  CHECK(hv_vcpu_set_reg(vcpu, HV_REG_X30, (act.flags & L_SA_RESTORER) ? act.restorer : SYS_IPA + SYS_SIGRET));
  CHECK(hv_vcpu_set_sys_reg(vcpu, HV_SYS_REG_SP_EL1, frame));
  CHECK(hv_vcpu_set_reg(vcpu, HV_REG_PC, act.handler));
  CHECK(hv_vcpu_set_reg(vcpu, HV_REG_CPSR, cpsr));
  atomic_fetch_add(sync ? &faults_delivered : &signals_delivered, 1);
  return true;
}

// Loads the state that the frame at SP has.
static void sigreturn(hv_vcpu_t vcpu, struct gthread* t) {
  uint64_t sp;
  CHECK(hv_vcpu_get_sys_reg(vcpu, HV_SYS_REG_SP_EL1, &sp));
  struct l_sigframe* f = g2h(sp);
  t->mask = f->uc.sigmask;
  for (int i = 0; i < 31; i++) CHECK(hv_vcpu_set_reg(vcpu, (hv_reg_t)(HV_REG_X0 + i), f->uc.regs[i]));
  CHECK(hv_vcpu_set_sys_reg(vcpu, HV_SYS_REG_SP_EL1, f->uc.sp));
  CHECK(hv_vcpu_set_reg(vcpu, HV_REG_PC, f->uc.pc));
  // The program can change the flags only.
  CHECK(hv_vcpu_set_reg(vcpu, HV_REG_CPSR, (f->uc.pstate & 0xf0000000ULL) | 0x3c5));
  if (f->uc.fp.magic == FPSIMD_MAGIC) {
    CHECK(hv_vcpu_set_reg(vcpu, HV_REG_FPSR, f->uc.fp.fpsr));
    CHECK(hv_vcpu_set_reg(vcpu, HV_REG_FPCR, f->uc.fp.fpcr));
    for (int i = 0; i < 32; i++) {
      CHECK(hv_vcpu_set_simd_fp_reg(vcpu, (hv_simd_fp_reg_t)(HV_SIMD_FP_REG_Q0 + i), f->uc.fp.vregs[i]));
    }
  }
}

// Starts the handler of a pending signal, if the thread can get one now.
static void deliver_pending(hv_vcpu_t vcpu, struct gthread* t) {
  for (;;) {
    uint64_t ready = atomic_load(&t->pending) & ~t->mask;
    if (ready == 0) return;
    uint64_t pc, cpsr;
    if (!interrupted_state(vcpu, &pc, &cpsr)) return;
    int sig = __builtin_ctzll(ready) + 1;
    atomic_fetch_and(&t->pending, ~(1ULL << (sig - 1)));
    const int si_tkill = -6;
    if (deliver(vcpu, t, sig, si_tkill, 0, pc, cpsr, false)) return;
  }
}

static void print_stats(void) {
  fprintf(stderr, "\n# host: %llu exits, %llu threads, mmap peak %llu MiB\n",
          (unsigned long long)exits_total, (unsigned long long)threads_made,
          (unsigned long long)((mm_peak - MMAP_BASE) >> 20));
  fprintf(stderr, "# signals: %llu sent, %llu handlers started; %llu faults given to a handler\n",
          (unsigned long long)signals_sent, (unsigned long long)signals_delivered,
          (unsigned long long)faults_delivered);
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

// Does system call nr of thread t. Returns the result for X0.
static int64_t do_syscall(hv_vcpu_t vcpu, struct gthread* t, uint64_t nr, uint64_t a[6]) {
  switch (nr) {
    case L_write:
      if (a[0] == 1 || a[0] == 2) return write((int)a[0], g2h(a[1]), a[2]);
      if (a[0] == FD_EVENT) {
        event_set(true);
        return 8;
      }
      return -L_EINVAL;
    case L_read:
      if (a[0] == FD_EVENT) {
        event_set(false);
        *(uint64_t*)g2h(a[1]) = 1;
        return 8;
      }
      return 0;
    case L_epoll_create1:
      return FD_EPOLL;
    case L_eventfd2:
      return FD_EVENT;
    case L_epoll_ctl:
      if (a[2] == FD_EVENT && a[3]) ep_data = ((struct l_epoll_event*)g2h(a[3]))->data;
      return 0;
    case L_epoll_pwait:
      return epoll_wait_event(t, a[1], (int32_t)a[3]);
    case L_openat:
    case L_readlinkat:
      return -L_ENOENT;
    case L_close:
    case L_fcntl:
    case L_sched_yield:
    case L_brk:
      if (nr == L_sched_yield) sched_yield();
      return 0;
    case L_mprotect:
      return do_mprotect(a[0], a[1], (int)a[2]);
    case L_rt_sigaction: {
      if (a[0] < 1 || a[0] > 64) return -L_EINVAL;
      pthread_mutex_lock(&sig_mu);
      if (a[2]) memcpy(g2h(a[2]), &sigactions[a[0]], sizeof(struct l_sigaction));
      if (a[1]) memcpy(&sigactions[a[0]], g2h(a[1]), sizeof(struct l_sigaction));
      pthread_mutex_unlock(&sig_mu);
      return 0;
    }
    case L_rt_sigprocmask: {
      uint64_t old = t->mask;
      if (a[1]) {
        uint64_t set = *(uint64_t*)g2h(a[1]);
        if (a[0] == 0) t->mask |= set;
        else if (a[0] == 1) t->mask &= ~set;
        else t->mask = set;
      }
      if (a[2]) *(uint64_t*)g2h(a[2]) = old;
      return 0;
    }
    case L_sigaltstack: {
      if (a[1]) {
        struct l_stack* o = g2h(a[1]);
        o->sp = t->alt_sp;
        o->flags = t->alt_size ? t->alt_flags : L_SS_DISABLE;
        o->size = t->alt_size;
      }
      if (a[0]) {
        struct l_stack* n = g2h(a[0]);
        t->alt_sp = n->sp;
        t->alt_flags = n->flags;
        t->alt_size = (n->flags & L_SS_DISABLE) ? 0 : n->size;
      }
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
    case L_gettid:
    case L_set_tid_address:
      return (int64_t)t->tid;
    case L_mmap:
      return do_mmap(a[0], a[1], (int)a[2], (int)a[3]);
    case L_munmap:
      return do_munmap(a[0], a[1]);
    case L_madvise:
      // MADV_DONTNEED (4): the program expects zero pages after it.
      if (a[2] == 4 && a[0] >= MMAP_BASE && a[0] + a[1] <= RAM_SIZE) memset(g2h(a[0]), 0, a[1]);
      return 0;
    case L_futex: {
      int op = (int)a[1] & 0x7f;
      if (op == 0) return futex_wait(t, a[0], (uint32_t)a[2], a[3]);
      if (op == 1) return futex_wake(a[0], (uint32_t)a[2]);
      return -L_ENOSYS;
    }
    case L_nanosleep: {
      struct l_timespec* ts = g2h(a[0]);
      struct timespec req = {.tv_sec = ts->sec, .tv_nsec = ts->nsec};
      nanosleep(&req, NULL);
      return 0;
    }
    case L_clock_gettime: {
      struct timespec now;
      clock_gettime(a[0] == 0 ? CLOCK_REALTIME : CLOCK_MONOTONIC, &now);
      struct l_timespec* ts = g2h(a[1]);
      ts->sec = now.tv_sec;
      ts->nsec = now.tv_nsec;
      return 0;
    }
    case L_sched_getaffinity: {
      // 4 CPUs.
      if (a[1] < 8) return -L_EINVAL;
      memset(g2h(a[2]), 0, a[1]);
      *(uint64_t*)g2h(a[2]) = 0xf;
      return 8;
    }
    case L_getrandom:
      arc4random_buf(g2h(a[0]), a[1]);
      return (int64_t)a[1];
    case L_clone: {
      struct gthread* c = calloc(1, sizeof(*c));
      c->mask = t->mask;
      for (int i = 0; i < 31; i++) c->x[i] = reg(vcpu, (hv_reg_t)(HV_REG_X0 + i));
      c->x[0] = 0;
      c->pc = sysreg(vcpu, HV_SYS_REG_ELR_EL1);
      c->cpsr = sysreg(vcpu, HV_SYS_REG_SPSR_EL1);
      c->sp = a[1];
      c->tpidr = sysreg(vcpu, HV_SYS_REG_TPIDR_EL0);
      c->tid = atomic_fetch_add(&threads_made, 1) + 1;
      probe_spawn(thread_main, c);
      return (int64_t)c->tid;
    }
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
  // 36-bit VA and IPA, 4 KiB granule, TTBR1 walks off.
  const uint64_t tcr = 28ULL | (1ULL << 8) | (1ULL << 10) | (3ULL << 12) |
                       (1ULL << 23) | (2ULL << 30) | (1ULL << 32);
  CHECK(hv_vcpu_set_sys_reg(vcpu, HV_SYS_REG_TCR_EL1, tcr));
  CHECK(hv_vcpu_set_sys_reg(vcpu, HV_SYS_REG_TTBR0_EL1, SYS_IPA + SYS_PT));
  CHECK(hv_vcpu_set_sys_reg(vcpu, HV_SYS_REG_VBAR_EL1, SYS_IPA + SYS_VEC));
  CHECK(hv_vcpu_set_sys_reg(vcpu, HV_SYS_REG_SP_EL1, t->sp));
  CHECK(hv_vcpu_set_sys_reg(vcpu, HV_SYS_REG_TPIDR_EL0, t->tpidr));
  for (int i = 0; i < 31; i++) {
    CHECK(hv_vcpu_set_reg(vcpu, (hv_reg_t)(HV_REG_X0 + i), t->x[i]));
  }
  CHECK(hv_vcpu_set_reg(vcpu, HV_REG_CPSR, t->cpsr));
}

static void* thread_main(void* arg) {
  struct gthread* t = arg;
  hv_vcpu_t vcpu;
  hv_vcpu_exit_t* ex;
  CHECK(hv_vcpu_create(&vcpu, &ex, NULL));
  vcpu_setup(vcpu, t);
  t->vcpu = vcpu;
  t->pthread = pthread_self();
  pthread_mutex_lock(&threads_mu);
  if (t->tid < MAX_THREADS) threads[t->tid] = t;
  pthread_mutex_unlock(&threads_mu);
  for (;;) {
    if (atomic_load(&t->pending) != 0) deliver_pending(vcpu, t);
    CHECK(hv_vcpu_run(vcpu));
    atomic_fetch_add(&exits_total, 1);
    if (ex->reason == HV_EXIT_REASON_VTIMER_ACTIVATED || ex->reason == HV_EXIT_REASON_CANCELED) {
      continue;
    }
    uint64_t esr = ex->exception.syndrome;
    uint64_t esr1 = sysreg(vcpu, HV_SYS_REG_ESR_EL1);
    bool vec4 = ex->reason == HV_EXIT_REASON_EXCEPTION && ESR_EC(esr) == EC_HVC64 && (esr & 0xffff) == 0x104;
    if (ex->reason == HV_EXIT_REASON_EXCEPTION && (ESR_EC(esr) == 0x24 || ESR_EC(esr) == 0x20)) {
      // The access of a page in stage 2 does not permit this.
      uint64_t addr = ex->exception.virtual_address;
      const int segv_maperr = 1, segv_accerr = 2;
      deliver(vcpu, t, L_SIGSEGV, addr < 0x10000 ? segv_maperr : segv_accerr, addr,
              reg(vcpu, HV_REG_PC), reg(vcpu, HV_REG_CPSR), true);
      continue;
    }
    if (vec4 && ESR_EC(esr1) != 0x15) {
      // An exception of the program that is not a system call.
      uint64_t ec = ESR_EC(esr1);
      int sig = ec == 0x21 || ec == 0x25 ? L_SIGSEGV : ec == 0x3c ? L_SIGTRAP : ec == 0x22 || ec == 0x26 ? L_SIGBUS : L_SIGILL;
      deliver(vcpu, t, sig, 1, sysreg(vcpu, HV_SYS_REG_FAR_EL1), sysreg(vcpu, HV_SYS_REG_ELR_EL1),
              sysreg(vcpu, HV_SYS_REG_SPSR_EL1), true);
      continue;
    }
    // Vector 4: a synchronous exception from EL1 with SP_EL1.
    if (!vec4) {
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
    uint64_t nr = reg(vcpu, HV_REG_X8);
    uint64_t a[6];
    for (int i = 0; i < 6; i++) a[i] = reg(vcpu, (hv_reg_t)(HV_REG_X0 + i));
    if (nr < MAX_SYSNO) atomic_fetch_add(&sys_count[nr], 1);
    if (nr == L_exit) {
      pthread_mutex_lock(&threads_mu);
      if (t->tid < MAX_THREADS) threads[t->tid] = NULL;
      pthread_mutex_unlock(&threads_mu);
      CHECK(hv_vcpu_destroy(vcpu));
      return NULL;
    }
    if (nr == L_rt_sigreturn) {
      sigreturn(vcpu, t);
      continue;
    }
    int64_t ret = do_syscall(vcpu, t, nr, a);
    if (ret == -1) ret = -errno;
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
    if (p->type != 1) continue;
    if (p->vaddr + p->memsz > MMAP_BASE) {
      fprintf(stderr, "segment at %#llx does not fit\n", (unsigned long long)p->vaddr);
      exit(1);
    }
    memcpy(g2h(p->vaddr), f + p->offset, p->filesz);
    // ELF flags: 1 execute, 2 write, 4 read.
    uint64_t start = p->vaddr & ~(GUEST_PAGE - 1);
    protect(start, round_up(p->vaddr + p->memsz - start),
            (p->flags & 4 ? 1 : 0) | (p->flags & 2 ? 2 : 0) | (p->flags & 1 ? 4 : 0));
    printf("# segment %#llx-%#llx\n", (unsigned long long)p->vaddr,
           (unsigned long long)(p->vaddr + p->memsz));
  }
  uint64_t entry = h->entry;
  munmap(f, (size_t)st.st_size);
  close(fd);
  return entry;
}

static void nop_handler(int sig) { (void)sig; }

int main(int argc, char** argv) {
  setvbuf(stdout, NULL, _IONBF, 0);
  if (argc < 2) {
    fprintf(stderr, "usage: %s ELF [ARG...]\n", argv[0]);
    return 2;
  }
  probe_print_env("el1go");
  CHECK(hv_vm_create(NULL));

  uint64_t t0 = mach_absolute_time();
  ram = mmap(NULL, RAM_SIZE, PROT_READ | PROT_WRITE, MAP_ANON | MAP_PRIVATE, -1, 0);
  sysmem = mmap(NULL, SYS_SIZE, PROT_READ | PROT_WRITE, MAP_ANON | MAP_PRIVATE, -1, 0);
  if (ram == MAP_FAILED || sysmem == MAP_FAILED) {
    perror("mmap");
    return 1;
  }
  CHECK(hv_vm_map(ram, 0, RAM_SIZE, HV_MEMORY_READ | HV_MEMORY_WRITE | HV_MEMORY_EXEC));
  CHECK(hv_vm_map(sysmem, SYS_IPA, SYS_SIZE, HV_MEMORY_READ | HV_MEMORY_WRITE | HV_MEMORY_EXEC));
  printf("# RAM: %llu GiB at IPA 0, mapped in %.0f us\n", (unsigned long long)(RAM_SIZE >> 30),
         probe_ticks_to_ns(mach_absolute_time() - t0) / 1e3);

  // Stage 1: 64 identity blocks of 1 GiB, EL1 read, write and execute.
  uint64_t* pt = (uint64_t*)(sysmem + SYS_PT);
  for (uint64_t i = 0; i < 64; i++) {
    pt[i] = (i << 30) | (1ULL << 10) | (3ULL << 8) | 1ULL;
  }
  // Vectors: "hvc #(0x100+n); eret".
  uint32_t* vec = (uint32_t*)(sysmem + SYS_VEC);
  for (uint32_t n = 0; n < 16; n++) {
    vec[n * 32] = 0xd4000002 | (0x100 + n) << 5;
    vec[n * 32 + 1] = 0xd69f03e0;
  }

  // The code that a handler returns to: "mov x8, #139; svc #0".
  uint32_t* sigret = (uint32_t*)(sysmem + SYS_SIGRET);
  sigret[0] = 0xd2801168;
  sigret[1] = 0xd4000001;

  // No access below the first segment and in the area of mmap. A system
  // call gives access.
  signal(SIGUSR1, nop_handler);
  protect(0, MMAP_BASE, 0);
  protect(MMAP_BASE, RAM_SIZE - MMAP_BASE, 0);

  uint64_t entry = load_elf(argv[1]);

  // The initial stack: argc, argv, envp, auxv.
  uint64_t stack = (uint64_t)do_mmap(0, 8 << 20, 3, 0) + (8 << 20);
  uint64_t strs = stack - 0x10000;
  uint64_t init[64 + 12];
  int n = 0;
  if (argc - 1 > 64) {
    fprintf(stderr, "too many arguments\n");
    return 2;
  }
  arc4random_buf(g2h(strs), 16);
  uint64_t str = strs + 16;
  init[n++] = (uint64_t)(argc - 1);
  for (int i = 1; i < argc; i++) {
    init[n++] = str;
    strcpy(g2h(str), argv[i]);
    str += strlen(argv[i]) + 1;
  }
  init[n++] = 0;  // The end of argv.
  init[n++] = 0;  // The end of envp.
  const uint64_t auxv[] = {
      6, GUEST_PAGE,  // AT_PAGESZ
      16, 0x1fb,      // AT_HWCAP: FP, ASIMD, AES, PMULL, SHA1, SHA2, CRC32, ATOMICS
      25, strs,       // AT_RANDOM
      0, 0,           // AT_NULL
  };
  memcpy(&init[n], auxv, sizeof(auxv));
  n += 8;
  uint64_t sp = (strs - (uint64_t)n * 8) & ~0xfULL;
  memcpy(g2h(sp), init, (size_t)n * 8);

  struct gthread* t = calloc(1, sizeof(*t));
  t->pc = entry;
  t->cpsr = 0x3c5;  // EL1h, interrupts masked.
  t->sp = sp;
  t->tid = 1;
  printf("# entry %#llx, SP %#llx\n\n", (unsigned long long)entry, (unsigned long long)sp);
  thread_main(t);
  // The main thread of the program called exit. Wait for exit_group.
  for (;;) pause();
}
