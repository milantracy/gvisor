# Hypervisor.framework probes

These programs measure Hypervisor.framework (HVF) behavior that the design of
a gVisor platform on macOS depends on. They are research tools; gVisor does not
use them.

The results, the test machine, and the conclusions are in
[`phase0-results.md`](https://github.com/milantracy/gvisor/blob/macos-port/research/g3doc/proposals/macos-port/phase0-results.md)
on the `macos-port/research` branch. This branch has only the sources.

## Run

macOS on Apple Silicon only. Needs the Xcode Command Line Tools. Ad-hoc signing
with the `com.apple.security.hypervisor` entitlement is enough; no developer
account and no root are needed.

```
cd tools/hvf-probe
make                  # build and sign every probe into out/
make run-vcpu_run     # build, sign and run one probe
make run              # run every probe
```

Some probes have modes; `make run-<probe>` runs each mode in a new process
(see `MODES_*` in the `Makefile`). To run one mode: `out/vm_map eof`.

## Probes

| # | Probe | Question |
|---|---|---|
| 1 | `vcpu_run` | What does an `hv_vcpu_run` round trip (guest `hvc`, host exit, re-entry) cost? |
| 2 | `vcpu_lifecycle` | How many vCPUs can a VM have, what do create and destroy cost, and what happens to vCPUs that are not destroyed? Modes: `cost`, `leak`, `leak-one`. |
| 3 | `vcpu_cancel` | How does `hv_vcpus_exit` behave for a running guest and for a vCPU that is not running, and how fast is it? |
| 4 | `vcpu_signal` | What happens when a host signal arrives on a thread that runs a vCPU? |
| 5 | `vm_map` | Which host memory can `hv_vm_map` map, and does stage 2 follow later host `mmap`, `munmap` and truncate? Modes: `main`, `eof`, `truncate`, `munmap`, `reserve`. |
| 6 | `mem_release` | How can memory that is mapped into the guest be released, and how is it accounted? Modes: `anon`, `file`, `shm`, `acct`, `cost`. |
| 7 | `tlb_bounce` | What does a TLB shootdown cost: kick N vCPUs, run TLBI on re-entry, wait for all N? |
| 8 | `handoff` | What does a spin-then-wait hand-off between two host threads cost? No HVF calls. |
| 9 | `fp_trap` | What does a lazy-FP trap (`CPACR_EL1.FPEN`) taken as a host exit cost? |
| 10 | `sanity` | Which stage-1 granules, IPA size and IPA granule does HVF support? |
| 11 | `inguest` | Can code of the host process (this binary, libSystem) run at guest EL1 at its host addresses, as the KVM platform runs the Sentry? What does an EL0 system call cost when EL1 handles it with no exit? |
| 12 | `el1go` | Can a static linux/arm64 Go program run at guest EL1, with all of its memory in the guest, if the host does its Linux system calls? Run with `make run-el1go` (needs `go`). A second guest, `make run-el1go-kernel`, is a Go program at EL1 that makes page tables for an application, runs it at EL0, and handles its system calls with no exit. |
| 13 | `el1linux` | What must the host do so that the Sentry, built for linux/arm64, starts at guest EL1? The probe is a Linux process layer: a 48-bit address space with 4 KiB pages (stage-1 page tables made by the host, pages given on the first access), signals, threads, memory files. Run the Go test programs with `make run-el1linux`. Start the Sentry with `make run-el1linux-sentry` (needs a checkout of the `go` branch of gVisor, see `GVISOR_GO` in the Makefile). `el1linux/sentry-el1.patch` adds the platform `el1` to the Sentry: the application runs at EL0 of the same VM, and its system calls go to the Sentry with no exit. Run its tests and benchmark with `make run-el1-platform`. `make run-el1linux-container` runs a container: `el1linux/run.py` starts the Sentry with an EROFS image as the root file system (`el1linux/mkerofs.py` makes one from a directory or from a `docker export` tar file), sends the start command, and waits for the application. The `macos-port/prototype` branch has this probe as `runsc/el1host` and the platform as `pkg/sentry/platform/el1`, and `runsc --platform=el1` uses them. New work on the two goes there; the patch file here does not have the later changes of the platform. |
| 14 | `filewrite-hang` | Why did a file write of the host layer not return? Not a probe of Hypervisor.framework: the program has no VM. On macOS 26.6.2, `pwrite` to a file from a `MAP_SHARED` mapping of the same file does not return if one 16 KiB page is in the source and in the range that the write changes. The process then cannot end, also not with `SIGKILL`, until the Mac starts again. `make run-filewrite-hang` runs the two modes that return (`near`, `disjoint`). `out/filewrite-hang samepage` shows the problem and leaves such a process. The host layer and the Sentry on macOS thus do host file I/O through a buffer of their own. |

`probe.c`, `probe.h`, `vectors.S` and `guest_loops.S` are shared: VM setup,
timing, and the guest code.

## KVM counterpart

`kvm/` has the KVM version of probe 1, to compare HVF with KVM on an arm64
Linux host. It needs read and write access to `/dev/kvm`.

```
cd tools/hvf-probe/kvm
make run              # CPU=n pins the probe to CPU n
```
