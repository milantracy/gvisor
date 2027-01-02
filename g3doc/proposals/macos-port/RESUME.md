# Resuming the gVisor-on-macOS work

This directory holds the output of a feasibility study done on 2026-11-06 on a
Linux machine. Claude Code sessions do not transfer between machines, so a new
session on the MacBook starts from these files. Everything the new session
needs is in this directory and in the gVisor checkout it lives in.

## Goal

A native macOS binary that starts the gVisor Sentry and the other gVisor
components on the Mac and runs Linux programs in it. Agreed on 2026-11-06.

| Component | On Linux today | On macOS | Phase |
|---|---|---|---|
| Sentry (the gVisor kernel) | Runs inside `runsc` | The same Go code, with darwin files for its Linux-only leaf packages | 1 |
| Platform (traps application syscalls) | ptrace, systrap, or KVM | New `hvf` platform on Hypervisor.framework | 1 |
| Launcher | `runsc` | A small darwin command that boots the Sentry and runs one program | 1 |
| Root filesystem | Gofer, EROFS, overlay | EROFS image | 1 |
| Host files | Gofer process with directfs | A darwin gofer process | 2 |
| Networking | netstack with host link endpoints | netstack with a packet link to a user-space proxy process (`hvfboot net`); vmnet needs root or a restricted entitlement | 2 |
| Sentry confinement | seccomp and namespaces | Seatbelt profile and a separate gofer process | 2 |
| `runsc`-style CLI | `runsc run`, OCI | Grows from the launcher as Phase 2 lands | 2 and later |

The Phase 1 exit criterion is static busybox `echo hello` and `dmesg` from an
EROFS root. A full `runsc` build on macOS is not a Phase 1 goal. Linux builds
must not change.

## What is here

| File | What it is |
|---|---|
| `phase0-results.md` | Phase 0 probe results and summary. |
| `memory-mapping-options.md` | Whole-VA (A) against on-demand IPA registry (B); (B) is decided. |
| `darwin-build.md` | macOS host setup and the state of the native darwin Bazel build. |
| `runsc-comparison.md` | `runsc` on Linux and the macOS port, layer by layer: processes, file systems, confinement of the Sentry and the gofer, networking, with status. |
| `feasibility-report.md` | The reviewed report (~9,100 words). Passed three rounds of independent review on 2026-11-06; both reviewers agree with the final design. Read this first. |
| `research_notes/sentry_platform_host_dependencies.md` | Inventory of Linux-host dependencies in the platform, ring0, pgalloc, signal and syscall layers, with `file:line` references at commit `f51a205a8`. |
| `research_notes/runsc_fs_net_build_dependencies.md` | Same inventory for runsc, gofer/lisafs/directfs/EROFS, netstack link layers, seccomp/cgroups, and the Bazel/`go` branch build. Includes the `GOOS=darwin` build experiment results. |
| `research_notes/macos_hypervisor_and_host_primitives.md` | Hypervisor.framework API facts (arm64 and Intel), XNU interception limits, kqueue/shm/madvise/utun/vmnet equivalents, signal layout. One erratum is marked inline (`hv_vcpu_invalidate_tlb` is macOS 27+). |
| `research_notes/go_darwin_apple_silicon_constraints.md` | Go-on-Darwin facts: libSystem syscalls, cgo-free bindings, 16 KiB pages, W^X, PAC, Rosetta, CI runners, codesign. |
| `research_notes/prior_art_and_ecosystem.md` | maci0/gvisor fork, Noah, Carrick, Apple `container`, Lima/Docker Desktop, upstream issue #1270 and the Oct 2026 CNCF post. |

## Branches

All branches are on the `milantracy` remote and start from `master`.

| Branch | What it has |
|---|---|
| `macos-port/research` | This directory: the feasibility study, notes, decisions, Phase 0 results, and status. |
| `macos-port/probe` | `tools/hvf-probe/`: the Phase 0 C probes and the KVM counterpart of probe 1. `tools/hvf-probe/README.md` tells how to run them. |
| `macos-port/hvf` | **The implementation (since 2026-12-31).** One commit on a newer `master` (`5b39b1a8d9`), and commits after it. The Sentry runs inside the VM. The former `el1` platform has the name `hvf` here: `pkg/sentry/platform/hvf`, `runsc/hvfhost` (`gvisor_hvf_host`), `--config=hvf`. The earlier design (Sentry on the host) is not in this branch. Worktree on this Mac: `/Users/jing/workspace/gvisor-hvf`. New code goes here. |
| `macos-port/hvf-legacy` | A copy of `macos-port/prototype` at `2738765526`: the earlier design, where `hvf` was the platform with the Sentry on the host, and `el1` the platform with the Sentry in the VM. No new commits. |
| `macos-port/prototype` | The same commit as `macos-port/hvf-legacy`. No new commits. |

Platform names follow the mechanism, as `kvm` and `systrap` do. Do not
confuse the `hvf` of `macos-port/hvf` (Sentry in the VM) with the `hvf` of
the two older branches (Sentry on the host).

`macos-port/darwin-shims` has research, probe and prototype in one history,
and `macos-port/phase0-probe` and `macos-port/darwin-build` are earlier
snapshots. They get no new commits.

## Decisions already made (do not re-litigate without new data)

- Hypervisor.framework only, Apple Silicon (arm64) only. ptrace and systrap cannot be ported; Intel Macs are end-of-life.
- **The Sentry runs inside the VM, as with KVM on Linux (decided 2026-12-30, the only design of `macos-port/hvf` since 2026-12-31).** It is the Linux build of the Sentry at EL1, and a macOS host program does its Linux system calls. The items below about a Sentry on the host (EL1 stub, vCPU pool, `pagesize_16k`, IPA registry, TLBI mailbox, `pkg/hvf`) describe the earlier design on `macos-port/hvf-legacy`.
- (Earlier design.) Phase 1 runs the Sentry on the host with a small EL1 stub in the guest (the maci0 fork's model). The in-guest Sentry (KVM model) is a Phase 3 spike whose measurements belong in Phase 0.
- A fixed pool of vCPU-owning locked threads with a systrap-style spin-then-futex hand-off and task affinity. KVM's `machine.Get()` vCPU rebinding cannot be ported because HVF binds a vCPU to its creating thread.
- `pagesize_16k` variant of `hostarch`/`ring0`/`pagetables` for Phase 1, including the vDSO linker-script `_params` offset. A 4 KiB guest view is a Phase 2 option gated on a measured compatibility need.
- On-demand IPA registry (B), decided 2026-11-06 from the Phase 0 data (`memory-mapping-options.md`). HVF stage 2 does not follow host VA changes, so a KVM-style whole-VA mapping (A) is not possible. `MapFile` maps `memmap.File` ranges with `hv_vm_map`, and the owner of a host mapping calls `hv_vm_unmap` before it unmaps or reuses it. Decommit is `F_PUNCHHOLE` for an APFS memory file, and unmap, release, remap on fault otherwise.
- The EL1 stub carries the fast-path table, EL0 ID-register `MRS` emulation, and a TLBI mailbox executed on every guest entry (a host-side Sentry cannot `tlbi`; `hv_vcpu_invalidate_tlb` is macOS 27+).
- Lazy FP/SIMD via the systrap `PullFullState` contract, with FP save/restore on every vCPU hand-off between different tasks.
- Hypervisor.framework bindings are cgo-free and in tree at `pkg/hvf`; the platform is in tree at `pkg/sentry/platform/hvf`; darwin host shims for the leaf packages are in tree, aimed at upstream.
- The work is not tracked on google/gvisor#1270 or any other upstream issue.

## Status

Phase 0 probes 1-10 are done (2026-11-06, Apple M2 Max, macOS 26.6.2). The
results and a summary are in `phase0-results.md`; the probes are in
`tools/hvf-probe/` on the `macos-port/probe` branch. Still open: the
KVM comparison for probe 1 on an arm64 Linux host (`tools/hvf-probe/kvm/`).
The A/B decision is (B).

The implementation is on `macos-port/prototype` (`darwin-build.md` has the
host setup and the build history). Native Bazel works on the
Mac. The first and second layers are done (see the progress table in
`darwin-build.md`); package tests run on darwin, and flipcall uses
`os_sync_wait_on_address`. `pgalloc` decommits with `F_PUNCHHOLE` (registry
requirement 7). All 12 demo-path targets build on darwin (2026-11-07). Host
TTYs work (termios translated to darwin; `--console-socket`). `pkg/hvf`, the
cgo-free Hypervisor.framework binding, is done; its test runs guest code and
an HVC round trip costs about 720 ns from Go (2026-11-07). The
`pagesize_16k` variant is done and is the default on macOS hosts
(`.bazelrc`); the vDSO parameters are now in the last 4 KiB of the
parameter page. The IPA registry
(`pkg/sentry/platform/hvf/ipa`) and the `memutil.MappingObserver` hooks in
`pgalloc`, `fsutil` and `erofs` are done. The `hvf` platform runs hand-written EL0 code
through `Context.Switch` (checkpoint 2, 2026-11-07). `runsc/hvfboot` runs
Debian's static busybox from an EROFS image with 16 KiB blocks: `echo
hello`, `dmesg`, and `sh -c` with fork, exec, pipes and exit statuses
(checkpoints 3 and 4, the Phase 1 exit criterion, 2026-11-07).

Short-term goal (2026-11-07): run a Python program. Reached the same day:
`python:3.13-slim` from an EROFS image passes a 14-check stdlib smoke test
(threads, subprocess, asyncio, sqlite3, multiprocessing; see
`darwin-build.md`). With `hvfboot` signed at build time, `python3 -c pass`
starts in 22 ms (`docker run`: 193 ms). Page tables are released and
recycled safely. A system call through `Switch` costs 0.95 µs since the state page
(`d56c749ac`) and a vCPU for each thread (`bac2c8dcd`, with ASIDs in
`f33e11597`), all of 2026-12-30; see `darwin-build.md`. Two workloads
(`redis-1c`, `node-http`) became 13% to 16% slower with the vCPU for each
thread, and the cause is not found. The cost was
2.39 µs (13.6 µs
before the spin-then-wait hand-off and batched register calls; see
`darwin-build.md`).

Phase 2 started on 2026-11-07 with the gofer. The lisafs server
(`runsc/gofer/fs`) runs on darwin and passes the lisafs test suite, and the
Sentry's gofer client builds on darwin with lisafs only (no directfs); see
"Gofer" in `darwin-build.md`. The port follows the `runsc` process model: one
gofer process serves all host mounts, and Seatbelt profiles replace the
`pivot_root`, `chroot`, namespaces and seccomp of `runsc`
(`runsc-comparison.md`). `hvfboot -v host:guest[:ro]` works: one
`hvfboot gofer` process serves all host mounts, and Python reads and writes
host files through it ("Host mounts" in `darwin-build.md`). The gofer maps
the sandbox root to the user, as the user namespace of rootless `runsc`
does. A Seatbelt profile confines the gofer to its mount sources and a
private `TMPDIR`, and denies exec and network (`//pkg/seatbelt`). The
Sentry opens its host resources, then applies a Seatbelt profile that denies
all file access, exec, network and IPC, in place of the `pivot_root` of
`runsc`; it allows only `fstat` of its standard I/O files and of files under
the mount sources. Networking works as in `runsc`: the Sentry runs netstack
and has only a packet link, here a datagram socket pair to a network proxy
process (`hvfboot net`) that makes the host connections and runs under its
own Seatbelt profile; `pip download` works ("Networking" in
`darwin-build.md`).

`hvfboot` is to become `runsc` on darwin, in steps, not a second runtime
(decided 2026-11-07). All four steps are done (2026-11-07): `runsc` is an
OCI runtime on darwin with the `runsc` process model ("runsc on darwin" in
`darwin-build.md`). `runsc` starts a gofer (`runsc gofer`), the Sentry
(`gvisor-bin/gvisor_sentry`, signed at build time) and, with
`--network=sandbox`, the network proxy (`gvisor-bin/runsc-netgofer`). Each
runs under its own Seatbelt profile, in place of the namespaces,
`pivot_root`, `chroot` and seccomp of `runsc`. `create`, `start`, `state`,
`list`, `ps`, `events`, `exec`, `kill`, `wait`, `delete`, `run` and `do`
work with an EROFS root or a directory root served by the gofer. `runsc do`
runs `python3 -c pass` in 37 ms. The Linux code paths do not change: Linux
code moved into `_linux.go` files, and the Linux build and the tests of the
changed packages build in Docker, and their tests pass except as listed
in "runsc commands" in `darwin-build.md` (kvm subtests without `/dev/kvm`,
and two `TestStatefileOutputSymlinks` subtests that fail on `master` in
the same Docker setup). The Linux run found that checkpoint failed on 4K builds
because of a missing `_arm64_16k` stateify suffix; it is fixed.

Image sweep (2026-11-08, prototype `84b8fae50`): alpine, debian, python
(pip, numpy, pandas, HTTP load), node (npm, Express), golang, nginx, redis
and postgres pass; see `COMPATIBILITY-MACOS.md` on the prototype branch.
It found and fixed three platform bugs: an IPA registry self-deadlock
(`npm install` hung), a guest/host counter mismatch (vDSO clocks moved once
per second; the vtimer offset is now `mach_absolute_time()` minus the host
counter, rechecked each second for host sleep), and undocumented
`HV_EXIT_REASON_UNKNOWN` exits that killed tasks (now retried). Images with
non-root file owners need the rootfs tar annotation, because a non-root
`tar` on macOS cannot keep owners. The prototype branch also has
`SECURITY-MACOS.md`.

System call tests (2026-11-08, prototype `54ffc20cf`): 60 binaries of
`//test/syscalls/linux` run under `runsc` on hvf with the setup of
`//test/runner`; 2993 cases pass, 0 fail, 99 skip ("System call tests" in
`darwin-build.md`; scripts in `test/syscalls/macos`). EL0 reads of the ID
registers are now emulated as Linux does (`ed3b118b5`), and the default
`--root` is `$TMPDIR/runsc` (`54ffc20cf`). `tty` printing "not a tty" is
the same on Linux `runsc`, so it is not a darwin gap.

In-guest Sentry (2026-12-30): `in-guest-sentry-feasibility.md` answers
whether the port can run the Sentry in the VM as the KVM platform does.
Probe 11 (`inguest`, probe branch `a19cb7e72`) ran host process code at
guest EL1 and measured an in-guest system call at 22 ns (a VM exit is
683 ns). The KVM design cannot be copied: stage 2 does not follow the host
address space, `hv_vm_map` refuses memory that is not writable (text, the
shared cache, the commpage), and a vCPU belongs to one thread. Two designs
are possible (B: mirror the macOS Sentry; C: a Sentry that is always in the
guest, with a host service layer). The gain is measured for 12 workloads
(`tools/hvf-probe/exits/` on the probe branch, `9e1d8d686`): the estimated
saving is 8% to 15% for the Python workloads and the Go build, 16% to 30%
for Redis and Node.js, and 38% to 63% for file and SQLite workloads. The
Sentry makes 0.5 to 1.2 host system calls for each application system call
in the network workloads. Recommendation: reduce the cost in the current
design first (`py-http`: thread sleep and wake for `futex`, 3.8 µs per
entry); that is done, see below. Decision of 2026-12-30: the goal is a
Sentry inside the VM, as on KVM. Design C is the way. Probe 12 (`el1go`,
probe branch `e5adc6939`) runs a static `linux/arm64` Go program at guest
EL1 with the host as the system call layer: correct results, CPU speed as
on the host, 0.79 µs for a host service call, 26 system calls. Part 2
(`el1go/kernel`, `make run-el1go-kernel`): a Go program at EL1 makes page
tables for an application, runs it at EL0, and handles its system calls
with no exit: 65 ns for a round trip (930 ns in the current design), and
the application cannot read the memory of the Go program. Part 3
(`make run-el1go-signals`): Linux signals, faults and memory protection
for the program at EL1; Go preemption and `recover` from faults work.
Probe 13 (`el1linux.c`, `make run-el1linux`, `make run-el1linux-sentry`,
probe branch `macos-port/probe`): a Linux process layer with a 48-bit address
space and 4 KiB pages. The upstream linux/arm64 Sentry (`go` branch at
`b7ef2534a0ae`, checkout in `/Users/jing/workspace/gvisor-gobranch`, with
the skeleton platform of `el1linux/sentry-el1.patch`) starts on it, makes
its kernel and control server, and waits for the start command: 38
different system calls, 34 MiB. The patch now has a real platform,
`pkg/sentry/platform/el1` (`make run-el1-platform`): `Switch` enters the
application at EL0 with `ERET`, with no exit of the VM. Its tests pass
(registers, faults, isolation, address spaces, `MapFile` of a
`pgalloc.MemoryFile`, interrupts, garbage collection, 8 threads), and one
system call of the application costs about 150 ns (930 ns in the `hvf`
platform). Containers run in this design (`make run-el1linux-container`;
`el1linux/run.py` does the work of `runsc run`, `el1linux/mkerofs.py`
makes the root image): a Go program, `alpine:3.20`, `python:3.13-slim`
(20 of 20 runs, 0.4 s each with VM start, `os.getppid` about 250 ns) and
`redis:alpine` with `redis-benchmark` on loopback. The root file system is
an EROFS image with an overlay in memory; there is no gofer, no network
other than loopback, and the seccomp filter of the Sentry has no effect on
the host layer.

`runsc --platform=el1` (2026-12-30, prototype branch `26b46a8a67`): `runsc`
on macOS now runs containers with the Sentry inside the VM, end to end:
the darwin gofer (host files are guest memory through a window of
guest-physical addresses), the network proxy, a terminal, `exec` and the
lifecycle commands. The parts are `pkg/sentry/platform/el1`,
`//runsc/cmd/sentry:gvisor_sentry_el1` (a Linux binary, build with
`--config=el1`) and `//runsc/el1host:gvisor_el1_host` (probe 13 as one C
file; new work on it goes to the prototype branch, not to the probe). The
host layer confines itself with the Seatbelt profile of the `hvf` Sentry.
The eight images of `COMPATIBILITY-MACOS.md` pass, and the 60 system call
test binaries give 2992 passes and 1 failure (a test helper built for
16 KiB pages). In a few runs `el1` was faster than `hvf`: `pgbench` about
2 times (one `hvf` run), and the medians of `redis-benchmark` about 1.3
times. `hvf` is still the
default platform. One time the host layer stopped in a file write and
its process could not be removed, also not with `SIGKILL`. The cause is a
problem of macOS 26.6.2, with no relation to the VM: `pwrite` to a file
from a shared mapping of the same file does not return if one 16 KiB page
is in the source and in the range that the write changes (probe 14,
`tools/hvf-probe/filewrite-hang.c`; `samepage` mode leaves such a process).
An application could cause it in the `hvf` Sentry too. Fixed in the two
(prototype `2738765526`): host file I/O goes through a buffer
(`pkg/sentry/hostfd` on darwin, `regular_io` in `runsc/el1host`);
`test/syscalls/macos/selfwrite.py` is the test. Processes in the state `E`
or `U` from these tests stay in `ps` until the Mac starts again; they use
no memory.

`macos-port/hvf` (2026-12-31, tests below on `db869e1f86`): the port is one commit on a
`master` that is 1003 commits newer, and the Sentry in the VM is the only
design. Upstream changes that the port took in: the page size of arm64 is
a variable at run time (the `pagesize_16k` build setting is gone),
`pinring` is gone, the vDSO is a `cc_binary` (macOS hosts use a genrule,
`--//vdso:darwin_host`), and `netip` types in the network packages.
`gvisor_hvf_host` builds with the clang of Xcode through a genrule,
because the LLVM toolchain of upstream has no Hypervisor.framework.
Tests on that commit:

-   The 11 platform tests pass.
-   The image tests of `COMPATIBILITY-MACOS.md` pass (`debian`, `busybox`
    and `hello-world` were not run again).
-   60 system call test binaries, built from the branch: 3150 passes, 91
    skips, 1 failure of 3242 cases. The failure is
    `EpollTest.WatchOpenRandomDevice`: `kqueue` does not take the
    `/dev/random` of the host.
-   Lifecycle commands, a terminal, a bind mount that the application
    writes (also `mmap`, `fsync`, SQLite), a sandbox with three
    containers, `--network=none`, and 300 starts with no failure.

These tests found gaps in the host program, all fixed on the branch: a
control message was dropped when it fits only without its padding, and a
message with no data failed, so the Sentry got no files from the gofer and
`mmap` of a bind mount file gave `ENODEV`; no `fsync`; `shutdown` of a Unix
socket after the peer closed gave `ENOTCONN`, which stopped the sandbox on
`runsc exec` of a short program; an access to a page of a host file mapping
after the end of the file stopped the sandbox (now `SIGBUS` to the Sentry,
or to the application through a synchronous external abort).

Not done on `macos-port/hvf`: lint, the unit tests of upstream, a build for
`linux_amd64`, adversarial review. The merge of `runsc/cmd/gofer*.go`,
`runsc/container`, `runsc/sandbox` and `runsc/specutils` with upstream was
done by subagents and compiles and passes the tests above, but nobody read
it line by line. Known darwin gaps there: the gofer has no
`sync-chroot-fd` and no `bootpprof`; the sandbox start has no panic-log
file and no `--product-name`.

Open observation: in 2 of 29 runs, `apk add` printed `ca-certificates
trigger: script exited with error 127`, and the other steps passed. Both
were before the fix of the control messages (0 of 16 after it). The cause
is not known.

On this Mac, the tools for these tests are scratch files of the session
(`img.sh`, `pgtar.sh`, `lc.sh`, `bind.sh`, `multi.sh`, `soak.sh`,
`mem3.sh`, `fz/cycle.sh`, `ptyrun.py` in `/Users/jing/.claude/jobs/129181d6/tmp`; the install of the
build is `rt3/` there); they are not in a branch. The image root
directories are in `/Users/jing/.claude/jobs/a7157799/tmp/img`, and the
system call test root for the new base in
`/Users/jing/.claude/jobs/129181d6/tmp/sct4/rootfs`. `make` in the Docker
container moves the `bazel-*` links of the worktree to paths in the
container; run a `bazelisk build` on the Mac again before you copy from
`bazel-bin`. The disk of the Docker VM (59 GiB) was full on 2026-12-31;
the bazel cache volume of the `gvisor-prototype` worktree was removed.
Six processes in the state `E` or `U` from the tests of 2026-12-30 stay
until the Mac starts again.

Later on 2026-12-31 (`macos-port/hvf` at `5b32f65a0c`):

-   Fuzz test of the host program (`runsc/hvfhost/hvffuzz`, `run.py`): a
    Linux program in the place of the Sentry makes system calls with bad
    arguments, in a host build with the undefined behavior sanitizer
    (`//runsc/hvfhost:gvisor_hvf_host_ubsan`) and Guard Malloc. It found
    two errors, fixed: `fcntl(F_DUPFD)` with a negative minimum used an
    index before the table of file descriptors, and a memory file took a
    page index with no limit. About 900 more runs found no error. The
    address sanitizer of Apple clang 17 does not start on macOS 26.6 (it
    stops in its own start code, also for a program that only prints).
    The test is random and not deep, and finds no races. Read by eye and
    not fixed: `dup3` and other calls use the table of file descriptors
    with no lock; a host file descriptor can be closed while a second
    thread uses it.
-   The first access to a large area of new memory was very slow (3 GiB:
    5 minutes), because the platform gave no map unit and each fault
    mapped the whole area again. Fixed with a map unit of 2 MiB (1 s).
-   The host program gives memory back to macOS (step 4 of the earlier
    list). Facts that the work found: Hypervisor.framework keeps the
    memory of a page that is in the guest-physical address space, also
    after `madvise`; it also keeps it if the process puts a new mapping
    (`mmap(MAP_FIXED)`) in its place, and then the footprint of the
    process goes down but the memory is not free. `hv_vm_unmap` of a part
    of the one large RAM mapping works, and `MADV_FREE_REUSABLE` after it
    frees the memory: `sysctl vm.page_reusable_count` shows it, `vm_stat`
    does not. The footprint of the process counts a page two times when
    the guest and the host program used it. The Sentry frees some pages
    of a memory file in place while an application still maps them
    (`mm.Decommit` for a part of a huge page), so a freed page must keep
    its guest-physical address. Ranges under 1 MiB do not go back
    (pgbench was 6% slower with them).

Later on 2026-12-31 (`macos-port/hvf` at `146a2babce`): the host program
is Go.

-   `runsc/hvfhost` is a Go package (17 files, about 5900 lines) with the
    binary in `runsc/hvfhost/cmd`. `hvfhost.c` and the clang genrules are
    gone. `pkg/hvf` (from `macos-port/hvf-legacy`) has the calls of
    Hypervisor.framework with no cgo; `hvf_signed_binary` signs the
    binary. The target and the output path did not change
    (`//runsc/hvfhost:gvisor_hvf_host`).
-   Differences from the C program: each address from the Sentry, or from
    its page tables, is an index into one slice with all guest-physical
    memory; the table of file descriptors has a lock and each file a
    reference count, so the `dup3` and close races of the C program are
    gone; an epoll instance and an eventfd close their host files.
-   Design facts: each thread of the Sentry is a goroutine locked to a
    host thread with its vCPU. Waits (futex, sleep) use
    `os_sync_wait_on_address`, not Go channels. `SIGUSR1` still stops a
    host call that waits: the program removes `SA_RESTART` from the
    handler of the Go runtime. A fault of the host program in a page of a
    host file after the end of the file is a Go panic that becomes
    `EFAULT` (`debug.SetPanicOnFault`). The first step of `Main` finds
    the inherited file descriptors, and skips the kqueue of the Go
    runtime.
-   Tests on the Go program: the 11 platform tests pass; the images
    (alpine, python, node, golang, nginx, redis, postgres, a shell on a
    terminal), lifecycle, bind mounts, three containers in one sandbox,
    200 starts and the memory return test pass; the 60 system call test
    binaries give the same result as the C program (3242 cases: 3150
    pass, 91 skip, 1 fail). Fuzz: 660 runs with the race detector of Go,
    no error of the host program and no race report. `run.py` now looks
    for a panic of the host program and for race reports. The race build
    is made with the Go tool outside Bazel (see `hvffuzz/README.md`).
-   Speed against the C program (5 runs each, medians): start, CPU,
    fork+exec, file write and first touch of memory are equal within the
    noise; redis SET/GET and pgbench are about 5% to 7% slower. Cause:
    each exit of the vCPU costs about 60 ns more (840 ns against 760 ns
    for an empty system call of the Sentry), from the Go runtime at each
    call out of Go. One batch for "set result, run, read the system
    call" and direct calls for file descriptors that are not blocking
    took the redis difference from about 8% down. The CPU profiler of Go
    (SIGPROF) makes the guest spin at start; use `sample` on a build
    that is not stripped.
-   `runsc wait` after `kill` gives status 128, not 137, with the C and
    the Go program. Not examined.

Checks for the RFC (gvisor/gvisor#19116, filed by the user on 2026-12-31;
`macos-port/hvf` at `1ecc37e9d8`):

-   The README quick start passes from a new clone of the branch. The
    shell step now writes `/etc/resolv.conf` (`docker export` leaves it
    empty).
-   `tools/lint.sh --bazel=bazelisk` runs on the Mac with no Docker.
    goimports, buildifier, spelling and cpplint pass after fixes.
    clang-format does not run there (the script gets a Linux binary).
-   Linux builds: a cross build from the Mac cannot show them, because
    the build runs Linux programs (`PrecompileSeccomp`). In the Docker
    container, `make build TARGETS="//runsc:runsc
    //pkg/sentry/platform/..."` passes for arm64, and
    `make build BAZEL_OPTIONS=--config=x86_64 TARGETS=//runsc:runsc` for
    amd64. `make` then ends with an error of its own shell code after
    Bazel reports success. The unit tests and the Linux system call
    tests were not run.
-   `make -pn` in a worktree starts its Docker build container and makes
    its cache volume. Do not use it to read Makefile variables.

Next steps (code on `macos-port/hvf`). Keep this table current: change
the status when a step starts or ends, and add the date when it is done.

Status: `todo`, `doing`, `done`, `blocked` (give the cause), `user` (only
the user can do it). Last update: 2027-01-01. Done: 1, 2, 3, 4. Open: 5, 7,
9, 11. Blocked: 6, 8. For the user: 10.

| # | Step | Why | Needs | Status |
|---|---|---|---|---|
| 1 | Linux unit tests (`make unit-tests`) and the Linux system call tests on `systrap` | The RFC says that Linux behavior does not change. | Nothing more | done 2027-01-01: unit tests (see below), and the `systrap` system call tests on `jing@dev` (amd64): 1861 of 1861 targets pass on the branch (`dcbbd52308`) and on the base. Not run: system call tests on arm64, and on the KVM platform. |
| 2 | Security review of `runsc/hvfhost` and `pkg/hvf`, the `_unsafe.go` files first | Layer 3 of the security model was "not reviewed". | Nothing | done 2027-01-01, by three AI reviewers (see below). A review by a security engineer is not done. |
| 3 | Limit the XNU system calls of the host program | Layer 4: all of XNU was available to the host program. | Step 2 | done 2027-01-01: allow-list in `runsc/hvfhost/calls_darwin_arm64.go`. Not done: limits on arguments. |
| 4 | Run all system call test binaries on `hvf`, and repair `EpollTest.WatchOpenRandomDevice` | Compatibility data for the RFC | Nothing | done 2027-01-01 (`cc29c77328`): all 266 binaries, 15575 cases, 15221 pass, 346 skip, 8 fail. `epoll` and tagged pointers (TBI0) repaired. Not repaired: memory use is zero (3 cases, see step 5); `affinity_test` (5 cases, the order of the cases with 4 CPUs). Not run: 5 binaries that need files of the host, and the other variants of each test. |
| 5 | Resource limits: a memory limit for one sandbox, and give back ranges under 1 MiB after a time. Also memory use numbers: `fstat` of a memory file gives 0 blocks, so `AnonPages` and `memory.current` are zero; the host program does not know when a page that `fallocate` freed is in use again | Layer 7 is "weaker": there are no limits. | Nothing | todo |
| 6 | Benchmark against KVM on Linux arm64 | The RFC compares the design with KVM and has no KVM numbers. | A Linux arm64 machine with KVM | blocked: no machine (`jing@dev` is amd64) |
| 7 | `clang-format` lint, and a line-by-line review of the merged `runsc` files | `make lint-cc` must pass for PRs. It does not run on the Mac. | Docker, on the Mac or on `jing@dev` | todo |
| 8 | Split the branch into PRs with adversarial review: the per-OS splits that do not change Linux behavior first | Plan to merge in the RFC | The user's word (steps 1 and 2 are done) | blocked: the user wants PRs later |
| 9 | A darwin containerd shim | Docker and containerd cannot call this `runsc`. | A decision that it is wanted | todo |
| 10 | Report the macOS file write problem to Apple (reproducer: `tools/hvf-probe/filewrite-hang.c` on `macos-port/probe`) | The process cannot end until the Mac starts again. | An Apple account | user |
| 11 | Examine `runsc wait` after `kill`: status 128, not 137, when `wait` starts after `kill` | Possible lifecycle defect | Nothing | todo |

Done: the user started the Mac again on 2027-01-01, and the six stuck
processes are gone.

Results of 2027-01-01 (`macos-port/hvf` at `dcbbd52308`):

-   Unit tests (`make unit-tests`), branch against its merge base with
    master (`5b39b1a8d9`). Linux amd64 on `jing@dev`: branch 387 of 397
    targets pass, base 383 of 393; the same 10 targets fail on the two.
    Linux arm64 in Docker on the Mac: branch 388 of 396 pass; the 8
    targets that fail also fail on the base, with the same test names.
    The branch has 4 more targets, and they pass.
-   Linux system call tests (`make syscall-tests
    OPTIONS="--test_tag_filters=runsc_systrap"`) on `jing@dev`: 1861 of
    1861 targets pass on the branch and on the base. The run needs
    `kernel.apparmor_restrict_unprivileged_userns=0` there (`sudo`, and
    the user must type it in a terminal); with 1, each test stops at
    "cannot create gofer process: ... operation not permitted". The
    value is 1 again now. The test checkouts, logs, build containers and
    Bazel caches on `jing@dev` are removed.
-   Security review by three AI reviewers (memory and `unsafe` code;
    system calls and file descriptors; threads, start and Seatbelt). No
    memory error found. Repaired in `dcbbd52308` and `bd1eb7e4fe`: the
    profile is applied before the first vCPU runs and a failure stops
    the program; allow-list of 66 system calls, 12 Mach traps and 1 MIG
    routine; `HVF_FDS`; `isRegular` with an unknown type; the private
    file `mmap` copy; PSTATE mask; thread IDs; limits on areas and I/O
    vectors; `MSG_PEEK`; `catchFault`; the egress filter and the
    environment of the network proxy.
-   Findings that are not repaired:
    -   The guest can make the host program stop or wait: `guestFlush`
        runs guest code with `mmMu`; a page table walk over a large
        range; the futex wait loop; a stale `nonblock` flag after
        `SCM_RIGHTS` makes a raw call that waits.
    -   Memory of the host program that the guest controls: the page
        list of a memory file (16 MiB for each file), and pages of a
        memory file are not given back at close. Part of step 5.
    -   An `fcntl` command that is not known returns 0.
    -   `lseek` gives `whence` to the host with no translation
        (`SEEK_DATA` and `SEEK_HOLE` have other numbers on macOS).
    -   No limit on host file descriptors (`setrlimit`).
-   Findings that are not correct or are the design: "the proxy can
    connect to the LAN address of the Mac" (tested: Seatbelt denies it);
    terminal `ioctl` calls on the terminal that the user gives to the
    container (the same on Linux).
-   How the list of calls was made: the profile with
    `(allow (with report) syscall-unix)` and the same for `syscall-mach`
    and `syscall-mig`, the full test set, then
    `/usr/bin/log show --predicate 'sender == "Sandbox" AND eventMessage
    CONTAINS "gvisor_hvf_host"'`. No `sudo`. A call that is not in the
    list gives "deny(1) syscall-unix N" in the same log. XNU asks
    Seatbelt only about some system calls; `ioctl`, `close`, `openat`,
    `kill` and others cannot be in a filter.
-   The Mac sleeps with the lid closed (awake for 45 s each 16 minutes),
    also on AC power, and tests in the background stop. This made two
    false failures (`ppoll_test`, `vfork_test`). Start long test runs
    with `caffeinate -is`, and read `pmset -g log` if a run is slow.
-   `hvffuzz/run.py` has no `sandbox-exec` now. `hvf_test` of the
    platform runs as `gvisor_hvf_host hvf_test -test.v`.

Lazy FP state is not necessary: the EL1 stub saves and restores the FP
state in the state page.

## Phase 0 probe plan (done)

A C probe (not Go, so the numbers are free of cgo and scheduler noise), ad-hoc
signed with the `com.apple.security.hypervisor` entitlement, measuring on the
MacBook:

1. `hv_vcpu_run` round-trip latency with clean and dirty FP state. Also run the same probe under KVM on an arm64 Linux box so the comparison is user-space exit against user-space exit.
2. `hv_vm_get_max_vcpu_count`; `hv_vcpu_create`/`destroy` cost; what happens to a vCPU whose owning thread exits without `hv_vcpu_destroy`.
3. `hv_vcpus_exit` semantics: is a cancel issued before `hv_vcpu_run` sticky; is PC/FP state preserved on `HV_EXIT_REASON_CANCELED`.
4. A blocked pending signal (SIGURG) on the vCPU thread does not make `hv_vcpu_run` fail.
5. `hv_vm_map` of read-only and read-write `MAP_SHARED` file-backed ranges and of anonymous ranges.
6. `F_PUNCHHOLE` and `MADV_FREE_REUSABLE` on stage-2-mapped pages, and the cost of `hv_vm_unmap` → release → refault-remap.
7. Cost of bouncing a set of vCPUs and executing a TLBI on re-entry.
8. Latency of a spin-then-futex (`os_sync_wait_on_address`) hand-off between two threads.
9. Cost of a `CPACR_EL1.FPEN` trap taken as a host exit.
10. Sanity checks: `TCR_EL1.TG0=4K` and `=16K` from a cold vCPU; `hv_vm_config_get_max_ipa_size`.

The probes are in `tools/hvf-probe/` on the `macos-port/probe` branch. Its
`Makefile` builds, signs (`codesign -s - --entitlements hvf.entitlements`) and
runs each probe. The results are in `phase0-results.md`.

## Prompt to paste into Claude Code on the MacBook

Start Claude Code inside the gVisor fork checkout and paste:

```
I am continuing the gVisor-on-macOS work. Read RESUME.md first, then
feasibility-report.md, both in g3doc/proposals/macos-port/ on the
macos-port/research branch. The design decisions in RESUME.md are settled; do
not re-open them without new measurements.

1. Use a git worktree for each branch: macos-port/prototype for code,
   macos-port/research for docs, macos-port/probe for probes. Never edit on
   master.
2. The next steps are in the Status section of RESUME.md.
3. Commit each working step on its branch and push to the milantracy remote.
   Keep RESUME.md and darwin-build.md on macos-port/research current.
Ask me before anything that needs sudo or a developer account.
```

## Things to know on the Mac

- No paid developer account is needed. `codesign -s - --entitlements <plist>` is enough for Hypervisor.framework.
- GitHub-hosted macOS runners cannot run HVF (they are VMs). Phase 0 numbers come from this MacBook.
- The gVisor tree does not build with plain `go build` (Bazel generates code). For the probe this does not matter; for later Go work use the `go` branch or a Bazel darwin build.
- The maci0/gvisor fork (https://github.com/maci0/gvisor, branch `master`, docs in `README-MACOS.md`, `docs/SYSCALL-SPEEDUP.md`, `pkg/sentry/platform/hvf/`) is a map and test oracle, not a merge base. It is 2,400+ commits behind upstream and its vCPU lifecycle panics at the cap.
