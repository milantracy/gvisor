# System call tests on macOS

These scripts run the gVisor system call tests (`//test/syscalls/linux`)
with `runsc` on macOS, on the `hvf` platform. They do not use the Bazel test
runner (`//test/runner`), which runs only on Linux.

The results are in [COMPATIBILITY-MACOS.md](../../../COMPATIBILITY-MACOS.md).

## What the scripts do

-   `mkrootfs.sh OUT [LIST]` builds tests for Linux arm64, in the Docker
    build container of `make`. `LIST` is a file with test names (default:
    `subset.txt`, 60 tests), or `all` for all tests of
    `test/syscalls/BUILD`. `OUT/tests.txt` gets the names. Then it makes `OUT/rootfs`: the
    `ubuntu:22.04` image, with the runfiles of the tests in `/runfiles`. The
    tests are linked against the glibc of the build container, which is
    also Ubuntu 22.04.
-   `run.py RUNSC ROOTFS OUTDIR TEST...` runs each test binary in its own
    sandbox, and writes `OUTDIR/results.json` and a log for each binary in
    `OUTDIR/logs`. If a binary does not finish, the script runs each case
    that has no result in its own sandbox.

The sandbox is the same as the sandbox of `//test/runner` where the
runner's options apply on macOS:

-   The same OCI spec as `testutil.NewSpecWithArgs`: all capabilities, the
    same host name and domain name, a writable root, and a `tmpfs` at `/tmp`.
-   The same `runsc` flags: `--allow-suid`, `--net-raw`,
    `--allow-packet-socket-write`, `--watchdog-action=panic`,
    `--landlock=enabled`, `--in-sandbox-cgroup`, and `--iouring` and
    `--TESTONLY-nftables` for the tests that have them in
    `test/syscalls/BUILD`.
-   A `cgroup` mount at `/sys/fs/cgroup`.
-   The same environment: `TEST_ON_GVISOR=hvf`, `GVISOR_NETWORK=none`, and
    the platform capabilities of the `kvm` platform in
    `GVISOR_PLATFORM_SUPPORT`.
-   One case in each sandbox for the tests with `one_sandbox = False`.

Differences from `//test/runner`:

-   Only `--network=none`, and only the default root overlay.
-   The variants of `syscall_test` (for example `add_overlay`, `fuse`) do
    not run.
-   The tests that need files of the host (`add_host_uds`,
    `add_host_connector`, `add_host_fifo`, `add_host_tty`, VFIO) fail: the
    script does not make the files.

## Run the tests

In the root of the repository, on the Mac:

```bash
test/syscalls/macos/mkrootfs.sh /tmp/sct all
cd /tmp/sct
JOBS=6 ~/path/to/repo/test/syscalls/macos/run.py ~/runsc-mac/runsc rootfs out \
    $(cat tests.txt)
```

`mkrootfs.sh` needs Docker. For all tests, it needs about 8 GB of disk
space in Docker and 2 GB for the root filesystem.

`selfwrite.py` is a test for one macOS problem (see "A macOS problem with
file writes" in [SECURITY-MACOS.md](../../../SECURITY-MACOS.md)). Run it
with `python3` in a container of a Python image, with a writable root. If
the Sentry has the problem, the sandbox process stays until the Mac starts
again.
