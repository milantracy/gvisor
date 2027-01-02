# Security model of gVisor on macOS (experimental)

This document compares the security of this experimental macOS branch with
gVisor on Linux. Read it before you use the branch.

## Summary

-   **Do not use this branch to run untrusted code.**
-   The first layer of protection is the same as on Linux. The application
    cannot use the host kernel. It can only use the gVisor kernel (the
    Sentry).
-   The layers after the first two layers are weaker than on Linux. On
    Linux, an attacker who controls the Sentry must also defeat seccomp,
    namespaces and an unprivileged user. On macOS, the attacker must defeat
    a new Go program (`gvisor_hvf_host`) or Hypervisor.framework, and then
    one Seatbelt profile. That program runs as your user.
-   The code has had one security review, by AI agents, and a first fuzz
    test. No security engineer has reviewed it.

## Words in this document

| Word | Meaning |
|---|---|
| Application | The program in the container. gVisor does not trust it. |
| Sentry | The gVisor kernel. It runs the system calls of the application. |
| Gofer | A process that gives the Sentry access to the files of the container. |
| Network proxy | On macOS, the `runsc-netgofer` process. It connects the network of the container to the host network. |
| Host | The computer that runs gVisor: Linux, or macOS. |
| Host kernel | The kernel of the host: Linux, or XNU on macOS. |
| seccomp | A Linux feature. It limits the system calls that a process can make. |
| Namespaces | A Linux feature. It gives a process its own, empty view of files, processes and network. |
| Seatbelt | A macOS feature (`sandbox_init`). It limits the operations that a process can do, for example file access or network access. |
| Hypervisor.framework | A macOS feature. It runs code in a virtual machine (VM). |
| Host program | On macOS, the `gvisor_hvf_host` process. It makes the VM, and does the Linux system calls of the Sentry on macOS. |
| EL0, EL1 | Exception levels of the processor in the VM. EL0 is for applications. EL1 is for a kernel. |
| Escape | An attack that gets more access to the host than gVisor gives. |

## The layers of protection

gVisor uses layers. To escape, an attacker must defeat each layer. The
table compares each layer on Linux and on macOS.

| Layer | Linux | macOS | Result |
|---|---|---|---|
| 1. Application to host kernel | The application cannot make system calls to the host kernel. The platform (systrap or KVM) sends each system call to the Sentry. | The application runs at EL0 and the Sentry at EL1 of the same Hypervisor.framework VM. A system call of the application goes to the Sentry and does not leave the VM. The page tables of the VM keep the memory of the Sentry from the application, as with KVM on Linux. | **Same as KVM** |
| 2. The Sentry | The Sentry is written in Go, a memory-safe language. It does not give the application access to the host kernel. | The same Sentry: the Linux build, with a platform of about 1300 lines for the VM. | **Same** |
| 3. Sentry to host kernel | seccomp lets the Sentry use only about 70 system calls, many with limits on their arguments. Most of the host kernel is not available to the Sentry. | The Sentry is in the VM. It cannot make XNU system calls. It asks the host program for each Linux system call, and the host program does about 100 of them. The system call filter of the Sentry (seccomp) has no function. The host program is new Go code. Go checks the bounds of its accesses to the memory of the VM, but the program also gives addresses in that memory to XNU with package `unsafe`, and Go does not check that code. An attacker who controls the Sentry must find a bug in the host program or in Hypervisor.framework. | **Different, and not reviewed** |
| 4. User and namespaces | The Sentry runs as an unprivileged user, in empty namespaces, with no capabilities, and with an empty root directory. | The host program runs as your user. There are no namespaces. Only Seatbelt stops it. The profile of the host program has an allow-list of XNU system calls, Mach traps and kernel MIG routines: 66 system calls and 12 Mach traps. But XNU does not ask Seatbelt about some system calls (for example `ioctl` and `close`), so the list cannot deny those. The list has no limits on arguments, and Apple does not document this feature. | **Weaker** |
| 5. Files | A separate gofer process gives access to files. It has its own seccomp filter. It sees only the files of the container. | A separate gofer process gives access to files. Its Seatbelt profile lets it use only the directories of the container, and a private temporary directory. It runs as your user. | **Almost the same** |
| 6. Network | The network stack is in the Sentry. The host side is in its own network namespace. | The network stack is in the Sentry. The Sentry has no network access. The network proxy makes the connections. Its Seatbelt profile lets it make only outgoing connections. It cannot connect to the addresses of the Mac (`localhost` and the addresses of the network interfaces). | **Almost the same** |
| 7. Resource limits | cgroups limit memory, CPU and the number of processes. | There are no limits. A container can use all of the memory and CPU of the Mac. | **Weaker** |
| 8. Review and tests | Many years of security review, fuzzing and tests. | New code. One security review by AI agents, none by a security engineer. Only a first fuzz test of the host program. The gVisor system call tests run on macOS in one setup only, with 8 failures (see [Compatibility](COMPATIBILITY-MACOS.md#system-call-tests)). | **Weaker** |

## What an attacker must do

On Linux:

1.  Find a bug in the Sentry, and use it to control the Sentry.
2.  Find a bug in one of the few host system calls that seccomp allows.
3.  Defeat the namespaces and the unprivileged user.

On macOS:

1.  Find a bug in the Sentry, and use it to control the Sentry. This is as
    difficult as on Linux. The attacker then controls the kernel of the VM,
    and nothing of the host.
2.  Find a bug in the host program or in Hypervisor.framework, and use it
    to control the host program. The host program reads its input (system
    call arguments, memory addresses) from the Sentry.
3.  Find a bug in XNU or in Seatbelt. The host program can use the XNU
    calls in its allow-list, and the calls that XNU does not let Seatbelt
    deny. This is more of the host kernel than the Sentry has on Linux.
4.  After step 3, the attacker has the access of your user account: your
    files, your keys and your network.

## Processes and their limits on macOS

All of the processes run as your user. None of them needs root.

| Process | Seatbelt profile |
|---|---|
| Host program (`gvisor-bin/gvisor_hvf_host`), with the Sentry (`gvisor-bin/gvisor_sentry`) in its VM | Denies all operations by default. Allows only reading the metadata (for example the size) of the files that it has open and of the directories that the gofer serves. It cannot open files by path, and it has no network access. It allows only the XNU system calls, Mach traps and kernel MIG routines in a list (`runsc/hvfhost/calls_darwin_arm64.go`). The host program applies the profile to itself before it runs the first instruction of the Sentry. If it cannot apply the profile, it stops. Only the variable `HVF_NO_CONFINE` in the environment of the host program turns the profile off, for tests without `runsc`; `runsc` does not give this variable to the host program. |
| Gofer (`runsc gofer`) | Denies all operations by default. Allows reading the directories of the container, and writing the read-write mounts. Allows a private temporary directory. |
| Network proxy (`gvisor-bin/runsc-netgofer`) | Denies all operations by default. Allows only outgoing IP connections, but not to the addresses of the Mac. The proxy also refuses link-local, multicast and broadcast destinations, as the proxy on Linux does. Other computers on the local network are available, as on Linux. |
| `runsc` | Not confined. It runs only the commands that you give it. It does not run the application. |

## Known limits of Seatbelt

-   Seatbelt does not check all operations. For example, it does not check
    terminal `ioctl` calls, also when the profile denies all operations by
    default.
-   Seatbelt checks some operations by path. For a file that is open only
    for writing, `fstat` is checked against the path of the file. Because of
    this, `runsc exec` sends output that goes to a file through a pipe.
-   Seatbelt cannot deny all system calls. XNU asks Seatbelt only about
    the system calls that are not in a fixed set of the kernel. For
    example, a profile cannot deny `ioctl`, `close`, `openat` or `kill`.
    Other rules of the profile stop most of these: `openat` cannot open a
    file, and `kill` cannot send a signal to another process.
-   A profile cannot deny a socket of the network (`socket` with
    `AF_INET`). It denies the use of the socket: `connect`, `bind` and
    `sendto`.
-   Apple does not document the Seatbelt profile language. It can change in
    a new version of macOS.

## Other differences

-   The host program has the `com.apple.security.hypervisor` entitlement.
    It needs this entitlement to make VMs. A host program that an attacker
    controls can also make VMs. This does not give access to more of the
    host.
-   The VM has 16 GiB of memory. There is no lower limit for one
    sandbox.
-   macOS can ask for permission (TCC) when the gofer opens files in
    `~/Desktop`, `~/Documents` or `~/Downloads`. If you do not give
    permission, the container cannot use these files.
-   Checkpoint and restore, host network (`--network=host`) and device
    access are not available on macOS. They are not part of the security
    model.

## An earlier design

The branch `macos-port/hvf-legacy` has an earlier design: the Sentry was a
macOS process, and only the application ran in the VM. In that design a
Sentry that an attacker controls is at once a macOS process with all of XNU
available, and only Seatbelt stops it. In the design of this branch, the
attacker must first get out of the VM.

## A macOS problem with file writes

macOS 26.6.2 has this problem: a process writes to a file, and the source
of the write is a shared mapping of the same file. If one 16 KiB page is in
the source and also in the range that the write changes, the write does not
return. The process cannot end, also not with `SIGKILL`, until the Mac
starts again. It uses no memory and no CPU then. The process needs no
special rights. A small program shows it (`tools/hvf-probe/filewrite-hang.c`
on the `macos-port/probe` branch).

An application in a container could cause this in the host program: it
wrote to a file from a mapping of the same file. Now the host program does
all reads and writes of regular host files through a buffer of its own, so
the memory of a file mapping is never the buffer of a host read or write.
`test/syscalls/macos/selfwrite.py` is the test.

The gofer reads and writes the files of the container with the memory of
its channel to the Sentry as the buffer. That memory is not a mapping of
those files.

## Possible improvements

These items can make the macOS layers stronger. They are not done.

1.  **Make the host program safe.** It is a Go program, as the Sentry
    is, so an index outside a table or outside the memory of the virtual
    machine stops the program. The files with a name that ends in
    `_unsafe.go` do not have this protection: they call XNU and
    Hypervisor.framework, and they make the addresses that XNU reads and
    writes for the Sentry. Review the program, these files first. A first
    fuzz test is there (`runsc/hvfhost/hvffuzz`): a program in the place
    of the Sentry makes system calls with bad arguments. 400 runs with
    the race detector of Go found no error. The test makes its arguments
    at random, so it does not go deep.
    The profile of the host program has an allow-list of XNU calls. The
    list has no limits on the arguments of the calls. Seatbelt has
    filters for some arguments (for example the `ioctl` command); these
    are not used yet.
2.  **Run the host program and the gofer as a different user.** This needs a new
    user account on the Mac, which needs administrator access one time.
    Then an escape does not get the access of your user account.
3.  **Limit resources.** The host program can limit the memory of the VM. `setrlimit` can limit the number of files and
    processes.
4.  **Review and test.** Run the gVisor system call tests on macOS in all
    their variants, not only one. Do a security review of the host program and of
    the `hvf` platform before they go into gVisor.

## How to report a problem

This branch is not part of gVisor. Do not send problems with this branch to
the gVisor security team. Open an issue in
[milantracy/gvisor](https://github.com/milantracy/gvisor) instead. For
problems with gVisor itself, see [SECURITY.md](SECURITY.md).
