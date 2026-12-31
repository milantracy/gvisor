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
-   **The gain for real programs depends on the workload** (measured, see
    "Measured gain"). The estimated saving is 8% to 15% of the run time for
    Python start, a Python HTTP server and a Go build, 16% to 30% for Redis
    and Node.js, and 38% to 63% for programs that make many file or database
    system calls. An in-guest Sentry does not close the gap to Docker
    Desktop for the Python HTTP test.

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

## Measured gain

Question: how many application system calls does the Sentry handle with no
host work? Only those calls can become cheaper with an in-guest Sentry.

Method: a measurement build of the `hvf` platform counts each entry to the
application and its result, the time in `hv_vcpu_run`, the time in `Switch`,
and the time that the Sentry uses between a system call and the next entry of
the same task. A script reads the host system call counters of the Sentry
process (`proc_pidinfo`) before and after each workload. Each workload runs
with `runsc exec` in an idle sandbox, with `--network=sandbox` and the
default root overlay. The harness, the counter patch and the raw results are
in `tools/hvf-probe/exits/` on the probe branch (commit `9e1d8d686`). The
prototype is at `e91e762d4`. The table shows the median of three runs; the
shares differ by less than 6 points between runs.

| Workload | Wall (s) | App syscalls | Host syscalls per app syscall | Sentry time < 1 µs | Overhead per entry (µs) | Overhead share | Estimated saving |
|---|---|---|---|---|---|---|---|
| `getpid` loop (calibration) | 2.8 | 1,000,413 | 0.01 | 100% | 2.4 | 88% | 88% |
| `py-start`: `python3 -c pass`, 100 times | 0.8 | 31,203 | 0.49 | 62% | 3.1 | 14% | 8% to 9% |
| `py-http`: Python HTTP server and client, 5000 connections, loopback | 1.9 | 245,037 | 1.24 | 46% | 3.8 | 26% | 12% to 15% |
| `py-files`: create, read, remove 30,000 files in the root overlay | 2.3 | 511,076 | 0.07 | 67% | 2.5 | 57% | 38% to 44% |
| `py-files-tmpfs`: the same in `/dev/shm` | 1.9 | 511,076 | 0.03 | 80% | 2.5 | 67% | 53% to 64% |
| `py-readtree`: read each file of the Python library (gofer) | 0.2 | 15,481 | 0.81 | 58% | 2.7 | 24% | 14% to 15% |
| `py-sqlite`: 20,000 SQLite transactions | 3.0 | 781,872 | 0.23 | 88% | 2.6 | 69% | 60% to 63% |
| `py-ext-http`: download 4 MiB from the Internet, 10 times | 1.5 | 4,458 | 4.20 | 25% | 18.2 | 28% | 7% to 9% |
| `redis`: `redis-benchmark`, 50 clients, loopback | 7.1 | 2,002,493 | 0.61 | 57% | 3.1 | 43% | 25% to 30% |
| `redis-1c`: the same with 1 client | 6.1 | 1,200,376 | 0.65 | 61% | 2.7 | 27% | 16% to 18% |
| `node-http`: Node.js HTTP server and client, 20,000 requests | 3.3 | 488,909 | 1.00 | 64% | 2.9 | 39% | 25% to 29% |
| `go-build`: `go build -a` of a small program | 4.6 | 284,027 | 1.02 | 48% | 26.0 | 28% | 13% to 16% |

Columns:

-   **Host syscalls per app syscall**: host system calls of the Sentry
    process, without the calls of the vCPU hand-off, divided by the
    application system calls. `hv_vcpu_run` is not in the host counters.
-   **Sentry time < 1 µs**: the share of application system calls for which
    the Sentry needs less than 1 µs before it enters the application again.
    This is the estimate of "no host work": a call that blocks or that makes
    a host system call is not that fast.
-   **Overhead per entry**: the exit (683 ns), the hand-off between the task
    thread and the vCPU thread, and the transfer of registers. It includes
    the time to wake a thread that waits, and the wait for a free vCPU
    (`py-ext-http`, `go-build`).
-   **Overhead share**: the overhead as a share of the busy time (the
    application, the overhead, and Sentry time below 100 µs for each call).
    This is the limit of the gain if no system call had an exit. For the
    workloads with one thread, the busy time agrees with the wall time.
-   **Estimated saving**: the overhead of the calls with a Sentry time below
    1 µs (low value) or below 2 µs (high value), as a share of the busy
    time. It assumes that such a call costs nothing in the guest.

Findings:

1.  **Host work is not rare.** The Sentry makes 0.5 to 1.2 host system calls
    for each application system call in the network workloads, the Python
    start and the Go build. Stack samples of the Sentry and the count of
    context switches point to the sleep and wake of threads by the Go
    scheduler when a task blocks or wakes another task. The counts for each
    host system call are not measured (that needs `dtruss` and root). An
    in-guest Sentry has the same sleep and wake operations, and each of them
    is an exit.
2.  **The gain depends on the workload.** Programs with one thread and many
    small system calls (files in tmpfs, SQLite) can become 1.6 to 2.7 times
    as fast. Network servers on loopback gain 12% to 30%. The Python start
    and the Go build gain 8% to 16%.
3.  **The Python HTTP test stays slow.** It is 2.3 times slower than Docker
    Desktop. Its overhead share is 26%, so no change of the exit cost can
    remove the difference. 40% of its application system calls are `futex`,
    and it has 1.24 host system calls for each application system call. The
    time is in the Sentry and in host thread wake-ups.
4.  **The current design has room.** The overhead per entry is 2.4 µs or
    more, and the exit is 0.68 µs of it. The rest is the hand-off and the
    register transfer (`darwin-build.md`). Work on these parts helps each
    system call, also those with host work, and needs no new design. The
    first such change (the state page, `d56c749ac`) made the workloads 3%
    to 45% faster; see "State page" in `darwin-build.md`. The table above
    is from before that change.

Limits of this measurement: one machine, runs of 0.2 s to 7 s, and a simple
model. The 1 µs limit is an estimate in both directions: a slow call with no
host work is not counted, and a fast host call is counted. For workloads
with more than one thread, the busy time is a sum over threads. The numbers
come from the current design; an in-guest Sentry changes the scheduling.

## Probe 12: a Linux Go program at guest EL1

Decision of 2026-12-30: the goal is a Sentry inside the VM, as on the KVM
platform. Design C is the way to it. Probe 12 (`tools/hvf-probe/el1go.c`,
probe branch `e5adc6939`) tests the base of design C: does the Go runtime
work at guest EL1 with only guest memory, if the host does its Linux system
calls?

Setup: 16 GiB of guest RAM at IPA 0 (one `hv_vm_map`, 152 µs, memory is
committed on use), an identity stage-1 map, and an EL1 vector that is
"HVC, ERET". The probe loads a static `linux/arm64` Go program (not
changed, built with `GOOS=linux`) and starts it at EL1. An `SVC` of the
program exits to the host, the host does the Linux system call and sets X0,
and the vector returns. Each thread of the program (`clone`) is a host
thread with its own vCPU.

Result: the program runs to the end with correct results (the same
checksums as on the host): 8 goroutines with channels and a mutex on 7
threads, 36 garbage collection cycles, timers and sleep, 200,000 `getpid`
calls.

| Measurement | Guest EL1 | The same program on macOS |
|---|---|---|
| 200,000 SHA-256 hashes (no system call) | 9.3 ms | 11.6 ms |
| 20,000 hashes on 8 goroutines (the guest sees 4 CPUs) | 21 to 37 ms | 34 ms |
| One host service call (`getpid`) | 0.79 µs | 13 ns (a macOS system call) |

The program used 26 different Linux system calls. The probe implements
them in about 300 lines: `mmap`, `munmap`, `madvise`, `futex`, `clone`,
`exit`, `nanosleep`, `clock_gettime`, `sched_yield`, `sched_getaffinity`,
`getrandom`, `write`, `read`, `epoll_create1`, `epoll_ctl`, `epoll_pwait`,
`eventfd2`, and calls that only return (signals, `mprotect`, `fcntl`).

Not in this probe, and necessary for a Sentry:

-   **Signals.** The Go runtime uses a signal to stop a goroutine that does
    not yield (`tgkill`), and the Sentry uses signals for faults in
    `safecopy`. The probe ignores them. A real layer must deliver an
    exception or an interrupt to EL1 and start the handler of the Go
    runtime.
-   **Memory protection.** All RAM is read, write and execute. `mprotect`
    and `PROT_NONE` do nothing, so a nil pointer does not fault.
-   **Release of memory.** `madvise` only writes zeros. Pages stay
    committed (Phase 0 probe 6).
-   **Files and sockets.** The Sentry needs host file descriptors for the
    gofer, the network proxy, memory files and control. The layer must
    give them to the guest with `read`, `write`, `sendmsg`, `recvmsg` with
    descriptors, `epoll`, and `mmap` of files into guest memory.
-   **More threads than vCPUs.** The VM has 64 vCPUs. The probe gives each
    thread one.
-   **An application at EL0 under this program.** See part 2 below.

## Probe 12, part 2: an application at EL0 under a Go program at EL1

`el1go/kernel` is a second guest program for the same host probe. It is a
`linux/arm64` Go program with 30 lines of Go assembly. At EL1 it does the
work that `ring0` and `pagetables` do in the KVM platform:

-   It makes its own page tables and vectors, and sets `TCR_EL1`,
    `TTBR0_EL1`, `TTBR1_EL1` and `VBAR_EL1`.
-   It makes page tables for an application: one code page and one data
    page, with EL0 access, and a different ASID.
-   It enters the application with `ERET`. A system call of the
    application comes to the vector at EL1. The vector saves X0 to X30,
    SP, PC, PSTATE, ESR and FAR, goes back to the page tables of the Go
    program, and returns to the Go function that entered the application.

The upper half of the address space (TTBR1) has all of the RAM for EL1
only. The vectors, the enter routine and the saved state are used at these
addresses, because they must be valid with both sets of page tables. A
system call of the Go program itself (`SVC` at EL1) still goes to the host.

Results, three runs:

| Test | Result |
| --- | --- |
| 1000 system calls of the application | all handled in Go at EL1; the host got no exit for them |
| One application system call, round trip | 65 to 66 ns (5,000,000 calls in 0.33 s) |
| The application reads memory of the Go program | data abort at EL0 (exception class 0x24), handled in Go |
| The application reads an upper-half address | data abort at EL0, handled in Go |

For comparison, the same round trip costs 930 to 950 ns in the current
design (design A), and a system call of a native macOS process costs about
13 ns for `getpid`. The floor from probe 11 is 22 ns; the difference is
the save and load of all general registers, two changes of `TTBR0_EL1`
with `ISB`, and the Go code between them.

Not in this test: floating-point state (the Go program and the
application share the FP registers), interrupts while the application
runs (the stop of a vCPU from another thread), more than one vCPU in the
application, and TLB work when application page tables change.

## Probe 12, part 3: signals and faults at EL1

The host probe (`el1go`) now gives the program Linux signals and memory
protection. `el1go/signals` is the test program.

-   **Signals.** `tgkill` sets a bit for the target thread and makes its
    vCPU exit (`hv_vcpus_exit`). The host writes the Linux signal frame
    (`siginfo`, `ucontext`, general registers, floating-point registers) to
    the signal stack of the thread, and sets PC to the handler.
    `rt_sigreturn` loads the registers from the frame. `rt_sigaction`,
    `rt_sigprocmask` and `sigaltstack` have their Linux behavior.
-   **Faults.** An access that the page tables do not permit becomes
    `SIGSEGV` with the fault address, and the Go runtime changes it into a
    panic.
-   **Memory protection.** `mmap`, `mprotect` and `munmap` set the access of
    pages. The text of the program is read-only.

Results, three runs, all tests pass:

| Test | Result |
| --- | --- |
| 200 garbage collections while 3 goroutines are in loops with no call | 89 to 91 ms. The runtime can stop these goroutines with a signal only. |
| Float and SHA-256 work during 300 garbage collections | about 17,000 rounds, 0 wrong: a signal handler does not change the floating-point state |
| Load from a nil pointer | Go panic, recovered |
| Load from a `PROT_NONE` page, store to a read-only page, store to the program text, load from an address with no memory | fault with the correct address, recovered |
| 20,000 faults with `recover` | 2.7 µs for each |
| Signals | about 9,650 sent, all handlers started; 20,005 faults given to a handler |

Not done: a signal for a thread that is in an application at EL0 waits
until the next exit of that thread.

## Probe 13: the Linux Sentry at guest EL1

`el1linux` is a new host probe. The Sentry needs more than probe 12 gave:
its first check (`linux.TaskSize`) needs a 48-bit address space, and it
needs 4 KiB pages, but the granule of Hypervisor.framework in stage 2 is
16 KiB. Thus the host must make the stage-1 page tables of the program.
`el1linux` is a small Linux process layer:

-   **Address space.** A list of areas, as Linux has. `mmap` with and with
    no `MAP_FIXED`, `munmap`, `mprotect` and `madvise(MADV_DONTNEED)` have
    their Linux behavior. The program gets a page of the guest RAM at the
    first access (a stage-1 fault that the host handles; the program does
    not see it). `MADV_DONTNEED` and `munmap` give pages back to the pool.
-   **TLB.** When the host removes or changes a valid entry, it runs four
    instructions in the guest (`tlbi vmalle1is`, and an `HVC` to come back)
    before the system call returns.
-   **Access to the memory of the program.** The host reads and writes the
    arguments of a system call through the page tables.
-   **Memory files.** `memfd_create` makes a file whose pages are in the
    guest RAM. A mapping of the file is a page table entry and no more, so
    two mappings of one page are possible. The memory file of the Sentry is
    such a file.
-   **Files of Linux.** The host has no `/proc` and no `/sys`. The probe
    gives `/proc/sys/vm/mmap_min_addr` and returns `ENOENT` for the others.
-   Signals, threads, `futex`, time and a minimal `epoll` as in probe 12.

The Sentry is the upstream `go` branch (commit `b7ef2534a0ae`), built with
`GOOS=linux GOARCH=arm64`, with one addition: a skeleton platform `el1`
(`el1linux/sentry-el1.patch`, 150 lines). No platform of the Sentry can
operate in the guest: `systrap` and `ptrace` need subprocesses and
`ptrace`, and `kvm` needs `/dev/kvm`. The skeleton lets the Sentry start;
it cannot run an application.

Results:

-   The two Go test programs of probe 12 pass on `el1linux` with the same
    results.
-   `runsc --version` of the unchanged Linux binary runs.
-   `runsc boot` with the skeleton platform reads the OCI spec, starts
    `cpuid` and `ring0`, makes the memory files, the kernel, the loader and
    the control server, calibrates its clocks, and stays in operation. It
    waits for the start command.
-   To this point the Sentry makes 38 different system calls. 37 are in the
    probe. The one that is missing is `accept4`, for the control server.
-   The start of the Sentry takes 34 MiB of guest RAM.

The system calls to this point, with their counts: `clock_gettime` (717),
`write` (190), `rt_sigaction` (122), `nanosleep` (69), `futex` (50), `mmap`
(31), `fcntl` (20), `rt_sigprocmask` (14), `openat` (12), `sigaltstack`
(10), `sched_yield` (10), `gettid` (9), `getpid` (6), `read` (5),
`epoll_pwait` (5), `clone` (4), `prlimit64` (3), `epoll_ctl` (3), `close`
(3), `ftruncate` (3), `sched_getaffinity` (2), `madvise` (2), `tgkill` (2),
`getuid` (2), `eventfd2` (2), `newfstatat` (2), `pread64` (2), `getrandom`
(2), `memfd_create` (2), and one each of `prctl`, `readlinkat`, `uname`,
`epoll_create1`, `fstat`, `getppid`, `getgid`, `munmap`, `accept4`.

The seccomp filter of the Sentry (`runsc/boot/filter/config`) permits 80
system calls. The start uses 29 of them. The other 51 are for work after
the start, and the probe does not have most of them:

-   Sockets and the control server: `recvmsg`, `sendmsg`, `recvmmsg`,
    `sendmmsg`, `getsockopt`, `shutdown`, `ppoll`.
-   Files of the gofer (only with `--directfs`): `fchmodat`, `fchownat`,
    `linkat`, `mkdirat`, `mknodat`, `renameat2`, `symlinkat`, `unlinkat`,
    `utimensat`, `statx`, `getdents64`, the extended attribute calls,
    `fsync`, `fdatasync`, `fstatfs`.
-   Timers: `timer_create`, `timer_settime`, `timer_delete`, `setitimer`.
-   Others: `fallocate`, `mprotect`, `mincore`, `mlock`, `munlock`,
    `membarrier`, `preadv2`, `pwritev2`, `readv`, `writev`, `lseek`, `dup`,
    `dup3`, `ioctl`, `getcpu`, `exit`, `exit_group`, `rt_sigreturn`,
    `tgkill`, `restart_syscall`.

What the test does not show:

-   The Sentry did not install its seccomp filter. It does that after the
    start command. In the guest the filter has no function: the control is
    the set of system calls that the host layer has.
-   `/proc/cpuinfo` and `/proc/self/auxv` were not there (they are now), so
    the Sentry logged that it could not read the CPU features.
-   `clock_gettime` is a system call to the host (0.8 µs), because the
    program has no vDSO.
-   At the time of this probe, the host layer had no shared mapping of a
    host file, which the gofer and the `flipcall` channels of `lisafs`
    need. It has one now: see "`runsc` with the Sentry inside the VM".

## The platform `el1`: an application under the Sentry

`el1linux/sentry-el1.patch` now has a platform, not a skeleton:
`pkg/sentry/platform/el1`, about 1000 lines of Go and 60 lines of
assembly, and 480 lines of tests. It implements `platform.Platform` for a Sentry at EL1.

How it works:

-   **Switch.** Code of the platform in the upper half of the address space
    loads the registers and the floating-point state of the application,
    changes `TTBR0_EL1` to the application page tables, and enters EL0 with
    `ERET`. An exception from EL0 goes to the vectors of the platform. They
    save the state, change `TTBR0_EL1` back, and return to `Switch`. The VM
    does not exit.
-   **Vectors.** The platform sets `VBAR_EL1` to its own table. The entries
    for exceptions from EL1 have the code of the host layer (`HVC`, then
    `ERET`), so a system call of the Sentry still goes to the host.
-   **Address spaces.** `MapFile` gets the Sentry address of the pages from
    `MapInternal`, asks the host layer for their guest-physical addresses,
    and writes the application page tables with `pkg/ring0/pagetables`.
    Each address space has an ASID. `Unmap` and a changed mapping flush the
    ASID on all vCPUs from the Sentry (`TLBI ASIDE1IS`).
-   **Interrupt.** `Interrupt` sets a flag in the state of the context and
    sends a signal to the thread. If the thread is in the application, the
    host layer makes a virtual IRQ pending, and the IRQ vector returns to
    `Switch`. The enter code reads the flag after it writes the thread ID,
    so an interrupt that comes before the `ERET` is not lost.
-   **Go runtime.** `Switch` tells the runtime that the goroutine is in a
    system call (as the KVM platform does), so a garbage collection does
    not wait for an application.

The host layer got three calls for the platform, and no more:
`el1_map_upper` (a second mapping of Sentry pages in the upper half, for
EL1 only), `el1_translate` (guest-physical addresses of Sentry pages) and
`el1_alloc_contig` (memory with adjacent guest-physical pages, for page
tables). The page table entries of the Sentry are now not global, because
the application has other page tables with another ASID.

Results (`make run-el1-platform`). The tests ran 20 times each with 1, 2
and 4 CPUs, and all passed:

| Test | What it shows |
| --- | --- |
| `TestRegisters` | 1000 system calls: X0 to X30, SP, PSTATE, TPIDR_EL0, FPSR, FPCR and Q0 to Q31 go to the application and come back with no change |
| `TestApplicationState` | the Sentry sees changes of general, floating-point and TLS registers |
| `TestFaults` | a fault has the correct address, access type and code; a load works after the Sentry maps the page; a store to a read-only page faults; a fault comes after `Unmap`; the application cannot read a Go variable of the Sentry, the state of its context, or the vectors |
| `TestAddressSpaces` | three address spaces with different pages at one address |
| `TestMemoryFile` | 300 pages of a `pgalloc.MemoryFile` mapped with `MapFile`: the application writes them, the Sentry reads them |
| `TestInterrupt`, `TestInterruptRace` | `Interrupt` stops an application in a loop with no system call; 200,000 calls with interrupts at all points |
| `TestGarbageCollection` | 20 garbage collections while an application is in a loop |
| `TestConcurrent` | 8 applications on parallel threads, 50,000 system calls each |

| Benchmark | Result |
| --- | --- |
| `BenchmarkSyscall` (one round trip through `Switch`) | 145 to 153 ns |
| `BenchmarkSyscallParallel`, 4 CPUs | 39 to 45 ns for each call in total, thus about 160 to 180 ns on each thread |
| For comparison: the same benchmark of the `hvf` platform (design A) | 930 to 950 ns |
| For comparison: part 2 of probe 12 (general registers only, no Go runtime call) | 65 ns |

The 80 ns above part 2 are the floating-point state (32 vector registers
in each direction), the two calls into the Go runtime, and the copies of
the registers. The cost is not divided by measurement.

Limits of the platform:

-   Containers run on it (see the next section), but with one root file
    system type only and with no gofer.
-   A signal for a thread that is in the short code between `Switch` and
    the application waits for the next exit of that thread.
-   There are 254 ASIDs. More address spaces share one ASID and flush at
    each `Switch`.
-   An application instruction that reads an ID register gets `SIGILL`.
-   The guest-physical address of a page must not change while an
    application has it. This is true for a memory file of the host layer.
    It is not examined for other files.

## Containers under the Sentry at EL1

A container now runs in this design. The Sentry is the binary that
upstream builds for Linux (`GOOS=linux`), with the platform `el1`. It runs
at EL1 on the host layer of probe 13. The application runs at EL0 of the
same VM.

What was added:

-   **Host layer** (`el1linux.c`): unix sockets (`socket`, `socketpair`,
    `bind`, `listen`, `accept4`, `connect`, `sendmsg` and `recvmsg` with
    file descriptors, `getsockopt`), `epoll` on a host kqueue, `eventfd`
    on a host pipe, `ppoll`, vector I/O at an offset, `fstatfs`, `mseal`
    (a sealed area cannot change), and the program headers in the
    auxiliary vector (the Sentry seals its code before it starts the
    application).
-   **Platform**: the application can read the counters
    (`CNTKCTL_EL1`). The vDSO of the Sentry reads the virtual counter for
    `clock_gettime`.
-   **`el1linux/run.py`** does the work of `runsc run` for one container.
    It starts the Sentry with the OCI spec, the control socket, the root
    file system and pipes for the standard files. Then it speaks the
    control protocol of the Sentry: `SetNetworkArgs` (loopback interface),
    `StartRoot` and `Wait`.
-   **`el1linux/mkerofs.py`** makes an EROFS image from a directory or
    from a `docker export` tar file. The Sentry mounts the image as the
    root file system, with an overlay in memory
    (`--gofer-mount-confs=erofs:memory`). Thus no gofer is necessary for
    these tests.

Results:

| Container | Result |
| --- | --- |
| Go test program (`make run-el1linux-container`) | files, the overlay, 8 goroutines, exit status; `getppid` costs 232 to 244 ns |
| `alpine:3.20`, shell commands | pipes, `fork` and `exec`, programs with dynamic linking, `/proc`; exit status 3 and death by `SIGKILL` come back correctly |
| `python:3.13-slim`, a test with `hashlib`, `sqlite3`, 8 threads and a subprocess | 20 of 20 runs correct; one run takes 0.4 s in total, with the start of the VM and of the Sentry; `os.getppid` costs 232 to 284 ns; 64 MiB of guest RAM |
| `redis:alpine`, server and `redis-benchmark` in one container (loopback of netstack, 10 connections) | `SET` 62,000 and `GET` 72,000 requests each second |

No comparison run with design A was made for these containers on the same
day, so this document gives none.

These tests had no gofer, no network other than loopback, no terminal,
one container, and no limit on the host layer. The next section removes
these limits.

## `runsc` with the Sentry inside the VM

`runsc --platform=el1` on the `macos-port/prototype` branch now runs
containers in this design, end to end. The processes are those of
`runsc` on macOS (`runsc`, the gofer, the network proxy
`runsc-netgofer`), but the sandbox process is the host layer with the
Linux Sentry in its VM.

What is in the prototype branch:

-   `pkg/sentry/platform/el1`: the platform, with the emulation of ID
    register reads of the application (`MRS` at EL0 traps to EL1 with
    exception class 0x18 on this Mac; the syndrome has the register).
-   `//runsc/cmd/sentry:gvisor_sentry_el1`: the Sentry as a Linux binary
    with the Go tag `gvisor_el1`, which selects `el1` as its only
    platform. `systrap` cannot build on macOS (its stub needs a Linux C
    compiler). Build with `--config=el1`
    (`--platforms=@io_bazel_rules_go//go/toolchain:linux_arm64` and
    4 KiB pages).
-   `//runsc/el1host:gvisor_el1_host`: probe 13 as one C file, signed
    with the hypervisor entitlement by the build.
-   `runsc/sandbox/sandbox_darwin.go`: for `el1`, the sandbox command is
    `gvisor_el1_host gvisor_sentry_el1 boot ...`.

What the host layer got for this:

-   **Host files as guest memory.** The earlier text of this document
    said that a shared mapping of a host file is not possible, because
    the host has 16 KiB pages and the guest has 4 KiB pages. That was
    wrong. The host layer reserves host address space for the whole
    guest-physical space (36 bits). The RAM is at address 0. Above it is
    a window. For `mmap(MAP_SHARED, fd)` the host layer maps the file at
    a 16 KiB boundary in the window, gives the range to
    `hv_vm_map`, and the 4 KiB page table entries of the guest point
    into it. The memory is that of the file. `flipcall` of the gofer and
    the mappings of files that the gofer gives work with it. A futex on
    such memory uses `os_sync_wait_on_address` with the shared flag,
    which works across processes, as the darwin gofer does.
-   `hv_vm_map` refuses a `MAP_SHARED` mapping that the host cannot
    write (error `0xfae94001`). A `MAP_PRIVATE` read-only mapping of the
    file is equal to it and is accepted.
-   A terminal: the `ioctl` calls for the terminal settings, the window
    size and the foreground process group, with the translation between
    the Linux and the macOS layouts.
-   CPU features: `AT_HWCAP` from the `hw.optional.arm.*` sysctls, and
    `/proc/self/auxv` and `/proc/cpuinfo` for the Sentry.
    `SCTLR_EL1` lets EL0 read `CTR_EL0` and use `DC ZVA` and the cache
    instructions, as on Linux (Node.js needs `CTR_EL0`).
-   `ppoll` on a kqueue (it must report the shutdown of a socket),
    `PR_SET_PDEATHSIG` with a thread that watches the parent process,
    `fallocate` on host files, the environment, one host call for vector
    I/O on a socket (a datagram for each vector broke TCP through the
    network proxy), and `RLIMIT_NOFILE` from the host.
-   **Confinement.** When the Sentry makes its `seccomp` call, the host
    layer applies a Seatbelt profile to itself: deny all, and allow only
    `file-read-metadata` for the files that are open and for the
    directories of the gofer. This is the profile of the `hvf` Sentry.
    The host layer checks that an open of a file then fails.

Results (2026-12-30, the tests of `COMPATIBILITY-MACOS.md` on the
prototype branch):

| Test | `el1` | `hvf`, same day |
| --- | --- | --- |
| `alpine`: `apk add curl jq git`, HTTPS | pass | pass |
| `python`: `pip install numpy pandas requests`, and use of them | pass, 15 of 15 runs with the last host layer | not run |
| `python`: HTTP server, 32 client threads | 876 to 2137 requests/s (6 runs) | 323 to 972 (4 runs) |
| `node`: `npm install express`, server, workers, HTTPS | pass | pass |
| `golang`: `go get`, `go build`, `go test strings` | pass, 6.2 s | pass, 6.4 s |
| `nginx`: 200 requests | pass | not run |
| `redis-benchmark`, 50000 requests | SET 48,600 to 68,900, GET 62,300 to 104,800 requests/s (5 runs) | SET 39,000 to 44,800, GET 44,900 to 55,600 (3 runs) |
| `postgres`: `pgbench`, 4 clients, 10 s | 15,900 and 17,800 transactions/s | 7,800 (1 run) |
| System call tests, 60 binaries, 3092 cases | 2992 pass, 99 skip, 1 fail | 2993 pass, 99 skip (2026-11-08) |

The one failure is a test helper that was built for 16 KiB pages and
prints a warning on 4 KiB pages. The numbers are from a few runs on a Mac
that did other work at the same time: they show the direction only. Also
tested: a shell on a terminal, and `create`, `start`, `state`, `exec`,
`ps`, `kill`, `wait` and `delete`.

Problems:

-   **A process that cannot be stopped: a problem of macOS, now
    avoided.** One time, a write of the Sentry to the file of the root
    overlay did not return, and the host process then stayed in the exit
    state: `SIGKILL` did not remove it. The cause is in macOS 26.6.2 and
    needs no VM: `pwrite` to a file from a `MAP_SHARED` mapping of the
    same file does not return if one 16 KiB page is in the source and in
    the range that the write changes. `tools/hvf-probe/filewrite-hang.c`
    (probe 14) shows it with one call. A source 64 KiB away, or in
    another part of the file, is no problem (300,000 writes each). In the
    Sentry, the source of a write to a `tmpfs` file can be application
    memory that is a mapping of a `tmpfs` file, and all `tmpfs` files of
    the root overlay are in one host file. With 4 KiB pages in the guest,
    two files can also have parts of one 16 KiB host page. The `hvf`
    Sentry had the same problem: the same application program stopped
    it. Fix, in the two designs: host file reads and writes go through a
    buffer of the Sentry (`pkg/sentry/hostfd` on darwin) or of the host
    layer, so a file mapping is never the buffer of a host read or write.
    `test/syscalls/macos/selfwrite.py` makes the writes that stopped the
    two; the two pass it now. The process that stays uses no memory and
    no CPU, but only a start of the Mac removes it.
-   The host layer is C code that an attacker who controls the Sentry
    can send any arguments to. It has no review and no fuzzing.
-   The VM has 16 GiB of RAM for the Sentry and the application, and
    gives no memory back before the sandbox stops.
-   An access of the application to a mapped host file after its end
    gave `SIGBUS` correctly in two tests (the file made shorter in the
    container, and on the Mac). A fault of stage 2 that goes to the host
    layer has no handler: the sandbox stops. No test reached it.
-   Not tested with `el1`: more than one container in a sandbox,
    checkpoint, bind mounts that the application writes, `--network=none`
    after the last changes, and long runs.

## What is not tested

-   The Go runtime at EL1 in design B (darwin build). For design C, probe
    12 ran it.
-   More than one thread, and the stop of a running vCPU in this model.
-   The mode switch with all registers, and its cost.
-   The tracking of address space changes (design B).
-   The count of each host system call of the Sentry, by name.

## Next steps

The goal is a Sentry inside the VM (decision of 2026-12-30). Steps, each
with a result that can be checked:

1.  **Done: the Go runtime at EL1** (probe 12).
2.  **Done: an application at EL0 under a Go program at EL1** (probe 12,
    part 2). An application system call costs 65 ns with no exit.
3.  **Done: signals and faults at EL1** (probe 12, part 3).
4.  **Done: start the Linux Sentry on the host layer** (probe 13). With a
    skeleton platform it starts and waits for the start command. It makes
    38 different system calls.
5.  **Done: a platform for the guest** (`el1`, see above). One system
    call of the application costs about 150 ns.
6.  **Done: sockets, the control server and a container** (see
    "Containers under the Sentry at EL1"). Alpine, Python and redis
    images run from an EROFS root file system.
7.  **Done: the gofer and the network proxy.** Host files are guest
    memory through a window of guest-physical addresses.
8.  **Partly done: the host layer in `runsc`.** `runsc --platform=el1`
    starts it, it is in the prototype branch
    (`//runsc/el1host`), it confines itself, and a terminal, `exec` and
    the lifecycle commands work. It is still C. To write it in Go as a
    part of `runsc`, and to review it, is open.
9.  **Done: CPU features for the application.**
10. **Done: the cause of the process that could not be stopped** (a
    macOS problem with a file write from a mapping of the same file; see
    "Problems" above). `el1` has had far less use than `hvf`, so `hvf` is
    still the default platform.
11. Give memory back to the host, more than one container, the system
    call tests built for 4 KiB pages, and the other test binaries.

Steps 1 to 4 are in the probe (C host). Step 5 is new code in the Sentry.
