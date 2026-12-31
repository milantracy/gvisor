# hvffuzz

`hvffuzz` is a test of `gvisor_hvf_host`. It is a Linux program that runs in
the virtual machine in the place of the Sentry, and makes system calls with
bad arguments, as a Sentry that an attacker controls can do. The calls can
stop `hvffuzz`. They must not cause an error in `gvisor_hvf_host`.

Build, on the Mac:

```bash
bazelisk build //runsc/hvfhost:gvisor_hvf_host_ubsan
bazelisk build --config=hvf //runsc/hvfhost/hvffuzz
```

Copy the two files out of the Bazel output directories, then run 500 seeds
from seed 1, 8 at a time:

```bash
runsc/hvfhost/hvffuzz/run.py gvisor_hvf_host_ubsan hvffuzz /tmp/hvffuzz 1 500 8
```

`run.py` prints each seed with a host error, and keeps the output of that
run in the work directory. `timeout` is not a host error: `hvffuzz` can
stop its own threads. To see the calls of one seed, run it with
`HVF_TRACE=FILE` in the environment.

The address sanitizer of Apple clang 17 does not start on macOS 26.6, so the
host build has the undefined behavior sanitizer and stack protectors only,
and `run.py` adds Guard Malloc for heap errors.
