# In-guest Sentry on Hypervisor.framework: feasibility

Date: 2026-12-30. Machine: Apple M2 Max, macOS 26.6.2.

The `hvf` platform runs the Sentry on the host. Each application system call
is a VM exit. The KVM platform runs the Sentry inside the VM, so an
application system call does not leave the VM. This document answers: can the
macOS port do what the KVM platform does?

It extends "Decision 2" of [feasibility-report.md](feasibility-report.md)
with measurements. The probe is `tools/hvf-probe/inguest.c` (probe 11) on the
`macos-port/probe` branch, commit `a19cb7e72`.

## Summary

-   **The gain is real.** A system call from EL0 that EL1 handles in the
    guest costs 22 ns on this Mac. A VM exit costs 683 ns, and a full system
    call through the `hvf` platform costs 2.39 µs.
-   **The KVM design cannot be copied as it is.** It needs four properties
    of the host. Hypervisor.framework has one, has one in a different form,
    and does not have two.
-   **Host code can run at guest EL1.** The probe ran a C function,
    `mach_absolute_time`, `pthread_self` and `getppid` of the host process
    at EL1, at their host addresses. Each of them needed a workaround.
-   **Two designs are possible.** Design B keeps the macOS Sentry and
    mirrors its address space into the VM, as KVM does. Design C puts a
    Sentry in the VM that never runs on the host. B depends on private
    details of macOS. C is more work but depends only on public interfaces.
    Neither is a small change.
-   **The gain for real programs is not measured.** A system call that
    makes the Sentry do host work (file I/O through the gofer, network, a
    thread that blocks) still needs an exit in both designs. Measure that
    share before any design work.

## What the KVM platform needs from the host

| # | Property | How the KVM platform uses it |
|---|---|---|
| 1 | A system call instruction of the Sentry traps in the guest. | The Sentry runs at EL1 at its host addresses. An `SVC` there goes to `el1_svc`, then `HVC` exits to the host (`pkg/ring0/entry_arm64.s`). The host thread continues at the same PC and runs the system call. |
| 2 | Guest memory follows the Sentry address space. | A memory slot names a host address range. The kernel fills it on demand and removes pages when the host mapping changes (MMU notifiers). A seccomp trap on `mmap` adds new ranges (`seccomp_mmap_unsafe.go`). |
| 3 | A thread can change between host mode and guest mode at the same PC. | Entry is a signal: a privileged instruction raises `SIGILL`, and the handler runs `KVM_RUN` with the registers of the signal frame. Exit writes the guest registers to the signal frame and returns from the signal (`bluepill_arm64.s`, `bluepill_unsafe.go`). |
| 4 | Each thread can use each vCPU. | The platform has a pool of vCPUs. A thread takes one for a `Switch` and returns it. |

## What Hypervisor.framework gives

| # | Result | Evidence | Consequence |
|---|---|---|---|
| 1a | Yes, in a different form. `SVC` at EL1 goes to the EL1 vector, and the host can run the call and continue. But the macOS Sentry does not make system calls itself: Go calls libSystem. So libSystem code also runs at EL1. | Probe 11, `svc`: `getppid` trapped with `x16` = 39, the host ran it, the guest got the correct result. | libSystem, and all memory that it touches, must be correct in the guest. |
| 2a | No. A stage-2 mapping holds the memory object, not the address. It does not follow a later `mmap`, and `munmap` leaves the old pages in the guest. | Phase 0 probe 5, findings 3 and 8. | The Sentry must see each change of its address space, and call `hv_vm_unmap` and `hv_vm_map`. |
| 2b | No. `hv_vm_map` refuses each region that the process cannot write: program text, read-only data, the shared library cache, the commpage. | Probe 11, `map`: all regions with maximum protection `r-x` or `r--` returned `HV_ERROR`; 5069 MiB of the shared cache was refused. | The guest needs a private copy of each such page. |
| 1b | The Apple counter register (`S3_4_C15_C10_6`) that the commpage selects for `mach_absolute_time` exits to the host. | Probe 11, `time`: exit with syndrome `0x623d3c15`. | Emulate it (one exit for each clock read), or change the mode in the commpage copy. |
| 3 | Possible, not tested. `hv_vcpu_run` is a function call, so there is no signal frame. The switch must be assembly code that moves all registers between the thread and the vCPU. | `hv_vcpu_get_reg` and `hv_vcpu_set_reg` give all of the state (used by the `hvf` platform now). | New code, with no model in the KVM platform. A signal that arrives during `hv_vcpu_run` runs in host mode and does not stop the guest (Phase 0 probe 4). |
| 4 | No. Only the thread that made a vCPU can use it. There are at most 64 vCPUs. | Phase 0 probe 2. | At most 64 threads can be in guest mode. A vCPU cannot move to the thread that needs it. |

## Probe 11 results

The probe maps each region of its own address space below 2^36 into the
guest at IPA = host address, with an identity stage-1 map. Then it calls
host functions at EL1.

| Test | Result |
|---|---|
| `map` | 30 regions mapped (611 MiB). 28 regions refused, all not writable: the text and read-only data of the binary, and 5069 MiB of the shared cache. The commpage was refused. One region (384 GiB) is above 2^36. |
| `pure`: a C function of the binary | Correct result, after the probe copied the text page on the first fault. |
| `time`: `mach_absolute_time` | Correct with the counter register emulated by the host (1 exit). Also correct, with no exit, when the commpage copy selects `CNTVCT_EL0` and the vtimer offset makes the guest counter equal to the host counter. |
| `self`: `pthread_self` | Correct, with `TPIDRRO_EL0` and `TPIDR_EL0` copied from the host thread. |
| `svc`: `getppid` | The `SVC` trapped at EL1. The host ran the call and continued the guest. Correct result. |
| `el0`: 20 million system calls from EL0, returned by EL1 with `ERET` | 22.1 to 23.1 ns each (3 trials), no exits. |

Seven pages were copied for the five calls. The pointer authentication
instructions of the shared cache caused no problem with the keys disabled in
`SCTLR_EL1`.

The 22 ns is a floor: the vector saves no registers and does not change
page tables. A real entry to the Sentry adds this work.

## Costs

| Path | Cost | Source |
|---|---|---|
| EL0 system call, handled at EL1, no exit | 22 ns (floor) | Probe 11 |
| VM exit and entry (`HVC` round trip) | 683 ns | Phase 0 probe 1 |
| System call through the `hvf` platform now | 2.39 µs | `darwin-build.md` |
| First guest access to a mapped page | about 1.15 µs more | Phase 0 probe 5 |
| Unmap, release and fault of one 16 KiB page | about 3 µs | Phase 0 probe 6 |

## Design A: Sentry on the host (current)

Each application system call is an exit. The remaining steps are small: lazy
FP state, and answers in the guest for the few system calls that need no
Sentry state. The floor is the exit cost, 683 ns.

## Design B: the macOS Sentry in the guest (the KVM model)

The Sentry process stays as it is now. A thread goes into guest mode to run
Sentry code and the application, and comes back to host mode for each host
system call.

Work, with the risk of each item:

1.  **Mirror the address space with no help from the kernel.** High risk.
    The Sentry must track each `mmap`, `munmap`, `mprotect` and `madvise`
    of the Go runtime, and each Mach VM call of libSystem (the allocator,
    thread stacks, dyld). A call made in guest mode passes through the trap,
    so it can be seen. A call made in host mode, by any thread, cannot. One
    missed `munmap` makes the guest read old memory with no fault. The KVM
    platform has the kernel for this.
2.  **Copy pages that cannot be mapped.** Medium risk. Text and read-only
    data need copies, made on the first fault. The memory cost is the size
    of the code that runs. The copies are wrong if the source changes.
3.  **Depend on private details of macOS.** High risk for maintenance. The
    commpage layout, the counter register and the internals of libSystem
    are not public interfaces. They can change in a macOS update.
4.  **Write the mode switch.** Medium risk. New assembly code for entry and
    exit with all registers, and a protocol to stop a vCPU. A fault of
    Sentry code in guest mode (for example in `safecopy`) must go back to
    the host as a signal.
5.  **Bind a vCPU to each thread.** Medium risk. At most 64 threads can use
    guest mode. The Go scheduler moves goroutines between threads, so the
    platform must manage which threads have a vCPU.
6.  **Change the address map.** Low risk. The Go heap starts at 2^38 and a
    384 GiB region is above 2^36, so the map from host address to IPA cannot
    be the identity. The KVM platform has the same problem and solves it
    with a region table (`physical_map.go`). The IPA space is 2^40.
7.  **Memory accounting.** Low risk, but visible. A page that the host and
    the guest both touch counts twice in the footprint, and anonymous memory
    in the guest is not released by `madvise` (Phase 0 probe 6). The Go
    runtime releases memory with `madvise`.

Each host system call of the Sentry costs one exit and one entry with all
registers. This is the same as the KVM platform.

## Design C: a Sentry that is always in the guest

The guest holds a Sentry that never runs on the host: a build with no
libSystem, for example the Linux build, at EL1. A small host process gives
it the host services that it needs. The memory of that Sentry is only guest
memory, which the host process allocates. So there is no address space to
mirror, no page to copy, no commpage and no libSystem in the guest.

Work, with the risk of each item:

1.  **A host service layer.** High cost, medium risk. The Linux Sentry is
    allowed about 90 host system calls (`runsc/boot/filter/config`). The
    host process must do each of them with macOS calls: files and sockets
    for the gofer and the network proxy, `futex`, `epoll`, timers, memory
    (`mmap`, `madvise`, `memfd_create`), signals for the Go runtime, and
    threads. This is a small Linux emulation for one trusted program.
2.  **Threads and vCPUs.** Medium risk. A Sentry thread is a guest thread,
    not a host thread. The host process must run more than 64 guest threads
    on at most 64 vCPUs, and must not hold a vCPU for a thread that waits.
3.  **A platform with no host mode.** Medium risk. `Switch` is an `ERET`
    to EL0 from Go code at EL1, as in the KVM platform, but with no
    bluepill. Interrupts for the guest (timer, stop a running application)
    need `hv_vcpus_exit` and an injected interrupt.
4.  **Less reuse of the macOS port.** The macOS code inside the Sentry
    (memory file, host files, terminals) is not used. `runsc`, the gofer,
    the network proxy and the Seatbelt profiles stay.

Each host service call costs one exit, as in design B, but with fewer
registers to move, because the thread does not change mode.

## Security

In designs B and C the Sentry memory is in the VM. Only the stage-1 page
tables and the privilege level protect it from the application, as on the
KVM platform. In design A the Sentry memory is not in the VM. In design C a
Sentry that an attacker controls can reach the host only through the host
service layer, which is a smaller interface than all of XNU. That is a
possible improvement on layer 3 of `SECURITY-MACOS.md`, and it is not
analyzed here.

## What is not tested

-   Go code and the Go runtime at EL1. The probe ran C functions only.
-   More than one thread, and the stop of a running vCPU in this model.
-   The mode switch with all registers, and its cost.
-   The tracking of address space changes (design B).
-   The share of application system calls that need host work.

## Recommended next steps

1.  **Measure the possible gain.** For the workloads of
    `COMPATIBILITY-MACOS.md`, count the application system calls and the
    host system calls of the Sentry. The share of system calls with no host
    work is the share that can go from 2.39 µs to near 22 ns. If the share
    is small for the workloads that matter, stop here.
2.  **Make one spike for the design that step 1 supports.**
    -   B: run a Go function with goroutines at EL1 in the probe process,
        with the mode switch and the address space tracking.
    -   C: start a static `linux/arm64` Go program at EL1 with a host
        service loop, and count the system calls that it needs.
3.  **Decide** with the numbers of steps 1 and 2.

Recommendation: do step 1 first. If the gain is there, spike design C before
design B. Design B needs fewer new parts, but item 1 (address space
tracking) has no complete solution, and item 3 makes each macOS update a
risk.
