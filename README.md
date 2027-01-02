![gVisor](g3doc/logo.png)

# gVisor on macOS (experimental)

> **Security:** gVisor on macOS does not have all of the protection layers
> of gVisor on Linux. Read the [security model](SECURITY-MACOS.md) before
> you use it.

**This is an experimental branch.** It runs `runsc`, the gVisor OCI runtime,
natively on macOS on Apple Silicon. It is a prototype: it is not part of a
gVisor release, it is not reviewed upstream, and it is not supported. Do not
use it to run untrusted code yet.

For gVisor itself, see the [upstream repository](https://github.com/google/gvisor)
and [gvisor.dev](https://gvisor.dev).

## How it works

`runsc` on macOS has the same process model as on Linux, and the Sentry
runs as it does with the KVM platform:

-   The Sentry (the gVisor kernel) runs inside a virtual machine of
    Hypervisor.framework, at EL1. The application runs at EL0 of the same
    virtual machine. A system call of the application goes to the Sentry
    and does not leave the virtual machine. All memory of the Sentry is
    memory of the virtual machine. This is the `hvf` platform
    (`pkg/sentry/platform/hvf`).
-   The Sentry is the Linux build of the gVisor Sentry, not a macOS
    program.
-   `gvisor_hvf_host` (`runsc/hvfhost`) is a macOS program, in Go. It makes
    the virtual machine, loads the Sentry, and does the Linux system calls
    of the Sentry on macOS. `pkg/hvf` has its calls of
    Hypervisor.framework.
-   The gofer serves the root filesystem and the bind mounts of the container
    to the Sentry, over lisafs.
-   `runsc-netgofer` is the network proxy for `--network=sandbox`.
-   Seatbelt (`sandbox_init`) profiles confine `gvisor_hvf_host`, the gofer
    and the network proxy, in place of seccomp, namespaces and `pivot_root`.

`runsc` needs no root and no developer account. `gvisor_hvf_host` is signed
at build time with the `com.apple.security.hypervisor` entitlement.

An earlier design, with the Sentry as a macOS process outside the virtual
machine, is on the branch `macos-port/hvf-legacy`.

## Requirements

-   A Mac with Apple Silicon and macOS 14.4 or later. Tested on macOS 26.6.
-   The command line tools of Xcode (`xcode-select --install`), and lld to
    link the Linux vDSO: `brew install lld`.
-   [Bazelisk](https://github.com/bazelbuild/bazelisk):
    `brew install bazelisk`.
-   Docker, only to get container images. Images must be `arm64`, which is
    the default on Apple Silicon.

## Quick start

This follows the
[OCI quick start](https://gvisor.dev/docs/user_guide/quick_start/oci/) of
gVisor. The difference on macOS: no `sudo`. The default `--root` is
`$TMPDIR/runsc`, a directory of your user.

### Build `runsc`

`runsc` looks for the other programs in `gvisor-bin/` next to itself. The
Sentry is a Linux binary, so its build has the `hvf` configuration. In the
root of this repository:

```bash
bazelisk build //runsc:runsc //runsc/cmd/netgofer:runsc-netgofer //runsc/hvfhost:gvisor_hvf_host
bazelisk build --config=hvf //runsc/cmd/sentry:gvisor_sentry_hvf

mkdir -p ~/runsc-mac/gvisor-bin
rm -f ~/runsc-mac/runsc ~/runsc-mac/gvisor-bin/*
cp "$(bazelisk cquery --output=files //runsc:runsc 2>/dev/null)" ~/runsc-mac/
cp "$(bazelisk cquery --output=files //runsc/cmd/netgofer:runsc-netgofer 2>/dev/null)" ~/runsc-mac/gvisor-bin/
cp "$(bazelisk cquery --output=files //runsc/hvfhost:gvisor_hvf_host 2>/dev/null)" ~/runsc-mac/gvisor-bin/
cp "$(bazelisk cquery --config=hvf --output=files //runsc/cmd/sentry:gvisor_sentry_hvf 2>/dev/null)" ~/runsc-mac/gvisor-bin/gvisor_sentry
chmod -R u+w ~/runsc-mac
export PATH=~/runsc-mac:$PATH
```

Remove the old files before you copy new ones, as the commands above do.
macOS stops a signed program whose file was written again in place.

### Run an OCI container

Make a bundle with the root filesystem of the `hello-world` image:

```bash
mkdir bundle
cd bundle
mkdir -m 0755 rootfs
docker export $(docker create hello-world) | tar -xf - -C rootfs
```

Make an OCI spec that runs `/hello`, and run the container:

```bash
runsc spec -- /hello
runsc run hello
```

You see "Hello from Docker!".

### Run `dmesg`

`hello-world` has only `/hello`. For `dmesg`, use the `busybox` image:

```bash
cd ..
mkdir -p busybox/rootfs
cd busybox
docker export $(docker create busybox) | tar -xf - -C rootfs
runsc spec -- dmesg
runsc run busybox
```

The output is the gVisor kernel log:

```
[   0.000000] Starting gVisor...
[   0.335682] Daemonizing children...
...
[   2.622120] Ready!
```

### Run a shell

```bash
rm config.json
runsc spec -- sh
sed -i '' 's/"process": {/"process": {"terminal": true,/' config.json
echo "nameserver 10.0.2.2" > rootfs/etc/resolv.conf
runsc run shell
```

`docker export` writes an empty `/etc/resolv.conf`, so the `echo` line
gives the container a DNS server (see
[Compatibility](COMPATIBILITY-MACOS.md#dns)).

The shell is interactive (line editing, window size, Ctrl-C). Try `uname -a`,
`ps` and `wget -qO- http://example.com`. `exit 3` makes `runsc` exit with
status 3.

`"terminal": true` gives the shell a controlling terminal, so job control
works. Without it, `sh` prints "can't access tty; job control turned off".
As on Linux, `runsc spec` does not set it.

### The container lifecycle

The other OCI commands work as on Linux. Make the container run a long
process, and then manage it:

```bash
rm config.json
runsc spec -- sh -c 'while true; do sleep 1; done'

runsc create --bundle . c1
runsc start c1
runsc list
runsc ps c1
runsc exec c1 sh -c 'echo hi; exit 7'; echo $?   # 7
runsc exec c1 sh          # interactive shell in the sandbox
runsc wait c1 &           # prints {"id":"c1","exitStatus":137} after the kill
runsc kill c1 KILL
runsc delete c1
```

As on Linux, start `wait` before the container exits: when the sandbox is
gone, `wait` cannot get its exit status.

## Compatibility

These images work on macOS: `alpine`, `debian`, `python` (with `pip`,
numpy and pandas), `node` (with `npm` and Express), `golang`, `nginx`,
`redis` and `postgres`. Some images need more setup than with Docker: DNS,
capabilities, a writable root filesystem, and the file owners of the image.

All 266 gVisor system call test binaries were tried on macOS, with one
network setup (`--network=none`): about 15500 test cases run, and 8 fail. The
memory use that a container reports is zero.

See [the compatibility list](COMPATIBILITY-MACOS.md) for the images that we
tried, the system call tests, the results, and the setup that each image
needs.

## Defaults and flags

Three flags have other defaults on macOS, the only values that work there:
`--platform=hvf`, `--directfs=false` and `--ignore-cgroups=true`. The
default `--root` is `$XDG_RUNTIME_DIR/runsc` if `XDG_RUNTIME_DIR` is set,
and `$TMPDIR/runsc` if not.

-   `--debug --debug-log=/tmp/runsc/` writes one log for each process
    (`runsc`, Sentry, gofer, network proxy).
-   `--network=none` gives the container only a loopback interface.
    `--network=sandbox` (the default) gives it TCP, UDP and DNS through
    `runsc-netgofer`.

## Known limits

-   The virtual machine has 16 GiB of memory for the Sentry and the
    application. Memory that the application frees goes back to macOS
    when the Sentry frees it in ranges of 1 MiB or more. Smaller ranges
    stay with the sandbox for the next use. Activity Monitor can show
    more memory for the sandbox process than it has: macOS counts a page
    two times when the virtual machine and `gvisor_hvf_host` used it.
-   `gvisor_hvf_host` is new code that has had no review.

## Not supported on macOS yet

-   Checkpoint and restore.
-   `--network=host` and `--network-proxy-path`.
-   cgroups and resource limits.
-   Device gofers, ID-mapped mounts, `nvproxy`, TPU and RDMA.
-   `amd64` images.
-   Docker and containerd as the caller of `runsc`. Their daemons on a Mac
    run in a Linux VM and cannot start a macOS program. `runsc` runs OCI
    bundles directly, as in the quick start.

In the guest, `tty` prints "not a tty" on a terminal. `runsc` on Linux does
the same: the terminal has no path in the guest.

## License

Apache 2.0. See [LICENSE](LICENSE).
