# hvffuzz

`hvffuzz` is a test of `gvisor_hvf_host`. It is a Linux program that runs in
the virtual machine in the place of the Sentry, and makes system calls with
bad arguments, as a Sentry that an attacker controls can do. The calls can
stop `hvffuzz`. They must not cause an error in `gvisor_hvf_host`.

Build, on the Mac:

```bash
bazelisk build //runsc/hvfhost:gvisor_hvf_host
bazelisk build --config=hvf //runsc/hvfhost/hvffuzz
```

Copy the two files out of the Bazel output directories, then run 500 seeds
from seed 1, 8 at a time:

```bash
runsc/hvfhost/hvffuzz/run.py gvisor_hvf_host hvffuzz /tmp/hvffuzz 1 500 8
```

`gvisor_hvf_host` confines itself, so `hvffuzz` cannot open a file of the
Mac by path. `run.py` gives each run four open files: a file to read and
write, the same file to read only, a directory and `/dev/null`.

`run.py` prints each seed with a host error, and keeps the output of that
run in the work directory. A host error is a signal that stops
`gvisor_hvf_host`, or a panic or a fatal error of its Go runtime. `timeout`
is not a host error: `hvffuzz` can stop its own threads. To see the calls of
one seed, run it with `HVF_TRACE=FILE` in the environment.

`run.py` also finds the reports of the race detector of Go, if the host
program has it. The Bazel toolchain cannot link Hypervisor.framework into a
build with the race detector, so that build needs the Go tool and the SDK of
the Mac: `go build -race -ldflags '-extldflags "-framework Hypervisor"'`,
then `codesign` with `pkg/hvf/entitle/hypervisor.entitlements`.
