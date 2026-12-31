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

`runsc` on macOS has the same process model as on Linux:

-   The Sentry (the gVisor kernel) runs in its own process. It uses the new
    `hvf` platform: the application runs at EL0 in a virtual machine of
    Hypervisor.framework, and the Sentry handles its system calls on the host.
-   The gofer serves the root filesystem and the bind mounts of the container
    to the Sentry, over lisafs.
-   `runsc-netgofer` is the network proxy for `--network=sandbox`.
-   Seatbelt (`sandbox_init`) profiles confine the Sentry, the gofer and the
    network proxy, in place of seccomp, namespaces and `pivot_root`.

`runsc` needs no root and no developer account. The Sentry binary is signed
at build time with the `com.apple.security.hypervisor` entitlement.

A second platform, `el1`, puts the Sentry inside the virtual machine, as
the KVM platform does on Linux. See
[The Sentry inside the virtual machine](#the-sentry-inside-the-virtual-machine).

## Requirements

-   A Mac with Apple Silicon. Tested on macOS 26.6.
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

`runsc` looks for the Sentry and the network proxy in `gvisor-bin/` next to
itself. In the root of this repository:

```bash
bazelisk build //runsc:runsc //runsc/cmd/sentry:gvisor_sentry_hvf //runsc/cmd/netgofer:runsc-netgofer

mkdir -p ~/runsc-mac/gvisor-bin
for f in $(bazelisk cquery --output=files '//runsc:runsc + //runsc/cmd/sentry:gvisor_sentry_hvf + //runsc/cmd/netgofer:runsc-netgofer' 2>/dev/null); do
  case $f in
    */runsc) cp -f "$f" ~/runsc-mac/ ;;
    *)       cp -f "$f" ~/runsc-mac/gvisor-bin/ ;;
  esac
done
chmod -R u+w ~/runsc-mac
export PATH=~/runsc-mac:$PATH
```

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
runsc run shell
```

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

## The Sentry inside the virtual machine

With `--platform=el1`, the Sentry runs inside the virtual machine, at EL1.
The application runs at EL0 of the same virtual machine. A system call of
the application goes to the Sentry and does not leave the virtual machine.
This is how the KVM platform of gVisor works on Linux. All memory of the
Sentry is memory of the virtual machine.

The parts:

-   The Sentry is the Linux build of the gVisor Sentry
    (`gvisor_sentry_el1`), with the `el1` platform
    (`pkg/sentry/platform/el1`).
-   `gvisor_el1_host` (`runsc/el1host`) is a macOS program. It makes the
    virtual machine, loads the Sentry, and does the Linux system calls of
    the Sentry on macOS. It confines itself with a Seatbelt profile when
    the Sentry installs its system call filter.
-   The gofer, the network proxy and `runsc` are the same as for `hvf`.

Build and install the two more binaries. The Sentry is a Linux binary, so
its build has the `el1` configuration:

```bash
bazelisk build //runsc/el1host:gvisor_el1_host
bazelisk build --config=el1 //runsc/cmd/sentry:gvisor_sentry_el1

rm -f ~/runsc-mac/gvisor-bin/gvisor_el1_host ~/runsc-mac/gvisor-bin/gvisor_sentry_el1
cp "$(bazelisk cquery --output=files //runsc/el1host:gvisor_el1_host 2>/dev/null)" ~/runsc-mac/gvisor-bin/
cp "$(bazelisk cquery --config=el1 --output=files //runsc/cmd/sentry:gvisor_sentry_el1 2>/dev/null)" ~/runsc-mac/gvisor-bin/
chmod -R u+w ~/runsc-mac
```

Remove an old `gvisor_el1_host` before you copy a new one. macOS stops a
signed program whose file was written again in place.

Then give the flag to each `runsc` command:

```bash
runsc --platform=el1 run c1
runsc --platform=el1 exec c1 ps
```

`el1` is newer than `hvf` and has had less testing. It needs macOS 14.4 or
later. Known problems:

-   The virtual machine has 16 GiB of memory for the Sentry and the
    application, and does not give memory back to macOS before the sandbox
    stops.
-   One time in the tests, before a change that is in this branch, the
    host program stopped in a file write in the macOS kernel and could not
    be stopped (see the [security model](SECURITY-MACOS.md)).

## Compatibility

These images work on macOS: `alpine`, `debian`, `python` (with `pip`,
numpy and pandas), `node` (with `npm` and Express), `golang`, `nginx`,
`redis` and `postgres`. Some images need more setup than with Docker: DNS,
capabilities, a writable root filesystem, and the file owners of the image.

60 of the gVisor system call test binaries (about 3100 test cases) run on
macOS, with no failures.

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

## Not supported on macOS yet

-   Checkpoint and restore.
-   `--network=host` and `--network-proxy-path`.
-   cgroups and resource limits.
-   Device gofers, ID-mapped mounts, `nvproxy`, TPU and RDMA.
-   `amd64` images.

In the guest, `tty` prints "not a tty" on a terminal. `runsc` on Linux does
the same: the terminal has no path in the guest.

## License

Apache 2.0. See [LICENSE](LICENSE).
