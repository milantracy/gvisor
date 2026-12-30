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

// Probe 11: host process code at guest EL1 (the KVM "bluepill" model).
//
// The probe maps every region of its own address space below the IPA limit
// into the guest at IPA == host VA, and runs with an identity stage-1 map,
// so guest VA == host VA. Then it calls host functions at guest EL1:
//
//   map    which kinds of host regions hv_vm_map accepts
//   pure   a C function of this binary
//   time   mach_absolute_time (libSystem; reads the commpage)
//   self   pthread_self (libSystem; reads TPIDRRO_EL0)
//   svc    getppid (libSystem; executes "svc #0x80"), with the host running
//          the system call and resuming the guest

#include <mach/mach.h>
#include <mach/mach_time.h>
#include <mach/mach_vm.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/mman.h>
#include <unistd.h>

#include "probe.h"

#define IPA_BITS 36
#define IPA_LIMIT (1ULL << IPA_BITS)
#define COMMPAGE 0x0000000FFFFFC000ULL
#define EC_SVC64 0x15

static const char* share_name(unsigned char m) {
  switch (m) {
    case SM_COW: return "cow";
    case SM_PRIVATE: return "private";
    case SM_EMPTY: return "empty";
    case SM_SHARED: return "shared";
    case SM_TRUESHARED: return "trueshared";
    case SM_PRIVATE_ALIASED: return "private-aliased";
    case SM_SHARED_ALIASED: return "shared-aliased";
    case SM_LARGE_PAGE: return "large";
    default: return "?";
  }
}

static const char* where(uint64_t a, uint64_t end) {
  extern char** environ;
  uint64_t text = (uint64_t)&where, data = (uint64_t)&environ;
  uint64_t lib = (uint64_t)&mach_absolute_time, stack = (uint64_t)&text;
  if (text >= a && text < end) return "this binary, text";
  if (lib >= a && lib < end) return "shared cache, libSystem text";
  if (data >= a && data < end) return "shared cache, data (environ)";
  if (stack >= a && stack < end) return "main thread stack";
  if ((uint64_t)guest_mem >= a && (uint64_t)guest_mem < end) return "guest window";
  if (COMMPAGE >= a && COMMPAGE < end) return "commpage";
  return "";
}

struct tally {
  uint64_t ok, fail, ok_bytes, fail_bytes;
};

// Regions that hv_vm_map refused.
#define MAX_REFUSED 256
static struct {
  uint64_t start, end;
} refused[MAX_REFUSED];
static int nrefused;
static uint64_t copied_pages;

// _COMM_PAGE_USER_TIMEBASE: how mach_absolute_time reads the counter.
// 3 (USER_TIMEBASE_NOSPEC_APPLE) reads the Apple register S3_4_C15_C10_6;
// 1 (USER_TIMEBASE_SPEC) reads CNTVCT_EL0 after an ISB.
#define COMMPAGE_USER_TIMEBASE (COMMPAGE + 0x90)
// If not zero, the value to write to the timebase mode of the commpage copy.
static uint8_t timebase_mode;
static uint64_t acntvct_traps;

#define HOST_PAGE 0x4000ULL

// Maps a private copy of the host page at ipa, if it is in a refused region.
static int copy_page(uint64_t ipa) {
  uint64_t page = ipa & ~(HOST_PAGE - 1);
  for (int i = 0; i < nrefused; i++) {
    if (page < refused[i].start || page >= refused[i].end) continue;
    void* c = mmap(NULL, HOST_PAGE, PROT_READ | PROT_WRITE,
                   MAP_ANON | MAP_PRIVATE, -1, 0);
    if (c == MAP_FAILED) return 0;
    memcpy(c, (void*)page, HOST_PAGE);
    if (page == COMMPAGE && timebase_mode != 0) {
      ((uint8_t*)c)[COMMPAGE_USER_TIMEBASE - COMMPAGE] = timebase_mode;
    }
    CHECK(hv_vm_map(c, page, HOST_PAGE,
                    HV_MEMORY_READ | HV_MEMORY_EXEC));
    copied_pages++;
    return 1;
  }
  return 0;
}

// Maps every region of this task below IPA_LIMIT at IPA == VA.
static void map_all(int verbose) {
  struct tally t[2] = {{0}};  // [0] not in a submap, [1] in a submap.
  mach_vm_address_t addr = 0;
  uint64_t above = 0, above_bytes = 0;
  for (;;) {
    mach_vm_size_t size = 0;
    natural_t depth = 16;
    struct vm_region_submap_info_64 info;
    mach_msg_type_number_t count = VM_REGION_SUBMAP_INFO_COUNT_64;
    if (mach_vm_region_recurse(mach_task_self(), &addr, &size, &depth,
                               (vm_region_recurse_info_t)&info,
                               &count) != KERN_SUCCESS) {
      break;
    }
    uint64_t end = addr + size;
    if (addr >= IPA_LIMIT) {
      above++;
      above_bytes += size;
      addr = end;
      continue;
    }
    // The guest window is already mapped at GUEST_BASE.
    if (info.protection == VM_PROT_NONE || (uint8_t*)addr == guest_mem) {
      addr = end;
      continue;
    }
    hv_memory_flags_t f = 0;
    if (info.protection & VM_PROT_READ) f |= HV_MEMORY_READ;
    if (info.protection & VM_PROT_WRITE) f |= HV_MEMORY_WRITE;
    if (info.protection & VM_PROT_EXECUTE) f |= HV_MEMORY_EXEC;
    hv_return_t r = hv_vm_map((void*)addr, addr, size, f);
    struct tally* tt = &t[depth > 0];
    if (r == HV_SUCCESS) {
      tt->ok++;
      tt->ok_bytes += size;
    } else {
      tt->fail++;
      tt->fail_bytes += size;
      if (nrefused < MAX_REFUSED) {
        refused[nrefused].start = addr;
        refused[nrefused].end = end;
        nrefused++;
      }
    }
    const char* w = where(addr, end);
    if (verbose && (r != HV_SUCCESS || w[0])) {
      printf("  %012llx-%012llx %c%c%c max %c%c%c depth %u %-15s tag %3u  %-12s %s\n",
             (unsigned long long)addr, (unsigned long long)end,
             info.protection & VM_PROT_READ ? 'r' : '-',
             info.protection & VM_PROT_WRITE ? 'w' : '-',
             info.protection & VM_PROT_EXECUTE ? 'x' : '-',
             info.max_protection & VM_PROT_READ ? 'r' : '-',
             info.max_protection & VM_PROT_WRITE ? 'w' : '-',
             info.max_protection & VM_PROT_EXECUTE ? 'x' : '-', depth,
             share_name(info.share_mode), info.user_tag, probe_strerror(r), w);
    }
    addr = end;
  }
  // The commpage is not a region of the task map.
  hv_return_t cr = hv_vm_map((void*)COMMPAGE, COMMPAGE, HOST_PAGE, HV_MEMORY_READ);
  printf("  %012llx-%012llx commpage: hv_vm_map %s\n", (unsigned long long)COMMPAGE,
         (unsigned long long)(COMMPAGE + HOST_PAGE), probe_strerror(cr));
  if (cr != HV_SUCCESS && nrefused < MAX_REFUSED) {
    refused[nrefused].start = COMMPAGE;
    refused[nrefused].end = COMMPAGE + HOST_PAGE;
    nrefused++;
  }
  printf("regions below 2^%d, not in a submap: %llu mapped (%llu MiB), %llu refused (%llu MiB)\n",
         IPA_BITS, (unsigned long long)t[0].ok, (unsigned long long)(t[0].ok_bytes >> 20),
         (unsigned long long)t[0].fail, (unsigned long long)(t[0].fail_bytes >> 20));
  printf("regions below 2^%d, in a submap (shared cache): %llu mapped (%llu MiB), %llu refused (%llu MiB)\n",
         IPA_BITS, (unsigned long long)t[1].ok, (unsigned long long)(t[1].ok_bytes >> 20),
         (unsigned long long)t[1].fail, (unsigned long long)(t[1].fail_bytes >> 20));
  printf("regions at or above 2^%d (cannot be identity mapped): %llu (%llu MiB)\n",
         IPA_BITS, (unsigned long long)above, (unsigned long long)(above_bytes >> 20));
}

extern const uint8_t guest_vectors[], guest_vectors_end[];

static uint64_t sysreg(hv_vcpu_t v, hv_sys_reg_t r) {
  uint64_t x;
  CHECK(hv_vcpu_get_sys_reg(v, r, &x));
  return x;
}
static uint64_t reg(hv_vcpu_t v, hv_reg_t r) {
  uint64_t x;
  CHECK(hv_vcpu_get_reg(v, r, &x));
  return x;
}

// Measures an EL0 system call that EL1 handles in the guest with no exit:
// "svc" at EL0, a vector that checks the exception class, "eret".
#define EL0_VEC_OFF 0x1000
static uint64_t el0_code;

// Loads the guest code of el0_svc_cost. Call it before the first guest run:
// the guest must not execute from a page before the host writes code to it.
static void el0_setup(void) {

  // EL0 code: n system calls, then an undefined instruction.
  const uint32_t el0[] = {
      0xd4000001,  // loop: svc #0
      0xf1000421,  //       subs x1, x1, #1
      0x54ffffc1,  //       b.ne loop
      0x00000000,  //       udf #0
  };
  // The vector for a synchronous exception from EL0: return for SVC, exit
  // to the host for anything else.
  const uint32_t vec[] = {
      0xd5385209,  // mrs x9, esr_el1
      0xd35afd29,  // lsr x9, x9, #26
      0xf100553f,  // cmp x9, #0x15
      0x54000041,  // b.ne exit
      0xd69f03e0,  // eret
      0xd4000022,  // exit: hvc #1
  };
  el0_code = probe_load_code(el0, el0 + 4, 0x100);
  // A second vector table, 2 KiB aligned, in the code area.
  uint8_t* vt = guest_mem + GUEST_CODE_OFF + EL0_VEC_OFF;
  memcpy(vt, guest_vectors, (size_t)(guest_vectors_end - guest_vectors));
  memcpy(vt + 0x400, vec, sizeof(vec));
}

static void el0_svc_cost(hv_vcpu_t vcpu, hv_vcpu_exit_t* ex) {
  const uint64_t tcr = 28ULL | (1ULL << 8) | (1ULL << 10) | (3ULL << 12) |
                       (1ULL << 23) | (2ULL << 30) | (1ULL << 32);
  for (int trial = 0; trial < 3; trial++) {
    const uint64_t n = 20000000;
    probe_vcpu_reset(vcpu, el0_code);
    CHECK(hv_vcpu_set_sys_reg(vcpu, HV_SYS_REG_TCR_EL1, tcr));
    CHECK(hv_vcpu_set_sys_reg(vcpu, HV_SYS_REG_VBAR_EL1,
                              GUEST_BASE + GUEST_CODE_OFF + EL0_VEC_OFF));
    CHECK(hv_vcpu_set_reg(vcpu, HV_REG_CPSR, 0x3c0));  // EL0t, DAIF masked.
    CHECK(hv_vcpu_set_reg(vcpu, HV_REG_X1, n));
    uint64_t exits = 0, t0 = mach_absolute_time();
    for (;;) {
      CHECK(hv_vcpu_run(vcpu));
      exits++;
      if (ex->reason == HV_EXIT_REASON_EXCEPTION &&
          ESR_EC(ex->exception.syndrome) == EC_HVC64) {
        break;
      }
      if (ex->reason != HV_EXIT_REASON_CANCELED &&
          ex->reason != HV_EXIT_REASON_VTIMER_ACTIVATED) {
        printf("  unexpected exit: reason %u, syndrome %#llx\n", ex->reason,
               (unsigned long long)ex->exception.syndrome);
        return;
      }
    }
    uint64_t t1 = mach_absolute_time();
    uint64_t left = reg(vcpu, HV_REG_X1);
    if (left != 0) {
      printf("  exit imm %#llx, ELR %#llx, SPSR %#llx, FAR %#llx, ESR_EL1 %#llx, PC %#llx\n",
             (unsigned long long)(ex->exception.syndrome & 0xffff),
             (unsigned long long)sysreg(vcpu, HV_SYS_REG_ELR_EL1),
             (unsigned long long)sysreg(vcpu, HV_SYS_REG_SPSR_EL1),
             (unsigned long long)sysreg(vcpu, HV_SYS_REG_FAR_EL1),
             (unsigned long long)sysreg(vcpu, HV_SYS_REG_ESR_EL1),
             (unsigned long long)reg(vcpu, HV_REG_PC));
    }
    printf("  trial %d: %llu system calls, %.1f ns each, %llu exits, x1 left %llu, ESR_EL1 EC %#llx\n",
           trial, (unsigned long long)n, probe_ticks_to_ns(t1 - t0) / (double)n,
           (unsigned long long)exits, (unsigned long long)left,
           (unsigned long long)ESR_EC(sysreg(vcpu, HV_SYS_REG_ESR_EL1)));
  }
}

// Functions that run at guest EL1.
__attribute__((noinline)) static uint64_t fn_pure(uint64_t x) {
  volatile uint64_t a[8];
  for (int i = 0; i < 8; i++) a[i] = x + (uint64_t)i;
  uint64_t s = 0;
  for (int i = 0; i < 8; i++) s += a[i] * 3;
  return s;
}
__attribute__((noinline)) static uint64_t fn_time(uint64_t x) {
  (void)x;
  return mach_absolute_time();
}
__attribute__((noinline)) static uint64_t fn_self(uint64_t x) {
  (void)x;
  return (uint64_t)pthread_self();
}
__attribute__((noinline)) static uint64_t fn_svc(uint64_t x) {
  (void)x;
  return (uint64_t)getppid();
}


static uint64_t host_tpidrro(void) {
  uint64_t v;
  __asm__("mrs %0, tpidrro_el0" : "=r"(v));
  return v;
}
static uint64_t host_tpidr(void) {
  uint64_t v;
  __asm__("mrs %0, tpidr_el0" : "=r"(v));
  return v;
}

// Calls fn(arg) at guest EL1 on stack sp. The return address is a guest stub
// that executes "hvc #PROBE_HVC_IMM". If the function executes SVC, the host
// runs getppid, as a stand-in for a system call proxy, and resumes the guest.
// Returns 0 and the result in *out if the function returned.
static int guest_call(hv_vcpu_t vcpu, hv_vcpu_exit_t* ex, uint64_t ret_stub,
                      uint64_t sp, uint64_t (*fn)(uint64_t), uint64_t arg,
                      uint64_t* out, int* svcs) {
  probe_vcpu_reset(vcpu, (uint64_t)fn);
  // 36-bit VA and IPA, 4 KiB granule, lookup starts at level 1.
  const uint64_t tcr = 28ULL | (1ULL << 8) | (1ULL << 10) | (3ULL << 12) |
                       (1ULL << 23) | (2ULL << 30) | (1ULL << 32);
  CHECK(hv_vcpu_set_sys_reg(vcpu, HV_SYS_REG_TCR_EL1, tcr));
  CHECK(hv_vcpu_set_sys_reg(vcpu, HV_SYS_REG_SP_EL1, sp));
  CHECK(hv_vcpu_set_sys_reg(vcpu, HV_SYS_REG_TPIDRRO_EL0, host_tpidrro()));
  CHECK(hv_vcpu_set_sys_reg(vcpu, HV_SYS_REG_TPIDR_EL0, host_tpidr()));
  CHECK(hv_vcpu_set_reg(vcpu, HV_REG_X0, arg));
  CHECK(hv_vcpu_set_reg(vcpu, HV_REG_LR, ret_stub));
  for (int i = 0; i < 10000; i++) {
    CHECK(hv_vcpu_run(vcpu));
    uint64_t esr = ex->exception.syndrome;
    // A stage-2 fault (instruction or data abort) on a page of a refused
    // region: give the guest a private copy of the host page.
    if (ex->reason == HV_EXIT_REASON_EXCEPTION &&
        (ESR_EC(esr) == 0x20 || ESR_EC(esr) == 0x24) &&
        copy_page(ex->exception.physical_address)) {
      continue;
    }
    // A read of S3_4_C15_C10_6 (ACNTVCT_EL0) exits to the host. Emulate it:
    // the register holds the host counter.
    if (ex->reason == HV_EXIT_REASON_EXCEPTION && ESR_EC(esr) == EC_SYSREG &&
        (esr & 0x3ffc1f) == 0x3d3c15) {
      uint64_t cnt;
      __asm__("mrs %0, cntvct_el0" : "=r"(cnt));
      unsigned rt = (esr >> 5) & 0x1f;
      if (rt != 31) CHECK(hv_vcpu_set_reg(vcpu, (hv_reg_t)(HV_REG_X0 + rt), cnt));
      CHECK(hv_vcpu_set_reg(vcpu, HV_REG_PC, reg(vcpu, HV_REG_PC) + 4));
      acntvct_traps++;
      continue;
    }
    if (ex->reason != HV_EXIT_REASON_EXCEPTION || ESR_EC(esr) != EC_HVC64) {
      printf("  exit reason %u, syndrome %#llx, VA %#llx, IPA %#llx, PC %#llx\n",
             ex->reason, (unsigned long long)esr,
             (unsigned long long)ex->exception.virtual_address,
             (unsigned long long)ex->exception.physical_address,
             (unsigned long long)reg(vcpu, HV_REG_PC));
      return 1;
    }
    uint16_t imm = esr & 0xffff;
    if (imm == PROBE_HVC_IMM) {
      *out = reg(vcpu, HV_REG_X0);
      return 0;
    }
    uint64_t esr1 = sysreg(vcpu, HV_SYS_REG_ESR_EL1);
    uint64_t elr = sysreg(vcpu, HV_SYS_REG_ELR_EL1);
    uint64_t spsr = sysreg(vcpu, HV_SYS_REG_SPSR_EL1);
    // Vector 4: synchronous exception from EL1 with SP_EL1.
    if (imm == 0x104 && ESR_EC(esr1) == EC_SVC64) {
      uint64_t x16 = reg(vcpu, HV_REG_X16);
      printf("  SVC trapped at EL1: imm %#llx, x16 (system call number) %llu, ELR %#llx\n",
             (unsigned long long)(esr1 & 0xffff), (unsigned long long)x16,
             (unsigned long long)elr);
      (*svcs)++;
      // Run the system call on the host and return to the guest: result in
      // x0, carry flag clear (no error).
      CHECK(hv_vcpu_set_reg(vcpu, HV_REG_X0, (uint64_t)getppid()));
      CHECK(hv_vcpu_set_reg(vcpu, HV_REG_CPSR, spsr & ~(1ULL << 29)));
      CHECK(hv_vcpu_set_reg(vcpu, HV_REG_PC, elr));
      continue;
    }
    printf("  guest exception: vector %#x, ESR_EL1 %#llx (EC %#llx), ELR %#llx, FAR %#llx\n",
           imm, (unsigned long long)esr1, (unsigned long long)ESR_EC(esr1),
           (unsigned long long)elr,
           (unsigned long long)sysreg(vcpu, HV_SYS_REG_FAR_EL1));
    return 1;
  }
  return 1;
}

int main(void) {
  probe_print_env("inguest");
  probe_vm_init();

  printf("\n== map: host regions at IPA == VA ==\n");
  map_all(1);

  // Identity stage-1 map of the low 64 GiB: 64 level-1 block entries of
  // 1 GiB. EL1 read/write/execute, no EL0 access.
  uint64_t* pt = (uint64_t*)(guest_mem + GUEST_PT_OFF);
  for (uint64_t i = 0; i < 64; i++) {
    pt[i] = (i << 30) | (1ULL << 54) | (1ULL << 10) | (3ULL << 8) | 1ULL;
  }
  // The guest window (first GiB) is read-only and executable at EL0 and
  // EL1, for el0_svc_cost.
  pt[0] = (1ULL << 10) | (3ULL << 8) | (3ULL << 6) | 1ULL;
  // The return stub: hvc #PROBE_HVC_IMM; b .
  const uint32_t stub[] = {0xd4000002 | (PROBE_HVC_IMM << 5), 0x14000000};
  uint64_t ret_stub = probe_load_code(stub, stub + 2, 0);
  el0_setup();

  // A stack for the guest functions, mapped after map_all.
  size_t stack_size = 1 << 20;
  uint8_t* stack = mmap(NULL, stack_size, PROT_READ | PROT_WRITE,
                        MAP_ANON | MAP_PRIVATE, -1, 0);
  if (stack == MAP_FAILED || (uint64_t)stack + stack_size > IPA_LIMIT) {
    printf("stack at %p is not below 2^%d\n", (void*)stack, IPA_BITS);
    return 1;
  }
  CHECK(hv_vm_map(stack, (uint64_t)stack, stack_size,
                  HV_MEMORY_READ | HV_MEMORY_WRITE));
  uint64_t sp = (uint64_t)stack + stack_size - 64;

  hv_vcpu_t vcpu;
  hv_vcpu_exit_t* ex;
  CHECK(hv_vcpu_create(&vcpu, &ex, NULL));

  int svcs = 0, fails = 0;
  uint64_t got;

  printf("\n== pure: a C function of this binary at EL1 ==\n");
  if (guest_call(vcpu, ex, ret_stub, sp, fn_pure, 7, &got, &svcs) == 0) {
    printf("  guest %llu, host %llu: %s\n", (unsigned long long)got,
           (unsigned long long)fn_pure(7), got == fn_pure(7) ? "ok" : "MISMATCH");
    fails += got != fn_pure(7);
  } else {
    fails++;
  }

  printf("\n== time: mach_absolute_time at EL1, Apple counter register emulated by the host ==\n");
  uint64_t before = mach_absolute_time();
  if (guest_call(vcpu, ex, ret_stub, sp, fn_time, 0, &got, &svcs) == 0) {
    uint64_t after = mach_absolute_time();
    printf("  host before %llu, guest %llu, host after %llu, register traps %llu: %s\n",
           (unsigned long long)before, (unsigned long long)got,
           (unsigned long long)after, (unsigned long long)acntvct_traps,
           got >= before && got <= after ? "ok" : "not between the host values");
    fails += !(got >= before && got <= after);
  } else {
    fails++;
  }

  printf("\n== time2: mach_absolute_time at EL1, commpage copy set to CNTVCT_EL0 ==\n");
  // Replace the commpage copy with one that selects CNTVCT_EL0, and make the
  // guest counter equal to the host counter.
  CHECK(hv_vm_unmap(COMMPAGE, HOST_PAGE));
  timebase_mode = 1;
  {
    uint64_t cnt, abs = mach_absolute_time();
    __asm__("mrs %0, cntvct_el0" : "=r"(cnt));
    CHECK(hv_vcpu_set_vtimer_offset(vcpu, abs - cnt));
  }
  acntvct_traps = 0;
  before = mach_absolute_time();
  if (guest_call(vcpu, ex, ret_stub, sp, fn_time, 0, &got, &svcs) == 0) {
    uint64_t after = mach_absolute_time();
    printf("  host before %llu, guest %llu, host after %llu, register traps %llu: %s\n",
           (unsigned long long)before, (unsigned long long)got,
           (unsigned long long)after, (unsigned long long)acntvct_traps,
           got >= before && got <= after && acntvct_traps == 0 ? "ok" : "MISMATCH");
    fails += !(got >= before && got <= after && acntvct_traps == 0);
  } else {
    fails++;
  }

  printf("\n== self: pthread_self at EL1 ==\n");
  if (guest_call(vcpu, ex, ret_stub, sp, fn_self, 0, &got, &svcs) == 0) {
    printf("  guest %#llx, host %#llx: %s\n", (unsigned long long)got,
           (unsigned long long)(uint64_t)pthread_self(),
           got == (uint64_t)pthread_self() ? "ok" : "MISMATCH");
    fails += got != (uint64_t)pthread_self();
  } else {
    fails++;
  }

  printf("\n== svc: getppid at EL1, system call run by the host ==\n");
  svcs = 0;
  if (guest_call(vcpu, ex, ret_stub, sp, fn_svc, 0, &got, &svcs) == 0) {
    printf("  guest %llu, host %d, SVC traps %d: %s\n", (unsigned long long)got,
           getppid(), svcs, got == (uint64_t)getppid() && svcs == 1 ? "ok" : "MISMATCH");
    fails += !(got == (uint64_t)getppid() && svcs == 1);
  } else {
    fails++;
  }

  printf("\n== el0: system call from EL0 handled at EL1 with no exit ==\n");
  el0_svc_cost(vcpu, ex);

  CHECK(hv_vcpu_destroy(vcpu));
  printf("\npages copied for refused regions: %llu\n",
         (unsigned long long)copied_pages);
  printf("%d failed\n", fails);
  return 0;
}
