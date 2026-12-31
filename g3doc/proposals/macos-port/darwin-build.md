# Building gVisor on macOS (darwin/arm64)

Status: busybox runs on the `hvf` platform (Phase 1 exit criterion, 2026-11-07).
Apple M2 Max, macOS 26.6.2, Go 1.27.3. The code is on the
`macos-port/prototype` branch; the commands below run in a checkout of it.

## Host setup

Install these once before building gVisor on a Mac:

1.  Xcode Command Line Tools, for `clang`:

    ```
    xcode-select --install
    ```

2.  `lld` (the LLVM ELF linker) and `bazelisk`, from Homebrew:

    ```
    brew install lld bazelisk
    ```

3.  Optional, to run `//vdso:vdso_test`: Homebrew LLVM, for `llvm-readelf`.
    The test calls `readelf`, so put a link named `readelf` on `PATH`:

    ```
    brew install llvm
    ln -s "$(brew --prefix llvm)/bin/llvm-readelf" "$(brew --prefix)/bin/readelf"
    ```

No sudo and no Docker are needed. Bazel downloads the Go SDK and a Linux
header sysroot itself. Build with `bazelisk build //<target>` from the
repository root; `.bazelrc` applies the `macos` config automatically.


Native Bazel works on the Mac. No Docker and no `make` wrapper are needed.

-   Bazel 9.3.1 (from `.bazelversion`) through bazelisk. bazelisk was
    installed with `GOBIN=<dir> go install
    github.com/bazelbuild/bazelisk@v1.26.0`; nothing system-wide.
-   The host platform is `darwin_arm64`; Bazel downloads the darwin Go SDK.
    `//pkg/abi/linux` builds from a cold cache in 2 min 47 s.
-   `.bazelrc` sets `--//tools/bazeldefs:page_size=16k` on macOS hosts
    (`build:macos`), so `hostarch`, `ring0` and `pagetables` use 16K pages.
    See [16K pages](#16k-pages). A Linux cross-build from the Mac must set
    `--//tools/bazeldefs:page_size=4k` for a 4K Linux host.

## First pass over the demo path

Command (2026-11-06):

```
bazelisk build --keep_going //pkg/ring0/pagetables //pkg/sentry/pgalloc \
  //pkg/sentry/kernel //pkg/sentry/loader //pkg/sentry/fsimpl/erofs \
  //pkg/sentry/fsimpl/host //pkg/sentry/fsimpl/tmpfs //pkg/sentry/fsimpl/dev \
  //pkg/sentry/platform //pkg/sentry/vfs //pkg/sentry/mm \
  //pkg/sentry/syscalls/linux
```

Result: 1 of 12 targets built (`//pkg/ring0/pagetables`). These are the
first-level failures only; packages that depend on them were not compiled.

| Target | First error | Cause |
|---|---|---|
| `//vdso` | `/usr/bin/aarch64-linux-gnu-gcc: No such file` (and the x86_64 one) | Needs a Linux-targeting C toolchain. Fixed; see [vDSO](#vdso). |
| `//pkg/fdchannel` | `unix.SOCK_CLOEXEC` undefined | No `SOCK_CLOEXEC` on darwin. |
| `//pkg/sentry/usage` | `memutil.CreateMemFD` undefined | No `memfd_create`. |
| `//pkg/fd` | `unix.O_LARGEFILE` undefined | Linux-only flag. |
| `//pkg/p9` | `Stat_t.Atim`, `Rdev` type | darwin `Stat_t` layout. |
| `//pkg/pinring` | `SYS_IO_URING_*` undefined | io_uring. |
| `//pkg/seccomp` | `SYS_PRCTL`, `ENOTUNIQ` undefined | No seccomp on darwin. |
| `//pkg/fsutil` | `unix.Getdents`, `SYS_UTIMENSAT`, `SYS_RENAMEAT2`, `Dirent.Off` | Linux syscalls and dirent layout. |
| `//pkg/eventfd` | `SYS_EVENTFD2` undefined | No eventfd. |
| `//pkg/sentry/hostfd` | `SYS_PREAD64`, `SYS_PREADV2`, `MaxReadWriteIov` | Linux syscall numbers. |
| `//pkg/aio` | `SYS_PREAD64`, `SYS_PREADV2` | Linux syscall numbers. |
| `//pkg/flipcall` | `futexSetPeerActive` undefined | futex. |

### Why the demo path needs them

Every failing package is reached from `//pkg/sentry/kernel`
(`bazelisk cquery "somepath(//pkg/sentry/kernel, <target>)"`), so each needs
darwin support or a dependency cut:

| Package | Path from `//pkg/sentry/kernel` |
|---|---|
| `seccomp`, `pinring` | `sentry/platform` |
| `aio` | `sentry/state/stateio` |
| `p9`, `fdchannel`, `flipcall` | `devutil` → `lisafs` |
| `eventfd` | `sentry/time` → `metric` → `eventchannel` → `unet` |
| `fd`, `sentry/usage` | direct |
| `fsutil`, `sentry/hostfd` | `sentry/fsimpl/tmpfs` |
| `//vdso` | `sentry/loader` → `loader/vdsodata` |

## Progress

Each package is checked with a native darwin build and test, and with a
linux/arm64 cross-build whose tests run in a `debian:trixie` container.

| Package | darwin build | darwin tests | linux/arm64 tests | Change |
|---|---|---|---|---|
| `//vdso` | ok | `check_vdso.py` ok | unchanged | clang, lld, `@linux_sysroot` |
| `//pkg/fd` | ok | pass | pass | `O_LARGEFILE` per OS |
| `//pkg/fdchannel` | ok | pass | pass | `SOCK_DGRAM` and one iovec on darwin |
| `//pkg/sentry/hostfd` | ok | pass | pass | libSystem read/write wrappers on darwin |
| `//pkg/aio` | ok | pass | pass | libSystem wrappers; no `LinuxQueue` on darwin |
| `//pkg/p9` | ok | pass | pass | `abi/linux` fallocate constants |
| `//pkg/seccomp` | ok | Linux-only test | pass | Filter install returns `ENOSYS` on darwin |
| `//pkg/pinring` | ok | Linux-only test | pass | io_uring calls return `ENOSYS` on darwin |
| `//pkg/eventfd` | ok | pass | pass | Non-blocking pipe on darwin; `Read` returns the sum |
| `//pkg/unet` | ok | pass (4 skipped) | pass | Per-OS socket creation, `poll`, `SO_NOSIGPIPE`; no `SOCK_SEQPACKET` on darwin |
| `//pkg/fsutil` | ok | no tests | builds | darwin directory listing; gofer-only wrappers stay Linux-only |
| `//pkg/memutil` | ok | no tests | builds | `CreateMemFD` is an unlinked APFS temp file on darwin |
| `//pkg/flipcall` | ok | pass | pass | `os_sync_wait_on_address` and `os_sync_wake_by_address_*` (shared) on darwin; no file seals |
| `//pkg/sentry/usage` | ok | no tests | builds | Fixed by `memutil` |
| `//pkg/sighandling` | ok | no tests | builds | libSystem `sigaction` through a cgo-free trampoline |
| `//pkg/safecopy` | ok | pass | pass | darwin arm64 signal handler |
| `//pkg/sentry/hostmm` | ok | no tests | builds | `membarrier` returns `ENOSYS` on darwin |
| `//pkg/sentry/state/stateio` | ok | pass | builds | No `O_DIRECT` on darwin |
| `//pkg/fdnotifier` | ok | pass | builds | kqueue with `EV_CLEAR` on darwin |
| `//pkg/errors/linuxerr`, `//pkg/syserr` | ok | pass | pass | Host errno to Linux errno table on darwin; see below |
| `//pkg/sentry/socket/unix/transport` | ok | pass | pass | Family from `getsockname`; `SO_NOSIGPIPE`; no `SO_PASSCRED` |
| `//pkg/lisafs` | ok | pass | pass | Linux ABI values on the wire; kqueue hangup watchdog on darwin |
| `//tools/bazeldefs:tags.bzl` | | | | `_darwin` file suffix; see below |
| `//pkg/sentry/pgalloc` | ok | pass | pass | `F_PUNCHHOLE` decommit; commit writes zeros; no huge page hints or `MADV_POPULATE_WRITE` |
| `//pkg/sentry/fsimpl/eventfd` | ok | pass (1 skipped) | builds | No host eventfd on darwin |
| `//pkg/sentry/platform` | ok | no tests | builds | `vm.mmap_min_addr` read only on Linux; 65536 on darwin |
| `//pkg/sentry/contexttest` | ok | | not checked | ptrace platform only on Linux; nil platform on darwin |
| `//pkg/sentry/fsutil` | ok | pass | pass | No `MAP_FIXED_NOREPLACE`; the address is a hint |
| `//pkg/sentry/socket`, `socket/netstack`, `socket/unix`, `fsimpl/gofer` | ok | pass | pass | Linux ABI constants for guest values; see below |
| `//pkg/sentry/fsimpl/host` | ok | pass (new test) | pass | Per-OS stat, readiness, status flags, timestamps; termios translated to the darwin layout |
| `//pkg/sentry/kernel`, `//pkg/sentry/syscalls/linux` | ok | not run | builds | Host errnos and status flags converted to Linux values |
| `//pkg/hvf` (new) | ok | pass | builds (no files) | cgo-free Hypervisor.framework binding; see below |

### Second pass over the demo path (2026-11-06)

With the packages above fixed, the same 12 targets still build 1 of 12. The
next failures:

| Package | First errors |
|---|---|
| `//pkg/sentry/hostmm` | `SYS_MEMBARRIER` |
| `//pkg/sentry/socket/unix/transport` | `pkg/fdnotifier` has no darwin files (epoll); `SO_DOMAIN`, `SO_PASSCRED` |
| `//pkg/lisafs` | `STATX_*`, `POLLRDHUP`, `Ppoll`, `EREMOTEIO` |
| `//pkg/sentry/state/stateio` | `O_DIRECT` |

### darwin host behavior found on the way

These differ from Linux and matter beyond the build:

-   **`PROT_NONE` access raises SIGBUS**, with the same `si_code` (1) as an
    access past the end of a mapped file, so `safecopy` returns `BusError`
    where Linux gives `SegvError`. An access to unmapped memory raises
    SIGSEGV.
-   **Signals sent by a process have positive `si_code`** (`SI_USER` is
    `0x10001`). A signal handler that checks "from the kernel" must use
    `0 < si_code < 0x10000`.
-   **`SCM_RIGHTS` truncation leaks descriptors.** If the passed descriptors do
    not fit in the receiver's control buffer, XNU still installs all of them
    in the receiver, sets `MSG_CTRUNC` and leaves `cmsg_len` at the full
    length. Linux closes the ones that do not fit. A darwin gofer protocol
    must always receive with room for every descriptor the peer can send.
-   **No `AF_UNIX` `SOCK_SEQPACKET`**, no `SOCK_CLOEXEC`, no `MSG_NOSIGNAL`.
-   **`sendmsg` and `recvmsg` need at least one iovec** (`EMSGSIZE`
    otherwise), and `recvmsg` returns 0 at once if the iovecs have no space.
-   **`sun_path` is 104 bytes** (108 on Linux).
-   **errno values differ.** Only the classic errnos up to `ERANGE` (34)
    have the Linux value; for example `EAGAIN` is 35, which is `EDEADLK` on
    Linux. The rule in the port: `unix.Errno` holds host values,
    `errno.Errno` and `*errors.Error` hold Linux values, and
    `linuxerr.HostToLinux` and `linuxerr.LinuxToHost` convert between them.
    On Linux both are the identity. A darwin errno with no Linux equivalent
    (such as `EAUTH`) becomes `EIO`. `kernel.ExtractErrno` converts host
    errnos before it returns them to the application.
-   **Open and `*at` flags differ.** `O_TRUNC` is `0x400` (Linux `0x200`)
    and `AT_REMOVEDIR` is `0x80` (Linux `0x200`). lisafs carries Linux
    values; a darwin gofer must convert them before it calls the host.
-   **`poll` with only `POLLHUP` does not report a shutdown while the socket
    has unread data.** With no unread data it does, for a local or peer
    shutdown, and pending data does not wake it. A kqueue `EVFILT_READ`
    filter with `EV_CLEAR` and `NOTE_LOWAT` above the buffer size reports
    `EV_EOF` in all cases.
-   **Linux ABI values must not come from `unix.*`.** On a Linux host,
    `unix.AF_INET6`, `unix.SizeofCmsghdr` and `unix.SYS_SETSOCKOPT` equal
    the guest values, so the Sentry used them for application values. On
    darwin they differ (`AF_INET6` is 30, Linux 10; `cmsghdr` is 12 bytes,
    Linux 16). Use `linux.*` for anything the application sees. The compiler
    finds only the constants that darwin does not define; a search for
    `unix.` in code that handles application values finds the rest.
-   **APFS `SEEK_DATA` does not see pages that are dirtied through a
    mapping** until they are written back (`msync`; `fsync` is not enough),
    and it reports data in 16 KiB units. pgalloc already does not trust
    `SEEK_DATA` on an unknown filesystem, so save scans every committed
    page. Files are sparse after `ftruncate` (1 GiB truncate: 0 bytes
    allocated).
-   **No file seals.** The flipcall packet window cannot get
    `F_SEAL_SHRINK`, so a peer that truncates it causes SIGBUS in the other
    party.
-   **`ID_AA64MMFR0_EL1` is not readable from EL0.** Linux emulates the
    `mrs`; macOS raises SIGILL. `pagetables` read it in `init`, so every
    binary that imported it crashed at startup. On darwin, `pagetables` uses
    8-bit ASIDs, which all implementations support.

### Build rules

`tools/bazeldefs/tags.bzl` lists the file suffixes that split a package into
sets for `go_marshal` and `go_stateify`. Without `_darwin` in the list, a
`foo_darwin.go` file was in the default set, its `//go:build darwin`
constraint went to the generated file, and the package lost its generated
methods on Linux. nogo found this, because it type-checks each package for
linux/amd64 and linux/arm64 too. Run the `_nogo` targets on darwin after each
change.

### Building Linux targets on a Mac host

The seccomp precompile rule (`pkg/seccomp/precompiledseccomp`) builds its
generator for the target and runs it during the build. For a Linux target
on a Mac host it needs a QEMU user-mode toolchain, which exists only for
Linux hosts, so it fails with exit 126. This affects every target that
reaches `platform/ptrace`, `systrap` or `kvm` for Linux, including the
linux/amd64 and linux/arm64 nogo analyses of those packages and Linux tests
that use `contexttest`. Check these on a Linux host, or with `make test`.

`make build` and `make test` run Bazel in a Linux container of Docker
Desktop (linux/arm64), and work on the Mac without root. The first run
builds the LLVM toolchain and takes about 30 minutes. After the build,
`make build` fails in a shell step that copies the outputs ("query: unbound
variable"); the line before it, "Build completed successfully", is the
result.

### Third pass over the demo path (2026-11-07)

| Package | First errors |
|---|---|
| `//pkg/sentry/pgalloc` | `unix.Fallocate`, `FALLOC_FL_PUNCH_HOLE`, `MADV_HUGEPAGE`, `MADV_NOHUGEPAGE`, `MADV_POPULATE_WRITE` |
| `//pkg/sentry/fsimpl/eventfd` | `unix.Eventfd` |

Both are done. Later passes found `sentry/fsutil`, `sentry/socket` and
`socket/unix` (done), then:

| Package | First errors |
|---|---|
| `//pkg/sentry/fsimpl/host` | `statx`, epoll, `Stat_t` layout, host terminal `ioctl`s |

`fsimpl/host` is done (`fstat` in place of `statx`, kqueue readiness, host
status flags converted to Linux flags, `futimens`; host TTYs returned
`ENOTTY` at first, see "Terminals" below). After it, **all 12 demo-path targets build on darwin**
(2026-11-07), including `kernel`, `mm` and `syscalls/linux`. Nothing runs
yet: there is no darwin platform.

A search of the demo-path Sentry packages for `unix.*` constants that can
be application values found one more (`fdsToHostFiles` masked host status
flags with `linux.O_NONBLOCK`), now fixed. The other uses are host calls.

## `pkg/hvf`

`pkg/hvf` calls Hypervisor.framework without cgo. Each function has a
`cgo_import_dynamic` from the framework and an arm64 trampoline, as for
libSystem. `hv_vcpu_run` goes through `syscall.syscall` so that the scheduler
can give the P to another thread; the other calls use `syscall.rawSyscall`.
`hv_vcpu_set_simd_fp_reg` takes its value in Q0, so a shim loads Q0 from a
pointer and then jumps to it. The package has code only on darwin/arm64.

The test copies its own binary, signs the copy ad hoc with the
`com.apple.security.hypervisor` entitlement (`codesign -s -`; no developer
account), and runs the copy. If signing fails, the tests skip. The tests
run guest code at EL1h with the MMU off: an `hvc #1` exit with the expected
X0, register and Q-register round trips, and `hv_vcpus_exit` from another
thread (`ExitCanceled`).

`BenchmarkHVCRoundTrip` (5 runs, 2026-11-07): 713 to 730 ns per HVC exit and
re-entry, against about 680 ns for the C probe 1 (`phase0-results.md`).

## 16K pages

The `pagesize_16k` build tag (`--//tools/bazeldefs:page_size=16k`) selects:

-   `hostarch`: `PageShift` 14, `HugePageShift` 25 (32 MiB).
-   `pagetables`: four levels for a 48-bit VA. The top level has two entries
    (bit 47); the other levels have 2048 entries (11 bits). The 16K granule
    has no level 1 block descriptors without FEAT_LPA2, so the walker makes
    PMD blocks (32 MiB) and pages only (`pudSect`). The 4K walker is shared.
-   `ring0`: initial page table offsets in 16K steps.

The vDSO reads its parameters 4 KiB below its base (`_params` in
`vdso/vdso_*.lds`), and the parameter page (one `PageSize` page) is mapped
just below the vDSO. So `kernel.NewVDSOParamPage` writes the parameters in
the last 4 KiB of the page. With 4K pages this is the whole page, so
nothing changes on Linux. The 64K variant had the same problem.

Results, 2026-11-07:

| Target | 16k on darwin | 4k on darwin | linux/arm64 (4k) |
|---|---|---|---|
| `pagetables` | pass | pass | pass |
| `hostarch` | pass | pass | pass |
| `pgalloc`, `tmpfs`, `fsutil`, `memmap`, `fsimpl/host`, `hvf` | pass | | |
| 12 demo-path targets | build | build | |

`pagetables` tests that hard-coded 4K offsets now use `pteSize`.
`Test1GAnd4K` expects 32 MiB blocks when `pudSect` is false. `mm_test` does
not build on darwin at any page size (it uses memfd seals). `systrap` still
has 4K and 64K variants only; it is not built on darwin.

`_arm64_16k` must be in the `archs` suffixes of `tools/bazeldefs/tags.bzl`,
as `_arm64_4k` and `_arm64_64k` are. Without it, stateify puts
`hostarch_arm64_16k.go` in the generic group of `hostarch`, and the
generated state code of `AddrRange` gets its `pagesize_16k` constraint. Then
a 4K build has no state code for `AddrRange`, and every checkpoint fails
(`struct hostarch.AddrRange does not implement SaverLoader`). The Linux
`container_test` run of 2026-11-07 found this.

## IPA registry

`//pkg/sentry/platform/hvf/ipa` maps host ranges to IPA on demand
(decision (B), `memory-mapping-options.md`). It is pure Go behind a `Mapper`
interface, so its tests use a fake stage 2 that, like HVF, rejects a map over
a mapped IPA, and run on both OSes.

-   `Translate(addr, length, flags, fn)` gives the IPA of each part of a host
    range. It registers and maps parts that are not registered yet
    (requirement 4: only ranges that the caller has mapped), and adds
    permissions with `Protect`.
-   IPA is bump-allocated and never reused, so a stale guest stage-1 entry
    cannot reach new memory (requirement 1). A region of at least 32 MiB gets
    an IPA equal to its host address modulo 32 MiB, for PMD blocks.
-   The owners of host mappings call `memutil.WillUnmap` before `munmap`
    (`pgalloc` chunks, `fsutil` cached and precise mappings, the EROFS
    image) and `memutil.WillReplace` before `mmap(MAP_FIXED)` over a
    mapping (`fsutil` read-to-write upgrades and `RegenerateMappings`).
    The registry is the `memutil.MappingObserver`. `WillUnmap` removes the
    stage-2 mapping and forgets the range. `WillReplace` removes the stage-2
    mapping and keeps the IPA; `Translate` or `Refault` (on a stage-2 fault,
    requirement 5) maps the new host pages at the same IPA.
-   On darwin the EROFS image is mapped `MAP_PRIVATE` (requirement 6).

EROFS needs a block size of at least `hostarch.PageSize`, so with 16K pages
an image must be made with `mkfs.erofs -b 16384`. The `erofs` test that
hard-coded 4 KiB blocks now uses `hostarch.PageSize`.

Not done yet: the guest-memory `pagetables.Allocator` (requirement 9) and
`hv_vm_unmap` before `F_PUNCHHOLE` decommit of mapped `pgalloc` ranges.
Both are part of the platform step.

## `hvf` platform

`//pkg/sentry/platform/hvf` (darwin/arm64, 16K pages only).

-   **Guest EL1 stub.** One page, mapped at `0xfffffffffe000000` through
    TTBR1. Vector slot n is `hvc #(0x100+n)`, so an EL0 exception exits to
    the host with the application registers still in the vCPU. The host
    reads `ESR_EL1`, `ELR_EL1`, `FAR_EL1` and `SPSR_EL1`, and resumes by
    setting PC and CPSR to EL0 directly. A flush stub at offset `0x800`
    (`tlbi vmalle1is; ic ialluis; dsb ish; isb; eret`) is the entry point
    when the address space changed since the vCPU last ran it.
-   **vCPU pool.** One locked thread per host CPU, each with its own vCPU.
    `Context.Switch` sends the switch to the pool over a channel. A
    `CANCELED` exit at EL1 (in a vector before its HVC, or in the flush
    stub) is handled from the EL1 state.
-   **Interrupts.** `interrupt.Forwarder`; the receiver calls
    `hv_vcpus_exit` on the vCPU that runs the context. The cancel is
    sticky, so a kick before `hv_vcpu_run` is not lost.
-   **Page tables.** `pagetables` with an `Allocator` that allocates from
    4 MiB anonymous chunks that the registry maps (requirement 9). Each
    address space shares the TTBR1 half. All address spaces use ASID 0.
-   **TLB.** Each change (`MapFile`, `Unmap`) bumps the generation of the
    address space, then stops each vCPU that is in the guest with that
    address space and waits for its run to return. A vCPU enters through
    the flush stub if the address space or its generation changed.
-   **Faults.** A stage-1 fault goes to the stub, then the Sentry gets
    `SIGSEGV` with the access type from `ESR_EL1`. A stage-2 fault exit
    goes to `ipa.Registry.Refault`; if that does not handle it, the
    application gets `SIGBUS`.
-   **System registers.** `SCTLR_EL1` lets EL0 use `DC ZVA`, `CTR_EL0`,
    cache maintenance, WFI and WFE. `TCR_EL1` is 48-bit VA, 16K granules,
    40-bit IPA, TBI0. `CNTKCTL_EL1` lets EL0 read the virtual counter.

`//pkg/hvf/hvftest` runs a test binary in an ad-hoc signed copy with the
hypervisor entitlement; `pkg/hvf` and the platform tests use it.

Checkpoint 2 (2026-11-07): `TestProgram` runs hand-written EL0 code through
`Context.Switch`: a system call, FP and TLS state, a store fault with the
write access type, the store after `MapFile`, an interrupt of a guest loop,
and a fault after `Unmap` (so the TLB was invalidated). 50 runs pass.
`BenchmarkSyscall`: 13.7 µs per system call through `Switch`, against
0.72 µs for an HVC round trip. The difference is the channel hand-off and
about 140 register calls per round trip (no lazy FP state yet).

Known gap: EL0 reads of ID registers get `SIGILL` (no emulation yet). The
gVisor KVM platform does not emulate them either, and `AT_HWCAP` does not
set `HWCAP_CPUID`.

Page tables (2026-11-07): each address space has its own allocator over a
shared pool of page-table pages. A page that `Unmap` frees goes back to the
pool only after the address space has bumped its generation and kicked the
vCPUs that run it, and `Release` returns all pages, including the root.
`TestPageTablePages` checks that 50 address spaces do not leak pages.

### System call cost

`BenchmarkSyscall` runs one system call through `Switch`: a hand-off to a
vCPU thread, the state load, `hv_vcpu_run` to the `SVC` and its `HVC` exit,
the state save, and a hand-off back. Apple M2 Max, 2026-11-07:

| Change | Per system call |
|---|---|
| Go channel hand-off, one call out of Go per register (about 140) | 13.6 µs |
| Spin-then-wait hand-off with vCPU affinity (`os_sync_wait_on_address`) | 6.2-9 µs |
| Idle vCPU threads block correctly, with the P released | 3.24 µs |
| Register state in two `hvf.Batch` calls instead of about 140 calls | 2.39 µs |
| The EL1 stub saves and restores the state in a state page (2026-12-30) | 1.4 µs |
| Each thread that calls `Switch` has its own vCPU: no hand-off (2026-12-30) | 0.95 µs |

Of the 2.39 µs, `hv_vcpu_run` is about 0.8 µs and the two hand-offs are
about 0.45 µs. Each call from Go into libSystem costs 13-18 ns of runtime
overhead, more than the register access itself, so `hvf.Batch` makes a list
of register calls in one assembly loop (67 registers: 607 ns, against
about 950 ns with single calls). In the 6.2-9 µs row, a wrong argument
count made each idle vCPU thread spin on a failing
`os_sync_wait_on_address`. A raw (P-keeping) wait is also wrong: 12 blocked
vCPU threads hold all Ps, and the process deadlocks.

### State page

Commit `d56c749ac`. Each vCPU has a state page that the host and the EL1
stub share. `SP_EL1` of the vCPU points to it. A vector for an exception from
EL0 saves X0 to X30, `SP_EL0`, the PC and PSTATE, `TPIDR_EL0`, `ESR_EL1`,
`FAR_EL1`, FPSR, FPCR and Q0 to Q31 to the page, and exits with one HVC. On
entry, the host copies the application state to the page and sets the PC to
the restore routine, which makes the TLB flush if the page asks for it,
loads the state and returns to EL0. A round trip needs 2 register calls
(PC and PSTATE), where it needed about 130. FP and SIMD state moves in the
stub at each exit, so lazy FP state is not necessary.

An exit that is not this HVC (a stop from `hv_vcpus_exit`, the vtimer, a
stage-2 fault) leaves the vCPU at EL0 with the state in the registers. If
the Sentry needs the state then, the host reads the registers with a batch,
as before. If the exit stops the vCPU in the save routine, the host enters
again to let it finish. If it stops the vCPU in the restore routine, the
host starts the routine again.

The state pages are mapped for EL1 only; `TestStubPagesAccess` checks that
the application cannot read or write them.

`BenchmarkSyscall`: 2.6 µs before (2.39 µs in November), 1.37 to 1.42 µs
after. The system call tests give the same result as before: 2993 pass, 0
fail, 99 skip. Wall time of the workloads of
`in-guest-sentry-feasibility.md`, median of 4 runs for each build, the
builds run in turn:

| Workload | Before (s) | After (s) | Change |
|---|---|---|---|
| `getpid` | 2.67 | 1.46 | -45% |
| `py-start` | 0.86 | 0.81 | -5% |
| `py-http` | 1.92 | 1.72 | -10% |
| `py-files` | 2.19 | 1.61 | -27% |
| `py-files-tmpfs` | 1.85 | 1.22 | -34% |
| `py-readtree` | 0.25 | 0.22 | -10% |
| `py-sqlite` | 2.82 | 1.88 | -33% |
| `redis` | 6.43 | 4.82 | -25% |
| `redis-1c` | 5.87 | 4.38 | -25% |
| `node-http` | 3.28 | 2.90 | -12% |
| `go-build` | 4.53 | 4.41 | -3% |

For 9 of the 11 workloads the ranges of the two builds do not overlap. For
`py-readtree` and `go-build` they overlap, so the change is not shown.

### A vCPU for each thread, and ASIDs

Commits `bac2c8dcd` and `f33e11597`. Hypervisor.framework lets only the
thread that created a vCPU use it. Before, `Switch` gave the work to a pool
thread and waited (spin, then sleep). Now a thread that calls `Switch`
creates a vCPU for itself the first time (about 10 µs) and runs the
application on it. The goroutine is locked to the thread only for the time
of the `Switch`. The VM has at most 64 vCPUs: the pool keeps one for each
CPU, and threads take the others. A thread that gets none uses the pool as
before (`TestProgramPool`, `BenchmarkSyscallPool`: 1.2 µs). A vCPU that a
thread owns is not released when the thread exits.

A vCPU now runs the tasks that its thread runs, so it changes between
address spaces more often. Each address space has an 8-bit ASID, and a vCPU
flushes only the entries of that ASID, and only when the page tables changed
since it last ran the address space. Generations are unique for the whole
VM, so an address space that gets the ASID of a released one is not taken
for it. Address spaces after the first 255 have no ASID and use the full
flush. In `redis-1c` the flushes went from 16% of the entries to 0.04%.

`BenchmarkSyscall`: 1.4 µs before, 0.93 to 0.95 µs after. System call
tests: 2993 pass, 0 fail, 99 skip, as before. Wall time and Sentry CPU time,
median of 4 runs for each build, the builds run in turn; "before" is the
state page build (`d56c749ac`):

| Workload | Before (s) | After (s) | Change | Sentry CPU before (s) | After (s) |
|---|---|---|---|---|---|
| `getpid` | 1.31 | 1.01 | -23% | 2.6 | 1.0 |
| `py-start` | 0.80 | 0.75 | -6% | 1.1 | 0.8 |
| `py-http` | 1.68 | 1.40 | -17% | 6.6 | 2.6 |
| `py-files` | 1.49 | 1.42 | -5% | 3.1 | 1.7 |
| `py-files-tmpfs` | 1.12 | 1.04 | -7% | 2.2 | 1.1 |
| `py-readtree` | 0.21 | 0.21 | -2% | 0.3 | 0.1 |
| `py-sqlite` | 1.90 | 1.67 | -12% | 4.6 | 2.4 |
| `redis` (50 clients) | 4.74 | 3.40 | -28% | 23.6 | 10.4 |
| `redis-1c` (1 client) | 3.96 | 4.59 | +16% | 12.7 | 5.8 |
| `node-http` | 2.65 | 3.00 | +13% | 7.4 | 5.2 |
| `go-build` | 4.24 | 3.85 | -9% | 23.0 | 17.5 |
| `load32b` (threaded HTTP, 32 clients) | 4.58 | 3.57 | -22% | 22.3 | 7.2 |

`redis-1c` and `node-http` are slower. In both, one request at a time goes
between tasks or between the application and the network stack. The cause
is not found. It is not the TLB flush (the ASIDs removed the flushes, with
no change of the time), and it is not the release of the P of the goroutine
for the time in the guest (a build that keeps the P gave 4.90 s against
4.98 s). The build before used 2 to 3 CPUs more in these workloads, because
its threads waited in spin loops.

`load32b` is the threaded HTTP test of `COMPATIBILITY-MACOS.md` with a
listen backlog of 128: 3239 requests/s (2385 before), and about 2640 in
Docker Desktop. With the default backlog of 5 the test is not stable: the
time changes by whole seconds, in `runsc` and in Docker Desktop, because
connection attempts are dropped and sent again after 1 s or more. The
result "2.3 times slower than Docker Desktop" of November had this problem.

`runsc --profile --profile-cpu` makes the application stop to respond on
macOS. This is not examined.

The Go CPU profiler (`-test.cpuprofile`) stops the guest: the vCPU stays in
`hv_trap` at the first instruction of the flush stub. Without the profiler
the same test passes. Use `sample <pid>` and `go tool addr2line` (load
address `0x100000000`) to profile instead.

## `hvfboot`

`//runsc/hvfboot` is a launcher for one program, not an OCI runtime. It
runs a Sentry on the `hvf` platform with an EROFS image as the root
filesystem and its own standard I/O. Since 2026-11-07 it runs the Sentry
with `boot.Loader`, as `runsc boot` does (see "runsc/boot on darwin"). It
signs a copy of itself with the hypervisor entitlement
(`//pkg/hvf/entitle`) and runs that copy; no developer account is needed.

```
runsc/hvfboot/make_busybox_image.sh busybox.erofs   # needs Docker
bazelisk build //runsc/hvfboot
bazel-bin/runsc/hvfboot/hvfboot_/hvfboot -image busybox.erofs /bin/busybox echo hello
```

The image needs blocks of at least the page size (16 KiB) and no inline
file data (`mkfs.erofs -b 16384 -E noinline_data`), because the Sentry maps
file data directly from the image. Debian's `mkfs.erofs` allows blocks only
up to 4 KiB, so the script builds erofs-utils 1.8.6 with a larger
`MAX_BLOCK_SIZE`. `-strace` logs system calls; `-debug` logs at debug level.

Other changes for the launcher:

-   `sentry/time` reads host clocks with `clock_gettime(2)` on darwin; the
    vDSO-symbol implementation is Linux-only.
-   `strace` sets `seccomp.SyscallName` only on Linux.
-   `linuxerr.HostToLinux` on darwin inverts the full Linux errno range up to
    `MAX_ERRNO`. Before, the restart errnos (512-516) became `EIO`, so an
    interrupted system call was neither restarted nor converted to `EINTR`
    (busybox `sh` reported status 255 for every child).

Checkpoints 3 and 4 (2026-11-07): `echo hello`, `dmesg`, `uname -a`, `ls`,
and `sh -c '/bin/uname -m | /bin/cat; echo st=$?'` give the correct output
and exit status. 20 runs of the pipeline pass, at about 0.37 s each,
including the re-exec and signing.

## Python

`make_image.sh <out.erofs> <image>` makes an hvfboot image from any
linux/arm64 container image. `hvfboot` mounts `/proc`, `/dev` (memory
devices) and a tmpfs `/tmp` on the read-only root, and takes `-e KEY=VALUE`
and `-v host:guest[:ro]` (see "Host mounts").
procfs adds the nvproxy files only on Linux.

```
runsc/hvfboot/make_image.sh python.erofs python:3.13-slim
hvfboot -image python.erofs /usr/local/bin/python3 - < script.py
```

Result (2026-11-07, `python:3.13-slim`, Python 3.13, glibc 2.41): a smoke
test passes 14 of 14 checks: stdlib imports (including `ssl`, `ctypes`,
`sqlite3`), hashing, `os.urandom`, tempfiles in `/tmp`, 8 threads,
`subprocess` (fork and exec), `asyncio` over a Unix socket, `sqlite3`,
`setitimer` signals, `mmap`, `ctypes` calls into libc, `multiprocessing.Pool`,
and `decimal`. Most checks take the same time as in Docker on the same Mac;
`multiprocessing` took 78 ms against 51 ms, and takes 58-68 ms with the
system call changes above.

| Startup | Time per run |
|---|---|
| `python3 -c pass` in a Docker container (no container start) | 6 ms |
| `python3 -c pass` in hvfboot, binary signed in advance | 28 ms |
| `hvfboot /bin/true`, sign and re-exec on each run | 366 ms |
| `hvfboot python3 -c pass`, sign and re-exec on each run | 387 ms |
| `docker run python:3.13-slim python3 -c pass` | 193 ms |

`python3 -c pass` makes 428 system calls. Signing a copy of the binary and
starting it again cost about 330 ms of every run, so `//runsc/hvfboot:hvfboot`
is now signed at build time (`hvf_signed_binary` in
`//pkg/hvf/entitle:defs.bzl`), and signs and re-executes a copy only when
Hypervisor.framework returns `HV_DENIED`:

| Startup, signed at build time | Time per run | With 2.39 µs system calls |
|---|---|---|
| `hvfboot /bin/true` | 11 ms | 8.9 ms |
| `hvfboot python3 -c pass` | 28 ms | 22.0 ms |
| busybox `sh`, 200 times fork, exec `/bin/true`, wait | 181 ms | 110 ms |

To build and run:

```
bazelisk build //runsc/hvfboot
"$(bazelisk cquery --output=files //runsc/hvfboot)" -image python.erofs /usr/local/bin/python3 -c 'print(1)'
```

`bazel-bin` points to the configuration of the last build, so after a Linux
cross-build it has no `hvfboot`; `cquery --output=files` gives the path.

## Gofer (Phase 2)

Phase 2 starts with host files through a gofer: a separate process that
serves a host directory to the Sentry over lisafs. `pkg/lisafs`,
`pkg/flipcall` (on `os_sync_wait_on_address`) and `pkg/fdchannel` already
build on darwin.

The lisafs protocol carries Linux flags: the server keeps only
`linux.O_ACCMODE | linux.O_TRUNC` of the open flags, and unlink, rename and
xattr flags are Linux values. The Sentry sent `unix.O_TRUNC`, which equals
`linux.O_TRUNC` only on Linux; it now sends `linux.O_TRUNC`. Errnos on the
wire are Linux errnos too: the server converts host errnos with
`linuxerr.HostToLinux`, and the client converts them back with
`linuxerr.LinuxToHost`.

### Server (`runsc/gofer/fs`)

The Linux-only parts of `lisafs.go` moved unchanged to `lisafs_linux.go`,
behind small helpers; `lisafs_darwin.go` has the darwin versions. Probe
results on macOS 26.6.2 that set the design:

| Need | Linux | darwin |
|---|---|---|
| Control FD that does not read the file | `O_PATH` | `O_EVTONLY` (still needs read permission) |
| Control FD of a symlink | `O_PATH\|O_NOFOLLOW` | `O_EVTONLY\|O_SYMLINK`, without `O_NOFOLLOW` (with it: `ELOOP`) |
| Control FD of a FIFO, without blocking | `O_RDONLY\|O_NONBLOCK` | the same |
| Control FD of a socket | `O_PATH` | none: `open(2)` fails with `EOPNOTSUPP` |
| Open again with other flags | `/proc/self/fd/N` | the path with `O_NOFOLLOW_ANY`, then check device and inode (`/dev/fd/N` only duplicates) |
| Parent directory without symlinks | `openat2(RESOLVE_NO_SYMLINKS)` | `open(O_NOFOLLOW_ANY)` |
| stat, chown, utimes, readlink on an FD | `statx`, `fchownat`, `utimensat` and `readlinkat` with an empty path | `fstat`, `fchown`, `futimens`, `freadlink` (libSystem trampolines for the last two) |
| rename flags | `renameat2` | `renameatx_np` (`RENAME_EXCL`, `RENAME_SWAP`) |
| fallocate | `fallocate` | `F_PREALLOCATE` and `ftruncate`, mode 0 only |
| Directory entries | `getdents64` | `getdirentries` (x/sys emulation on `readdir`) |

`O_NOFOLLOW_ANY` rejects any symlink in the path, also above the mount
point, so a mount source must be a real path (`/private/tmp`, not `/tmp`).
The server holds the rename lock for reading in every operation that opens
a file again, so the path does not change.

Not supported on darwin:

-   Files that the gofer user cannot read (mode 000): no control FD.
-   Unix sockets in a host directory: the server cannot walk to them.
-   Open and set-attribute on deleted files (`OpenOnDeleted` and
    `SetAttrOnDeleted` are false): a deleted file has no path to open again.
-   Connecting to a host socket as another user: darwin has no per-thread
    credentials.
-   Overlay whiteouts (`mknod` of a 0:0 character device needs root).

Result (2026-11-07): the lisafs test suite (`//runsc/gofer/fs:lisafs_test`)
passes on darwin, and on Linux arm64 in Docker. `groups_test` is
Linux-only.

### Client (`pkg/sentry/fsimpl/gofer`)

directfs makes Linux file system calls from the Sentry (`O_PATH`, `statx`,
`AT_EMPTY_PATH`), so `directfs_inode.go` is Linux-only. On darwin the client
uses lisafs for every operation, and the `directfs` mount option fails with
`EINVAL`. `directfs_inode_darwin.go` has a `directfsInode` whose methods
panic; no value of it exists, it only completes the type switches in
`inode_impl.go`. Other darwin changes: `dup2` for `dup3`, `fsync` for
`fdatasync`, `fstat` for `statx`. The host named pipe writer check needs
`tee(2)` and fails with `EOPNOTSUPP` (host FIFOs are off by default).
`pkg/fsutil` has `Fallocate`, `RenameAt` and `RenameAt2` for darwin, which
the server uses too.

Result (2026-11-07): the client builds on darwin and Linux, and
`//pkg/sentry/fsimpl/gofer:gofer_test` passes on darwin.

### Host mounts (`hvfboot -v`)

`hvfboot -v host:guest[:ro]` (repeatable) mounts a host file or directory.
As with `runsc gofer`, one gofer process (`hvfboot gofer`, the same binary)
serves all host mounts:

-   One `SOCK_STREAM` socket pair per mount, in mount order. The gofer gets
    its ends as `-io-fds` and the host paths as `-mount ro:<path>` or
    `rw:<path>` in the same order.
-   The Sentry mounts each FD with the gofer file system: `trans=fd`,
    `rfdno`, `wfdno`, `cache=remote_revalidating`, `disable_fifo_open`, as
    `goferMountData` in `runsc/boot/vfs.go` does for a shared mount. The
    client owns that FD, so `hvfboot` gives it a duplicate.
-   Mount sources go through `realpath`: the darwin gofer allows no symlinks
    in a path that it opens again (`O_NOFOLLOW_ANY`).
-   `-fdlimit` sets `RLIMIT_NOFILE` of the gofer.
-   The gofer exits when the Sentry closes its connections.
-   The root file system is read-only, so a guest path must exist or be in
    a writable directory such as `/tmp`.

```
hvfboot -image python.erofs -v $HOME/src:/tmp/src:ro /usr/local/bin/python3 /tmp/src/main.py
```

IDs: the Sentry runs the program as root, and the gofer runs as the user.
darwin has no user namespaces, so `hvfboot gofer` calls
`fs.MapRootToEffectiveIDs`. The gofer then maps IDs as the user namespace of
rootless `runsc` does: sandbox UID/GID 0 is the gofer's EUID/EGID, other host
IDs show as 65534, and `chown` to other IDs fails with `EINVAL`. Without the
call (the lisafs test suite), sandbox IDs are host IDs.

With `cache=remote_revalidating`, the Sentry ignores a `SetStat` attribute
that the gofer could not set (`dentry.setStat` in
`pkg/sentry/fsimpl/gofer/gofer.go` returns before it checks `failureErr`). So
`chown` to an unmapped ID returns success in the sandbox and changes nothing.
Linux has the same code.

Result (2026-11-07, Python 3.13, rw and ro mounts of the same directory):
read, write, `mkdir`, `rename`, `symlink`, `readlink`, `unlink`, `rmdir`,
`stat` (owner 0:0), `EROFS` on the read-only mount, and a single-file mount
pass. No gofer process is left after the run. `python3 -c pass` takes 22 ms
without a mount and 31 ms with one; the gofer process start is most of the
difference.

Memory mappings of host files: Hypervisor.framework cannot map a
`MAP_SHARED` mapping of a file that is open read-only (`hv_vm_map` fails with
`HV_ERROR`), as for EROFS images. So on darwin, `fsutil.MmapCachedFile` maps
read-only host files `MAP_PRIVATE`; writable mappings stay `MAP_SHARED`.
darwin does not keep a `MAP_PRIVATE` mapping coherent with the file (checked:
a `pwrite(2)` after the pages were read does not show in the mapping). So a
read-only mapping of a host file does not show later changes made through
other FDs, by host processes or by `write(2)` in the sandbox. The fix is a
page cache in the Sentry for these files; in the shared mode
(`cache=remote_revalidating`) the client has none and fails `mmap` without a
host FD (`ENODEV`). Before this change, every `mmap` of a file on a host
mount through a read-only FD faulted, for example the shared libraries of a
Python package installed on a host mount (2026-11-07).

### Confinement of the gofer

`runsc gofer` confines itself with a `chroot` into the mount sources, a
seccomp filter and dropped capabilities. `hvfboot gofer` uses a Seatbelt
profile instead (`//pkg/seatbelt`, `sandbox_init(3)` through a libSystem
trampoline, no cgo). It applies the profile before it serves a request:

```
(version 1)
(deny default)
(allow file-read* file-write* (subpath "<private TMPDIR>"))
(allow file-read* file-write* (subpath "<rw mount source>"))
(allow file-read* (subpath "<ro mount source>"))
```

-   `deny default` also denies exec, fork, network, Mach lookups and
    signals to other processes.
-   On darwin, `memutil.CreateMemFD` makes a file in `TMPDIR` and unlinks it
    at once; lisafs channels use it for their memory. The gofer makes a
    private, empty `TMPDIR` before the profile and removes it at exit, so
    the profile does not allow the files of other programs in `TMPDIR`.
-   Seatbelt matches real paths. Mount sources already go through
    `realpath`, and so does the `TMPDIR`.
-   Go reads `/etc/localtime` on first use, so the gofer loads it first.

Result (2026-11-07): `//pkg/seatbelt:seatbelt_test` and
`//runsc/hvfboot:gofer_test` confine a child process and check the
rules. Allowed: reads and writes under rw mounts, reads under ro mounts,
`CreateMemFD`. Denied: writes and renames out of ro mounts, reads and
directory listings outside the mounts, exec, TCP connect. The Python host
mount test passes under the profile. `python3 -c pass` with one mount takes
36 ms (31 ms without the profile).

Seatbelt denials are not in `log show` without more logging setup; the
tests check the result codes instead.

### Confinement of the Sentry

`runsc` confines the Sentry with `pivot_root` into an empty read-only tmpfs
in a new mount namespace (`setUpChroot`), namespaces and seccomp. darwin has
no mount namespaces, and `chroot(2)` needs root. `hvfboot` does this:

1.  Open all host resources: the EROFS image, the memory file, the gofer
    socket pairs (it starts the gofer here), and standard I/O (the import
    checks the host FDs).
2.  Apply the Seatbelt profile.
3.  Mount the image and the host mounts, and load the program. The Sentry
    parses untrusted data only when it is confined.

```
(version 1)
(deny default)
(allow file-read-metadata (literal "<path of a standard I/O file>"))
(allow file-read-metadata (subpath "<mount source>"))
```

Hypervisor.framework needs no rule, also for vCPUs that the Sentry creates
after the profile. FDs that the Sentry opened before keep working for reads
and writes.

Seatbelt checks `fstat` of an FD that is not open for reading as a
`file-read-metadata` of its path. FDs open for reading are not checked. Two
cases need `fstat` of a write-only FD:

-   A standard output redirected to a file. The host file system `fstat`s it
    for the size before each `O_APPEND` write (`>>`, and the output file of
    the Claude Code shell), and the program can `fstat` it.
-   A write-only host FD that the gofer gives for a file under a mount.

So the profile allows `file-read-metadata`, and nothing more, for the paths
of the standard I/O files (`seatbelt.FDPath`, `fcntl(F_GETPATH)`, before the
profile) and under the mount sources, which the gofer serves to the Sentry
already. If a standard I/O file is renamed, `fstat` of it fails.

Result (2026-11-07):

-   `//runsc/hvfboot:confine_test` runs a child whose standard output is a
    write-only `O_APPEND` file. Allowed: reads and writes on FDs opened
    before, `fstat` of the standard output, `socketpair`. Denied: opening
    any file, `fstat` of another write-only FD, listing `/`, exec, TCP
    connect.
-   The Python smoke test passes 14 of 14 checks; the host mount tests
    pass, including `O_APPEND` writes and `fstat` of write-only FDs.
-   40 runs each of `python3 -c pass`, with and without a host mount,
    complete with no process or `TMPDIR` left.
-   `python3 -c pass` takes 27 ms (22 ms without the profile); with one
    host mount, 37 ms (36 ms).

`hvfboot` does not wait for the gofer at exit. The gofer exits when its
connections close, at the latest when the Sentry exits. A gofer that is
killed (`SIGKILL`) leaves its empty `TMPDIR`.

## Networking

`runsc` runs netstack in the Sentry. The only network access of the Sentry
is an `AF_PACKET` socket on a veth in the network namespace of the sandbox,
and the host kernel routes and NATs. darwin has no network namespaces or
veth, and `vmnet` needs root or a restricted entitlement. So `hvfboot` uses
a network proxy process, as gvproxy (gvisor-tap-vsock) does for Podman:

-   The Sentry runs netstack with `lo` and `eth0` (10.0.2.15/24, default
    route via 10.0.2.2). A new network namespace has `lo` only, as in
    `runsc`. The netlink route socket is registered.
-   The link of `eth0` is a `SOCK_DGRAM` Unix socket pair: one IP packet per
    datagram, no link header, MTU 65520. In the Sentry it is the `fdbased`
    link that `runsc` makes for an external network proxy (`IsProxy`,
    `configureProxyLink` in `runsc/sandbox/network.go`). On Linux, that
    socket is `SOCK_SEQPACKET`, which darwin does not have for Unix sockets. darwin limits a Unix datagram to
    the send buffer size (2 KiB by default), so both ends set 1 MiB send and
    4 MiB receive buffers. The Sentry opens it before it is confined.
-   `hvfboot net` (the same binary) has its own netstack on the other end,
    in promiscuous and spoofing mode. Its TCP and UDP forwarders end each
    flow of the sandbox and make a host connection for it.
-   DNS: TCP and UDP to port 53 of any address go to the first nameserver of
    the host `/etc/resolv.conf`, which the proxy reads before it is
    confined. So the `nameserver` lines of the image do not matter, and the
    DNS configuration of the host applies. An image without
    `/etc/resolv.conf` can get one with `-v file:/etc/resolv.conf:ro`.
-   Refused: loopback and unspecified destinations, and the sandbox network
    (TCP gets a reset).
-   A read on a Unix datagram socket does not return when the peer closes,
    so the proxy also gets a `SOCK_STREAM` lifeline socket. It exits when
    the lifeline closes, which happens when the Sentry exits.
-   `runsc-netgofer`, the same proxy in `runsc`, watches the sandbox process
    with kqueue `NOTE_EXIT` (`--sandbox-pid`) in place of a lifeline socket,
    and exits when it exits, also if it exits before the watch starts.
-   Only IPv4 TCP and UDP. No ICMP (`ping`) and no inbound port forwarding.
-   `-network=none` gives loopback only and starts no proxy.

The proxy runs under a Seatbelt profile:

```
(version 1)
(deny default)
(allow network-outbound (remote ip "*:*"))
(deny network-outbound (remote ip "localhost:*"))
```

For Seatbelt, `localhost` is every address of the host, also the addresses
of its network interfaces (checked with `sandbox-exec`: a connection to the
LAN address of the Mac is denied with this rule and allowed without it). So
the sandbox cannot connect to services on the Mac, also through its LAN
address.

Result (2026-11-07, Python 3.13):

-   DNS (about 15 ms), HTTP and HTTPS to public servers, `pip download
    requests` (5 wheels), UDP (an NTP query to `time.apple.com`), 200 HTTP
    requests on 50 threads, UDP datagrams up to 8000 bytes.
-   Throughput through the proxy: 1.5 GB/s from an HTTP server on the LAN
    address of the Mac (5.2 GB/s on the host), measured before the profile
    denied that address. Downloads from the internet run at the speed of the
    internet link.
-   `//runsc/hvfboot:confine_test` checks the proxy profile: connections to
    host loopback and Unix sockets, file access and exec are denied, and UDP
    sends are allowed.
-   40 runs each with and without a host mount, and 20 with
    `-network=none`, complete with no process left.
-   `python3 -c pass` takes 29 ms (28 ms with `-network=none`); with one host
    mount, 37 ms. These numbers are from before `boot.Loader`; see
    "runsc/boot on darwin" for the current numbers.

Next: see the Status section of RESUME.md. `runsc-comparison.md` compares
each layer with `runsc`.

## Image sweep

On 2026-11-08 (prototype `84b8fae50`), real images ran under `runsc` on an
M2 Max: alpine, debian, python, node, golang, nginx, redis and postgres all
pass. The list, the tests and the setup that Docker does and `runsc` does
not (DNS, capabilities, a writable root, file owners) are in
`COMPATIBILITY-MACOS.md` on the prototype branch.

Platform bugs that the sweep found:

-   `ipa.Registry.Translate` called its callback with the registry lock
    held. `MapFile` maps into the page tables in the callback; when the page
    table memory was used up, `ptMemory.newChunk` called `Translate` again
    and the task deadlocked (`npm install`). The callback now runs after the
    lock is released.
-   The Sentry reads the host `CNTVCT_EL0`, which counts during host sleep.
    The guest counter is `mach_absolute_time()` minus the vtimer offset,
    which does not. The guest counter was below the vDSO base, so the vDSO
    clamped the delta to 0 and time moved only at parameter updates (once a
    second). The vtimer offset is now `mach_absolute_time()` minus the host
    counter; a goroutine measures it each second, and a vCPU applies a
    change before it enters the guest (one atomic load per entry).
-   `hv_vcpu_run` returns `HV_EXIT_REASON_UNKNOWN` now and then, at EL0,
    with a stale syndrome. `switchTo` returned an error and the task got
    `SIGKILL` (one in three PostgreSQL `initdb` runs). Unknown exits now
    enter the guest again; 100 in a row fail.

## System call tests

On 2026-11-08 (prototype `54ffc20cf`), 60 binaries of
`//test/syscalls/linux` ran under `runsc` on hvf: 2993 cases pass, 0 fail,
99 skip. The scripts are in `test/syscalls/macos` on the prototype branch;
the per-binary results are in `COMPATIBILITY-MACOS.md`.

-   `//test/runner` runs only on Linux, so `run.py` does its job: the spec of
    `testutil.NewSpecWithArgs`, the `runsc` flags of the runner that apply on
    darwin (`--allow-suid`, `--net-raw`, `--allow-packet-socket-write`,
    `--watchdog-action=panic`), `TEST_ON_GVISOR=hvf`, and the `kvm` row of
    `platform_capabilities` in `GVISOR_PLATFORM_SUPPORT`. It runs one
    sandbox per binary, and one per case only for cases without a result.
-   The binaries are built in the Docker build container and link the glibc
    of Ubuntu 22.04, so the root filesystem is `ubuntu:22.04` plus the
    merged runfiles at `/runfiles` (`RUNFILES_DIR`).
-   Go test helpers that import `pkg/hostarch` (`test/cmd/test_app`) print
    "host page size mismatch" when built for 4 KiB pages, because the guest
    has 16 KiB pages. That broke `PrctlTest.OrphansReparentedToSubreaper`;
    `mkrootfs.sh` builds `test_app` with `--//tools/bazeldefs:page_size=16k`.
-   `make build` with many targets fails after the build, in the path query
    (`target_query` quoting). `mkrootfs.sh` checks for "Build completed
    successfully" and copies the outputs from the container. After a build
    in another configuration, `bazel-bin` points there, so the runfiles are
    copied before the 16 KiB build.

## ID registers

An `MRS` of an ID register at EL0 traps to EL1 (EC 0x18). Linux emulates
these reads (`do_emulate_mrs`), and systrap gets this from the host kernel;
hvf sent `SIGILL`. `cpuid.FeatureSet.IDRegister` returns the value of a
register in the emulated space (op0 3, op1 0, CRn 0, CRm 0 or 2-7). The
feature fields are made from `AllowedHWCap1`, so they agree with `AT_HWCAP`;
`MIDR_EL1` comes from the CPU fields of the feature set, `MPIDR_EL1` is
bit 31, other registers read as 0. The hvf vector writes Rt, moves PC by 4
and returns `ErrContextInterrupt`, so the Sentry enters the guest again
from the saved state. `HWCAP_CPUID` stays unset, as on every platform
(`AllowedHWCap1` does not include it). On the M2 Max a guest reads
`ID_AA64ISAR0_EL1 = 0x11100110212120` (prototype `ed3b118b5`).

## Default root and `tty`

The default `--root` on darwin is `$XDG_RUNTIME_DIR/runsc`, then
`$TMPDIR/runsc` (per user, mode 0700 parent, emptied at boot), then
`/var/run/runsc` (prototype `54ffc20cf`). With a long `$TMPDIR`, a control
socket path can be longer than 104 bytes for long container IDs;
`createControlSocket` then falls back to `/var/run`, `/run` and `/tmp`, as on
Linux.

`tty` in the guest prints "not a tty": fd 0 links to `host:[1]` and there is
no `/dev/console`. Linux `runsc do` in the Docker build container shows the
same, so this is not a darwin gap and is not changed. Job control needs
`"terminal": true` in the spec, which `runsc spec` does not set.

## runsc on darwin

`runsc` runs on darwin (2026-11-07), as an OCI runtime with the same
process model as on Linux. `hvfboot` was the first launcher; the port moved
into `runsc` in four steps, all done:

1.  `runsc/boot` builds on darwin; `hvfboot` uses `boot.Loader`.
2.  `runsc boot` and `runsc gofer` on darwin, with Seatbelt in place of
    seccomp, namespaces and `pivot_root`.
3.  `runsc/sandbox` and `runsc/container` on darwin, and the
    `runsc-netgofer` network proxy.
4.  The OCI commands.

The Linux code paths do not change. Linux-only features build on darwin as
stubs that return errors, and Linux-only system calls move into per-OS
helpers:

| Package | darwin |
|---|---|
| `runsc/specutils` | Namespace, pidfd, memfd and mount functions move to `_linux.go` files, unchanged. `fs.go` uses the mount flags of `//pkg/abi/linux` (the same values; `MS_SILENT` added). |
| `pkg/sentry/state` | `CPUTime` with `clock_gettime(CLOCK_PROCESS_CPUTIME_ID)`; the vCPU threads are threads of the Sentry. |
| `state/stateipc` | The watchdog waits for `EV_EOF` with kqueue: darwin has no `POLLRDHUP`, and `poll(2)` reports `POLLHUP` only when both directions are shut down. Huge page advice does nothing. |
| `tcpip/link/fdbased` | `New` supports only the network proxy link (one FD, no link header, `Readv`); see "Networking". No packet sockets. |
| `tcpip/link/xdp`, `pkg/xdp` | Linux-only; `New` returns an error. |
| `socket/hostinet` | Linux-only; `Stack.Configure` returns an error (no `--network=host`). |
| `devices/nvproxy`, `rdmaproxy`, `tpuproxy` | Build; `mremap(2)` and `MADV_POPULATE_*` go through `hostmm.RawMremap` and `hostmm.MadvisePopulate`, which return `ENOSYS` on darwin. Their seccomp filters are Linux-only. |
| `fsimpl/sys` | `lstat(2)` in place of an `O_PATH` open for PCI device files. |
| `runsc/boot/filter` | darwin has no seccomp. `Install` applies the Sentry Seatbelt profile at the point where the Loader installs seccomp on Linux; the package does not depend on `filter/config` (`select_system` deps). See "Confinement of the Sentry". |
| `runsc/boot` | The compat emitter uses Linux arm64 system call numbers on darwin, not the darwin `unix.SYS_*` numbers. `dup3(2)` and the gofer hangup wait are per-OS helpers (kqueue `EV_EOF` on darwin). |
| `pkg/sighandling` | Host signals are mapped to Linux numbers. Before, darwin `SIGURG` (16, which the Go runtime uses for preemption) went to the application as Linux signal 16 and killed it. |
| `socket/unix/transport` | darwin fails `setsockopt(2)` with `EINVAL` and `shutdown(2)` with `ENOTCONN` on a Unix socket whose peer has closed. Before, such a socket as standard input failed the import, and closing it panicked the Sentry. |
| `runsc/cmd/sentry/sentrycmd` | `boot` on darwin does not set up a root, apply capabilities or sync a user namespace (it rejects those flags). With `--attached`, it watches its parent with kqueue `NOTE_EXIT`, because darwin has no `PR_SET_PDEATHSIG`. The shared tail of `Execute` is `runLoader`. |
| `runsc/cmd` (`gofer`) | `gofer` on darwin serves the real host paths of the root and the mounts (no `chroot`), writes the mounts to `--mounts-fd`, maps the sandbox root to the user, and applies the gofer Seatbelt profile (`runsc/gofer/fs/filter`). The shared tail is `serve`. |
| `runsc/sandbox` | The Sentry binary (`gvisor-bin/gvisor_sentry`) is started directly with `Setsid`: no namespaces, user namespace, cgroup FD or FD parking. Checkpoint and restore helpers return errors. `--network=sandbox` starts `runsc-netgofer` (see "Networking"). The control socket path must be shorter than 104 bytes (no `/proc/self/fd` trick). |
| `runsc/container` | The gofer is started without namespaces, user namespace, cgroup or chroot sync, with `--apply-caps=false --setup-root=false`. No device gofer and no ID-mapped mounts (no gofer-to-host RPCs). Filestores are created with `openat(O_NOFOLLOW)` in place of `openat2(RESOLVE_BENEATH)`. |
| `runsc/specutils` | darwin has no pidfds: a process is its PID and its start time (`kinfo_proc`), and `WaitForNonChildExit` uses kqueue `NOTE_EXIT`. `CopySpec` is an unlinked temporary file. `ExePath` is `os.Executable()`. |
| `runsc/cgroup`, `runsc/coretagprime`, `pkg/coretag`, `runsc/console` | Build; cgroups and core tagging return errors. `StdioIsPty` uses `TIOCGETA`. |
| `runsc/cmd` (`do`, `kill`, `exec`) | `do` sets up no veth or iptables. `kill` uses Linux signal numbers, which the Sentry expects (darwin `SIGUSR1` is 30, Linux is 10). `exec` relays write-only stdio files through pipes (see below). |
| `pkg/sentry/platform` | `platforms` imports `hvf` on darwin; `platformdesc` registers `hvf`, with no device file. |

`hvfboot` does what `runsc` does around `runsc boot`:

-   It makes an OCI spec: the program, the default capabilities and mounts of
    Docker (`/proc`, `/dev`, `/dev/pts`, `/dev/shm`, `/sys`), and each `-v`
    as a bind mount.
-   It makes a runsc configuration: `--platform=hvf`, `--directfs=false`,
    `--overlay2=root:memory` (the root filesystem is writable, in
    application memory), `--ignore-cgroups`. Seccomp is disabled.
-   The gofer FDs are in `runsc` order: the EROFS image (mount config
    `erofs:memory`), then one lisafs socket per `-v` (`lisafs:none`).
-   It creates the control socket, starts the control server, and sends
    `containerManager.SetNetworkArgs` (loopback, and the proxy link with
    `-network=sandbox`).
-   It applies the Sentry Seatbelt profile, then sends
    `containerManager.StartRoot`, as `runsc start` does.

Result (2026-11-07): the 14-check Python smoke test, the host mount tests
(read, write, rename, symlinks, a read-only mount, IDs, `fstat` of
write-only files), DNS, HTTP and HTTPS, and 40 runs with a host mount pass.
The Linux build of the changed packages (`make build`) and
their Linux tests (`make test`: transport, stateio, stateipc, fdbased,
portforward, specutils) pass.

Startup of `python3 -c pass`, median of 30 runs (p5, p95):

| | Before (own kernel setup) | `boot.Loader` |
|---|---|---|
| `-network=none` | 27.8 ms (26.8, 29.1) | 30.0 ms (28.9, 31.0) |
| `-network=sandbox` | 30.0 ms (29.2, 43.5) | 33.0 ms (31.7, 34.4) |

The Loader itself takes about 7 ms from `boot.New` to the start of the
program; 4.7 ms of that is the two control RPCs and the Seatbelt profile.

### runsc commands

`runsc` looks for its sidecar binaries in `gvisor-bin/` next to itself, as
on Linux. On darwin there are three binaries:

| File | Target | Notes |
|---|---|---|
| `runsc` | `//runsc` | Not signed; needs no entitlement. Runs `create`, `start`, `exec`, and the gofer (`runsc gofer`). |
| `gvisor-bin/gvisor_sentry` | `//runsc/cmd/sentry:gvisor_sentry_hvf` | Signed at build time with the hypervisor entitlement (`hvf_signed_binary` in `//pkg/hvf/entitle:defs.bzl`). Runs `boot`. |
| `gvisor-bin/runsc-netgofer` | `//runsc/cmd/netgofer:runsc-netgofer` | The network proxy for `--network=sandbox`. |

```
bazelisk build //runsc //runsc/cmd/sentry:gvisor_sentry_hvf //runsc/cmd/netgofer:runsc-netgofer
# Copy the outputs (bazelisk cquery --output=files ...) into rel/ and rel/gvisor-bin/.
rel/runsc do --erofs busybox.erofs /bin/echo hello
rel/runsc --network=sandbox run --bundle bundle c1
```

On darwin, three flags have different defaults, the only values that work
there (`runsc/config/defaults_darwin.go`): `--platform=hvf`,
`--directfs=false` and `--ignore-cgroups=true`. The default `--root` is
`$XDG_RUNTIME_DIR/runsc`, else `/var/run/runsc`, which a user cannot
create on macOS; pass `--root`. The `README.md` of the prototype branch has
a quick start, checked on 2026-11-08 (hello-world, `dmesg`, a shell and the
lifecycle). The check found that a relative `--bundle` (`.`) failed: the
darwin gofer served the relative root path, which lisafs refuses. The gofer
now makes its paths absolute.

Result (2026-11-07, busybox and `python:3.13-slim`):

-   `runsc do --erofs` with `--network=none` and `--network=sandbox`: exit
    statuses are kept; DNS and HTTP go through `runsc-netgofer`, which is
    confined and exits when the sandbox process exits.
-   `runsc do --volume` with `--force-overlay=false`: create, `mkdir`,
    symlink, rename and `chown` reach the host directory, through a gofer
    that is confined to it.
-   The OCI lifecycle with a directory root filesystem served by the gofer:
    `create`, `state`, `start`, `list`, `ps`, `events --stats`, `exec`
    (standard output and error to files, exit status 3), `exec --detach`,
    `kill` with a concurrent `wait` (exit status 137), `delete`.
    `run --network=sandbox` runs DNS and HTTP and returns exit status 5. No
    process is left after `delete`.
-   Terminals, on a pty: interactive busybox `sh -i` under `runsc do`
    (window size 40x120, resize to 50x132, Ctrl-C gives exit status 130 in
    the shell); the Python REPL (line editing, history,
    `os.get_terminal_size()` 100x30, Ctrl-D); `runsc run --console-socket`
    with `process.terminal` (`stty size` 24x80, exit status 3); `runsc exec`
    of an interactive shell (33x111, exit status 6).

Startup, median of 20 runs (`runsc do` includes `create`, `start`, `wait`
and `delete` of the container, and the gofer is not started for an EROFS
root):

| | Time |
|---|---|
| `runsc do --erofs busybox.erofs /bin/true`, `--network=none` | 24.0 ms |
| `runsc do --erofs python.erofs python3 -c pass`, `--network=none` | 36.7 ms |
| `runsc do --erofs python.erofs python3 -c pass`, `--network=sandbox` | 37.6 ms |
| `hvfboot -image python.erofs python3 -c pass` (same build) | 32.9 ms |

`runsc exec` and Seatbelt: Seatbelt checks `fstat` of an FD that is not
open for reading against the path of its file. The Sentry profile allows
that only for the files that the Sentry has open when it is confined. So
the Sentry cannot import a write-only file that `runsc exec` gets later,
such as a standard output redirected to a file (`EPERM`). On darwin,
`runsc exec` replaces such files with pipes and copies from the pipes until
all copies of the pipe close. Pipes and sockets have no path. The other
option, `file-read-metadata` for all paths in the Sentry profile, would let
a compromised Sentry read the metadata of any host file; it is not used.

Terminals: `fsimpl/host` translates the Linux termios `ioctl`s of host
TTYs (`TCGETS`, `TCSETS*`, `TCGETS2`, `TCSETS*2`, `TIOCGWINSZ`,
`TIOCSWINSZ`) to darwin. darwin has another termios layout, other flag
values and control character indices, and `TIOCGETA` and
`TIOCSETA{,W,F}`. It stores the speeds as numbers, not as `CBAUD` codes;
`termios2` with `BOTHER` sets them directly. `VSWTC` has no darwin
equivalent. Seatbelt does not restrict TTY `ioctl`s, also with
`(deny default)`, so the Sentry profile does not change. With
`process.terminal` and `--console-socket`, `runsc` creates the console pty,
sends the master on the socket and makes the replica the controlling TTY
and standard I/O of the sandbox process, as on Linux. In the guest, `tty`
prints "not a tty" (`ttyname` finds no `/dev/pts` entry for an imported
host TTY); this is not checked against Linux gVisor yet.

Not supported on darwin yet:

-   Checkpoint and restore, device gofers, ID-mapped mounts, `nvproxy`,
    TPU, RDMA, `--network=host`, cgroups, and rootless flags (`runsc` on
    darwin runs as the user, with no privileges).
-   `--network-proxy-path`: `runsc` starts its own proxy.
-   The gofer has no parent death signal. It exits when the Sentry closes
    its connections.
-   `docker --runtime`: Docker on macOS runs containerd in a Linux VM, which
    cannot run a darwin binary. A darwin containerd shim is a separate
    project.

`runsc exec --detach` drops each argument that contains the word
`detach` (`execChildAndWait`), also on Linux. This is a separate bug.

Also tested: the 14-check Python smoke test under `runsc do --volume`, and
30 runs of `runsc --network=sandbox do /bin/true` with no error and no
process left.

Linux, in Docker (`make build`, `make test`): `runsc`, `gvisor_sentry`,
`runsc-netgofer` and the changed packages build. These tests pass:
specutils, sandbox, cgroup, platforms, gvisorbinaries, sandboxsetup,
coretagprime, netgofer, config, the `runsc/boot/filter` and
`runsc/gofer/fs` tests, and the checkpoint and restore tests of
`container_test` on systrap. The other failures in `container_test` are
the `kvm` subtests (Docker Desktop has no `/dev/kvm`) and the EROFS chunk
tests (the `mkfs.erofs` 1.4 of the builder image has no `--chunksize`).
Two `cmd_test` subtests fail, `TestStatefileOutputSymlinks/dev_stdout_*`
and `.../proc_fd_symlink_*`, with "error opening output". Their code moved
into `statefile_output_linux.go` unchanged, and they fail in the same way
on `master` (`f51a205a8`) in the same Docker setup, so they are not caused
by the port.

`runsc/gofer/net` on darwin has a copy of the `hvfboot net` proxy. One of
the two is to go when `hvfboot` is removed or uses the netgofer.

## The `macos-port/hvf` branch (2026-12-31)

Since 2026-12-31 the implementation is on `macos-port/hvf`, on a newer
`master`. The sections of this document describe the build history on
`macos-port/prototype` (now also `macos-port/hvf-legacy`). The names
changed: `el1` there is `hvf` here, and the earlier `hvf` platform, the
IPA registry, `pkg/hvf`, `runsc/hvfboot` and the `pagesize_16k` variant
are not in `macos-port/hvf`.

Build and install (also in the `README.md` of the branch):

```bash
bazelisk build //runsc:runsc //runsc/cmd/netgofer:runsc-netgofer //runsc/hvfhost:gvisor_hvf_host
bazelisk build --config=hvf //runsc/cmd/sentry:gvisor_sentry_hvf //pkg/sentry/platform/hvf:hvf_test
```

Install `runsc`, and in `gvisor-bin/` next to it `runsc-netgofer`,
`gvisor_hvf_host`, and the Sentry with the name `gvisor_sentry`. Remove old
files before the copy. The platform tests run as
`gvisor_hvf_host <path of hvf_test> -test.v`. `RESUME.md` has the test
results and the next steps.

## The `el1` platform

`runsc --platform=el1` runs the Linux Sentry inside the VM (design C of
`in-guest-sentry-feasibility.md`). Build facts:

-   The Sentry is `//runsc/cmd/sentry:gvisor_sentry_el1`, a `go_binary`
    with `gotags = ["gvisor_el1"]`. `pkg/sentry/platform/platforms/BUILD`
    has a `config_setting` on `@io_bazel_rules_go//go/config:tags` that
    selects `el1` as the only platform for that tag. Without it the Linux
    build needs `systrap`, whose stub needs `aarch64-linux-gnu-gcc`.
-   `--config=el1` in `.bazelrc` sets the Linux arm64 Go platform and
    `--//tools/bazeldefs:page_size=4k`. Without it, `build:macos` gives
    the 16 KiB variant, which is wrong for a Sentry in a guest with
    4 KiB pages.
-   The host layer is `//runsc/el1host:gvisor_el1_host`: a `cc_binary`,
    signed by `hvf_signed_binary`. The C toolchain of Bazel has macOS
    10.11 as the deployment target, and `-mmacosx-version-min` in `copts`
    is refused, so the target has `-Wno-unguarded-availability-new`. The
    program needs macOS 14.4 (`os_sync_wait_on_address`). `fastbuild`
    has no optimization, so the target has `-O2`.
-   A copy of a new signed binary over an old one (`cp -f`) makes macOS
    stop the program at its start (`SIGKILL`, exit status 137): the
    kernel has the old signature for that file. Remove the old file
    first.
-   The platform tests build with
    `bazelisk build --config=el1 //pkg/sentry/platform/el1:el1_test` and
    run as `gvisor_el1_host path/to/el1_test`. `bazel test` cannot run
    them: the test is a Linux binary.
-   `runsc` and the Sentry speak a control protocol that changes between
    commits. Build both from the same tree.

## vDSO

The vDSO is a `-nostdlib` Linux ELF, built for both arm64 and amd64 by a
transition in `//pkg/sentry/loader/vdsodata`. On Linux the genrule uses the
GNU cross compilers from `@crosstool`, which a Mac does not have.

On macOS, `.bazelrc` sets `--//vdso:darwin_host` (through `build:macos` and
`--enable_platform_specific_config`). The genrule then uses:

-   Apple `clang` with `--target=aarch64-linux-gnu` or `x86_64-linux-gnu`.
-   `ld.lld`, found on `PATH`, `/opt/homebrew/bin` or `/usr/local/bin`.
-   `--sysroot` set to `@linux_sysroot`, a header-only sysroot that Bazel makes
    from three Debian packages pinned on snapshot.debian.org: `libc6-dev`
    2.41-12+deb13u4 for arm64 and amd64, and `linux-libc-dev` 6.12.107-1
    (`tools/bazeldefs/linux_sysroot.bzl`).

Both outputs pass `vdso/check_vdso.py --check-data`. With the `macos` config
off, the genrule command is the same as before (checked with `bazelisk
aquery`).
