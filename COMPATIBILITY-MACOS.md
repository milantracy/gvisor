# Compatibility of gVisor on macOS (experimental)

This document lists the container images that we ran with `runsc` on macOS,
and the results. It also lists the differences from Docker that you must
know to run an image.

Read the [security model](SECURITY-MACOS.md) first. Do not run untrusted
code.

## Test setup

| Item | Value |
|---|---|
| Date | 2026-12-31 |
| Branch | `macos-port/hvf` (the Sentry inside the virtual machine) |
| Mac | Apple M2 Max, 12 CPUs, 64 GB memory |
| macOS | 26.6.2 |
| Network | `--network=sandbox` (the default) |
| Root filesystem | `docker export` of the image, as a directory (`rootfs/`). For `postgres`, as a tar file (see [File owners](#file-owners)) |
| Capabilities | The default capabilities of Docker (see [Capabilities](#capabilities)) |

All images are `linux/arm64`. The client of each server test runs in the
same container, because `runsc` on macOS cannot accept connections from the
Mac yet. The application has 4 KiB pages, as on most Linux arm64 systems.

## Results

| Image | Test | Result |
|---|---|---|
| `alpine:3.20` | `apk update`, `apk add curl jq git`, HTTPS request with `curl` | Pass. In 2 of 29 runs, `apk` printed `ca-certificates trigger: script exited with error 127` and the other steps passed. The cause is not known |
| `python:3.13-slim` | `pip install numpy pandas requests`; numpy linear algebra, pandas, HTTPS with `requests`, `sqlite3`, `ssl`, `multiprocessing` with 4 processes | Pass |
| `python:3.13-slim` | `ThreadingHTTPServer` with 32 client threads, 3000 requests | Pass |
| `node:22-slim` | `npm install express`; Express server, `worker_threads`, `crypto`, `zlib`, HTTPS with `fetch` | Pass |
| `golang:1.23-alpine` | `go get` of a module, `go build`, a program with 1000 goroutines and HTTPS, `go vet`, `go test strings sort` | Pass |
| `nginx:alpine` | Start `nginx`, 200 requests with `curl` | Pass |
| `redis:alpine` | `redis-server`, `redis-benchmark` (SET, GET, 50000 requests) | Pass. 64700 to 70000 SET and 106800 to 120200 GET requests/s in 3 runs |
| `postgres:16-alpine` | `initdb`, `pg_ctl start`, SQL with 100000 rows, `pgbench` (4 clients, 10 s), `pg_ctl stop -m fast` | Pass. 12200 transactions/s in 1 run, no failed transactions |

The numbers are from a few runs on a Mac that also did other work.

Also tested:

-   An interactive shell on a terminal (window size, line editing).
-   `create`, `start`, `exec` (also of a program that fails), `ps`, `kill`,
    `wait` and `delete`.
-   A bind mount that the application writes: files, directories, rename,
    symbolic links, a file of 64 MiB with the same checksum on the Mac,
    `fsync`, a shared mapping with `msync`, a SQLite database in WAL mode,
    and a second, read-only mount of the same directory.
-   An access to a mapped page after the file became shorter: the
    application gets `SIGBUS`.

-   A sandbox with three containers (`alpine`, `python`, `redis`): each
    has its own files, they share the network, and one can stop without
    an effect on the others.
-   `--network=none`: only loopback.
-   300 starts of an `alpine` container with one HTTP request each, one
    after the other: no failures, 38 s.

Not tested on this branch: `debian`, `busybox` and `hello-world` (they
passed with the earlier design).

## System call tests

We ran all 266 binaries of the gVisor system call tests
(`//test/syscalls/linux`, the tests of `test/syscalls/BUILD`) on macOS. The
scripts and the setup are in
[`test/syscalls/macos`](test/syscalls/macos/README.md).

| Item | Value |
|---|---|
| Date | 2027-01-01 |
| Test binaries | Built from the source of this branch, for Linux `arm64` |
| Network | `--network=none` |
| Binaries | 266: 251 with no failure, 3 with failures, 7 with no cases on `arm64`, 5 not run |
| Cases | 15575 |
| Pass | 15221 |
| Fail | 8 |
| Skip | 346 (the tests skip these cases on gVisor, or on this platform) |

The failures:

-   `memory_accounting_test` (1 case) and `cgroup2_test` (2 cases:
    `MemoryCurrent`, `MemoryIsChargedToNearestAncestorWithController`):
    the memory use that the Sentry reports is zero. The Sentry asks the
    host how much of its memory file is in use, and the host program
    always gives zero. Thus `AnonPages` in `/proc/meminfo` and
    `memory.current` of a cgroup are zero in a container.
-   `affinity_test` (5 cases): `AffinityTest.NewThread` makes the CPU mask
    of the process smaller, and the cases after it need more than one CPU.
    A sandbox has 4 CPUs. The 5 cases pass if `NewThread` does not run.

Not run: `bind_external_test`, `connect_external_test`,
`pipe_external_test`, `host_pty_test` and `vfio_pci_device_test`. They need
sockets, pipes, a terminal or a device of the host that the Linux test
runner makes, and the macOS script does not make them.

The setup is the same as the Linux test runner (`//test/runner`), with
these differences:

-   All cases of a binary run in one sandbox, as with `one_sandbox = True`.
    The tests that `test/syscalls/BUILD` gives `one_sandbox = False` run
    one case in each sandbox.
-   Only `--network=none`, and only the default root overlay. The other
    variants of each test (for example with `add_overlay`, `fuse`,
    host network or save and restore) do not run.
-   Of the runner options for one test, `add_host_random`, `iouring`,
    `nftables` and the cgroup version are there. The options that add
    files of the host are not.
-   The platform capabilities in `GVISOR_PLATFORM_SUPPORT` are those of
    the `kvm` platform.

| Binary | Pass | Skip | Fail |
|---|---|---|---|
| `32bit_test` | 0 | 0 | 0 |
| `accept_bind_stream_test` | 4 | 0 | 0 |
| `accept_bind_test` | 248 | 0 | 0 |
| `access_test` | 19 | 0 | 0 |
| `affinity_test` | 9 | 0 | 5 |
| `aio_test` | 18 | 0 | 0 |
| `alarm_test` | 5 | 0 | 0 |
| `arch_prctl_test` | 0 | 0 | 0 |
| `bad_test` | 2 | 0 | 0 |
| `bind_external_test` | not run: needs files of the host | | |
| `bind_test` | 96 | 0 | 0 |
| `bridge_test` | 9 | 0 | 0 |
| `brk_test` | 1 | 0 | 0 |
| `capabilities_test` | 14 | 0 | 0 |
| `cgroup2_ebpf_test` | 39 | 0 | 0 |
| `cgroup2_test` | 86 | 0 | 2 |
| `cgroup2_transfer_test` | 2 | 0 | 0 |
| `cgroup_test` | 59 | 0 | 0 |
| `chdir_test` | 4 | 0 | 0 |
| `chmod_test` | 19 | 0 | 0 |
| `chown_test` | 30 | 0 | 0 |
| `chroot_test` | 11 | 1 | 0 |
| `clock_getres_test` | 1 | 0 | 0 |
| `clock_gettime_test` | 10 | 0 | 0 |
| `clock_nanosleep_test` | 17 | 0 | 0 |
| `close_range_test` | 14 | 0 | 0 |
| `concurrency_test` | 3 | 0 | 0 |
| `connect_external_test` | not run: needs files of the host | | |
| `copy_file_range_test` | 25 | 0 | 0 |
| `creat_test` | 3 | 0 | 0 |
| `deleted_test` | 5 | 0 | 0 |
| `dev_test` | 16 | 1 | 0 |
| `dup_test` | 11 | 0 | 0 |
| `epoll_test` | 37 | 0 | 0 |
| `eventfd_test` | 11 | 0 | 0 |
| `exceptions_test` | 1 | 0 | 0 |
| `exec_binary_test` | 47 | 2 | 0 |
| `exec_test` | 79 | 0 | 0 |
| `exit_test` | 6 | 0 | 0 |
| `fadvise64_test` | 4 | 0 | 0 |
| `fallocate_test` | 11 | 0 | 0 |
| `fault_test` | 2 | 0 | 0 |
| `fchdir_test` | 5 | 0 | 0 |
| `fcntl_test` | 97 | 0 | 0 |
| `fifo_test` | 7 | 0 | 0 |
| `flock_test` | 34 | 0 | 0 |
| `fork_test` | 24 | 0 | 0 |
| `fpsig_fork_test` | 1 | 0 | 0 |
| `fpsig_mut_test` | 0 | 0 | 0 |
| `fpsig_nested_test` | 1 | 0 | 0 |
| `fpstate_stop_test` | 0 | 0 | 0 |
| `fsync_test` | 6 | 0 | 0 |
| `fuse_test` | 30 | 2 | 0 |
| `futex_test` | 69 | 0 | 0 |
| `getcpu_host_test` | 2 | 0 | 0 |
| `getcpu_test` | 2 | 0 | 0 |
| `getdents_test` | 23 | 0 | 0 |
| `getrandom_test` | 3 | 0 | 0 |
| `getrusage_test` | 5 | 0 | 0 |
| `host_pty_test` | not run: needs files of the host | | |
| `inotify_test` | 85 | 1 | 0 |
| `ioctl_test` | 41 | 1 | 0 |
| `iouring_test` | 29 | 0 | 0 |
| `ip6tables_test` | 22 | 0 | 0 |
| `iptables_test` | 38 | 0 | 0 |
| `itimer_test` | 4 | 0 | 0 |
| `kcov_test` | 0 | 6 | 0 |
| `keys_test` | 31 | 0 | 0 |
| `kill_test` | 13 | 0 | 0 |
| `landlock_v1_fuse_test` | 8 | 0 | 0 |
| `landlock_v1_selftests_test` | 106 | 0 | 0 |
| `landlock_v1_test` | 120 | 0 | 0 |
| `landlock_v2_test` | 239 | 0 | 0 |
| `landlock_v3_test` | 83 | 1 | 0 |
| `landlock_v4_test` | 0 | 5 | 0 |
| `landlock_v5_test` | 0 | 2 | 0 |
| `landlock_v6_test` | 0 | 4 | 0 |
| `link_test` | 27 | 0 | 0 |
| `lseek_test` | 23 | 0 | 0 |
| `madvise_test` | 19 | 0 | 0 |
| `membarrier_test` | 1 | 3 | 0 |
| `memfd_test` | 22 | 0 | 0 |
| `memory_accounting_test` | 0 | 0 | 1 |
| `mempolicy_test` | 11 | 0 | 0 |
| `mincore_test` | 5 | 0 | 0 |
| `mkdir_test` | 7 | 0 | 0 |
| `mknod_test` | 13 | 0 | 0 |
| `mlock_test` | 20 | 0 | 0 |
| `mmap_eternal_test` | 1 | 0 | 0 |
| `mmap_test` | 120 | 0 | 0 |
| `mount_fd_test` | 68 | 0 | 0 |
| `mount_test` | 146 | 0 | 0 |
| `mq_test` | 21 | 0 | 0 |
| `mremap_test` | 36 | 0 | 0 |
| `msgqueue_test` | 36 | 0 | 0 |
| `msync_test` | 110 | 0 | 0 |
| `munmap_test` | 3 | 0 | 0 |
| `network_namespace_test` | 10 | 1 | 0 |
| `open_create_test` | 18 | 0 | 0 |
| `open_test` | 42 | 1 | 0 |
| `openat2_test` | 50 | 0 | 0 |
| `overlay_test` | 86 | 3 | 0 |
| `packet_mmap_test` | 17 | 0 | 0 |
| `packet_socket_dgram_test` | 11 | 4 | 0 |
| `packet_socket_raw_test` | 32 | 2 | 0 |
| `packet_socket_test` | 19 | 2 | 0 |
| `partial_bad_buffer_test` | 20 | 0 | 0 |
| `pause_test` | 1 | 0 | 0 |
| `personality_test` | 10 | 0 | 0 |
| `pidfd_test` | 39 | 0 | 0 |
| `ping_socket_test` | 37 | 0 | 0 |
| `pipe_external_test` | not run: needs files of the host | | |
| `pipe_test` | 156 | 4 | 0 |
| `pivot_root_test` | 18 | 1 | 0 |
| `pointer_auth_test` | 0 | 2 | 0 |
| `poll_test` | 25 | 0 | 0 |
| `posix_acl_test` | 99 | 12 | 0 |
| `ppoll_test` | 9 | 0 | 0 |
| `prctl_setuid_test` | 6 | 0 | 0 |
| `prctl_test` | 13 | 0 | 0 |
| `pread64_test` | 12 | 0 | 0 |
| `preadv2_test` | 10 | 0 | 0 |
| `preadv_test` | 2 | 0 | 0 |
| `priority_test` | 21 | 0 | 0 |
| `proc_isolated_test` | 3 | 0 | 0 |
| `proc_keys_test` | 3 | 0 | 0 |
| `proc_net_tcp_test` | 10 | 0 | 0 |
| `proc_net_test` | 45 | 1 | 0 |
| `proc_net_udp_test` | 7 | 0 | 0 |
| `proc_net_unix_test` | 9 | 0 | 0 |
| `proc_pid_coredump_test` | 5 | 0 | 0 |
| `proc_pid_oomscore_test` | 4 | 0 | 0 |
| `proc_pid_smaps_test` | 7 | 0 | 0 |
| `proc_pid_uid_gid_map_test` | 22 | 0 | 0 |
| `proc_test` | 169 | 0 | 0 |
| `process_vm_read_write_test` | 51 | 0 | 0 |
| `processes_test` | 8 | 0 | 0 |
| `pselect_test` | 11 | 0 | 0 |
| `ptrace_test` | 36 | 0 | 0 |
| `pty_root_test` | 1 | 0 | 0 |
| `pty_test` | 125 | 1 | 0 |
| `pwrite64_test` | 11 | 0 | 0 |
| `pwritev2_test` | 11 | 0 | 0 |
| `raw_socket_hdrincl_test` | 15 | 0 | 0 |
| `raw_socket_icmp_test` | 17 | 3 | 0 |
| `raw_socket_test` | 155 | 0 | 0 |
| `read_test` | 8 | 0 | 0 |
| `readahead_test` | 8 | 0 | 0 |
| `readv_socket_test` | 23 | 0 | 0 |
| `readv_test` | 32 | 0 | 0 |
| `rename_test` | 59 | 0 | 0 |
| `rlimits_test` | 7 | 0 | 0 |
| `rseq_test` | 0 | 13 | 0 |
| `rtsignal_test` | 4 | 0 | 0 |
| `sched_test` | 17 | 0 | 0 |
| `sched_yield_test` | 1 | 0 | 0 |
| `seccomp_test` | 24 | 3 | 0 |
| `select_test` | 9 | 0 | 0 |
| `semaphore_test` | 30 | 0 | 0 |
| `sendfile_socket_test` | 6 | 0 | 0 |
| `sendfile_test` | 22 | 0 | 0 |
| `setgid_test` | 21 | 0 | 0 |
| `setns_test` | 16 | 1 | 0 |
| `shm_test` | 27 | 0 | 0 |
| `sigaction_test` | 10 | 0 | 0 |
| `sigaltstack_test` | 5 | 0 | 0 |
| `signalfd_test` | 19 | 0 | 0 |
| `sigprocmask_test` | 11 | 0 | 0 |
| `sigreturn_test` | 1 | 0 | 0 |
| `sigstop_test` | 5 | 0 | 0 |
| `sigtimedwait_test` | 11 | 0 | 0 |
| `socket_abstract_non_blocking_test` | 18 | 0 | 0 |
| `socket_abstract_test` | 1486 | 14 | 0 |
| `socket_bind_to_device_distribution_test` | 16 | 0 | 0 |
| `socket_bind_to_device_sequence_test` | 42 | 0 | 0 |
| `socket_bind_to_device_test` | 16 | 0 | 0 |
| `socket_blocking_ip_test` | 12 | 0 | 0 |
| `socket_blocking_local_test` | 18 | 0 | 0 |
| `socket_capability_test` | 2 | 0 | 0 |
| `socket_data_transfer_stress_test` | 3 | 0 | 0 |
| `socket_domain_non_blocking_test` | 18 | 0 | 0 |
| `socket_domain_test` | 636 | 0 | 0 |
| `socket_filesystem_non_blocking_test` | 18 | 0 | 0 |
| `socket_filesystem_test` | 1486 | 14 | 0 |
| `socket_inet_loopback_isolated_test` | 166 | 0 | 0 |
| `socket_inet_loopback_nogotsan_test` | 6 | 2 | 0 |
| `socket_inet_loopback_test` | 596 | 6 | 0 |
| `socket_ip_tcp_generic_loopback_test` | 830 | 0 | 0 |
| `socket_ip_tcp_loopback_non_blocking_test` | 24 | 0 | 0 |
| `socket_ip_tcp_loopback_test` | 318 | 0 | 0 |
| `socket_ip_tcp_udp_generic_loopback_test` | 24 | 0 | 0 |
| `socket_ip_udp_loopback_non_blocking_test` | 12 | 0 | 0 |
| `socket_ip_udp_loopback_test` | 548 | 4 | 0 |
| `socket_ip_unbound_netlink_test` | 4 | 0 | 0 |
| `socket_ip_unbound_test` | 84 | 0 | 0 |
| `socket_ipv4_datagram_based_socket_unbound_loopback_test` | 64 | 32 | 0 |
| `socket_ipv4_udp_unbound_external_networking_test` | 0 | 40 | 0 |
| `socket_ipv4_udp_unbound_loopback_netlink_test` | 4 | 0 | 0 |
| `socket_ipv4_udp_unbound_loopback_nogotsan_test` | 4 | 0 | 0 |
| `socket_ipv4_udp_unbound_loopback_test` | 92 | 0 | 0 |
| `socket_ipv6_udp_unbound_external_networking_test` | 0 | 10 | 0 |
| `socket_ipv6_udp_unbound_loopback_netlink_test` | 2 | 0 | 0 |
| `socket_ipv6_udp_unbound_loopback_test` | 4 | 0 | 0 |
| `socket_ipv6_unbound_test` | 17 | 0 | 0 |
| `socket_netdevice_test` | 16 | 0 | 0 |
| `socket_netlink_netfilter_test` | 272 | 0 | 0 |
| `socket_netlink_route_test` | 131 | 6 | 0 |
| `socket_netlink_test` | 12 | 0 | 0 |
| `socket_netlink_uevent_test` | 3 | 0 | 0 |
| `socket_non_stream_blocking_local_test` | 25 | 0 | 0 |
| `socket_non_stream_blocking_udp_test` | 8 | 0 | 0 |
| `socket_stream_blocking_local_test` | 24 | 6 | 0 |
| `socket_stream_blocking_tcp_test` | 48 | 12 | 0 |
| `socket_stream_local_test` | 84 | 0 | 0 |
| `socket_stream_nonblock_local_test` | 6 | 0 | 0 |
| `socket_stress_test` | 30 | 0 | 0 |
| `socket_test` | 10 | 0 | 0 |
| `socket_unix_dgram_local_test` | 648 | 24 | 0 |
| `socket_unix_dgram_non_blocking_test` | 6 | 0 | 0 |
| `socket_unix_pair_test` | 875 | 74 | 0 |
| `socket_unix_seqpacket_local_test` | 348 | 0 | 0 |
| `socket_unix_stream_listener_close_test` | 2 | 0 | 0 |
| `socket_unix_stream_test` | 216 | 0 | 0 |
| `socket_unix_unbound_abstract_test` | 58 | 2 | 0 |
| `socket_unix_unbound_dgram_test` | 56 | 0 | 0 |
| `socket_unix_unbound_filesystem_test` | 18 | 0 | 0 |
| `socket_unix_unbound_seqpacket_test` | 16 | 0 | 0 |
| `socket_unix_unbound_stream_test` | 208 | 0 | 0 |
| `socketopt_test` | 0 | 0 | 0 |
| `splice_test` | 29 | 0 | 0 |
| `stat_test` | 61 | 0 | 0 |
| `stat_times_test` | 12 | 0 | 0 |
| `statfs_test` | 9 | 0 | 0 |
| `sticky_test` | 6 | 0 | 0 |
| `symlink_test` | 33 | 0 | 0 |
| `sync_file_range_test` | 4 | 0 | 0 |
| `sync_test` | 5 | 0 | 0 |
| `sysfs_cpu_topology_test` | 4 | 0 | 0 |
| `sysinfo_test` | 10 | 0 | 0 |
| `syslog_test` | 2 | 0 | 0 |
| `sysret_test` | 3 | 0 | 0 |
| `tcp_socket_test` | 194 | 4 | 0 |
| `tgkill_test` | 3 | 0 | 0 |
| `time_test` | 0 | 0 | 0 |
| `timerfd_test` | 28 | 0 | 0 |
| `timers_test` | 15 | 0 | 0 |
| `tkill_test` | 3 | 0 | 0 |
| `truncate_test` | 16 | 0 | 0 |
| `tuntap_hostinet_test` | 0 | 1 | 0 |
| `tuntap_test` | 34 | 1 | 0 |
| `udp_bind_test` | 10 | 2 | 0 |
| `udp_raw_socket_test` | 2 | 0 | 0 |
| `udp_socket_test` | 159 | 5 | 0 |
| `uidgid_test` | 26 | 0 | 0 |
| `uname_test` | 4 | 0 | 0 |
| `unlink_test` | 22 | 1 | 0 |
| `unshare_test` | 5 | 0 | 0 |
| `utimes_test` | 16 | 0 | 0 |
| `vdso_clock_gettime_test` | 3 | 0 | 0 |
| `vdso_test` | 1 | 0 | 0 |
| `vfio_pci_device_test` | not run: needs files of the host | | |
| `vfork_test` | 4 | 0 | 0 |
| `vsyscall_test` | 0 | 0 | 0 |
| `wait_test` | 66 | 0 | 0 |
| `write_test` | 35 | 1 | 0 |
| `xattr_test` | 48 | 2 | 0 |

## Problems found and fixed

The tests found these problems in the macOS port. All of them are fixed.

| Problem | Effect |
|---|---|
| macOS does not return from a write to a file from a shared mapping of the same file (see the [security model](SECURITY-MACOS.md#a-macos-problem-with-file-writes)). | The sandbox process could not be stopped. |
| The host program dropped a control message that fits only without its padding, and failed on a message with no data. | The Sentry got no files from the gofer on its fast channel. `mmap` of a file of a bind mount failed with `ENODEV`. |
| The host program stopped at an access to a page of a host file mapping after the end of the file. | `redis` and `nginx` did not start. An application could stop its sandbox. |
| On macOS, `shutdown` of a Unix socket fails after the peer closed. | `runsc exec` of a program that ended quickly stopped the sandbox. |
| The host program had no `fsync`. | `fsync` on a bind mount failed with `ENOSYS`. |
| The host program sent one datagram for each I/O vector. | TCP connections through the network proxy timed out. |
| `kqueue` of macOS does not take some character devices, for example `/dev/random`. | `epoll` on such a device of the host failed with `EINVAL`. |
| The host program did not set "top byte ignore" for application addresses. Linux sets it. | An access through a pointer with a tag in its top byte did not end. |
| A read of an ID register (`MRS`, for example of `MIDR_EL1`) by the application was not emulated. Linux emulates it. | numpy and Node.js did not start. |

## Differences from Docker

These items are not bugs in gVisor. Docker does them for you; with `runsc`
you must do them yourself.

### DNS

`docker export` writes an empty `/etc/resolv.conf`. Docker writes this file
when the container starts. Write it yourself before you run the container:

```bash
echo "nameserver 10.0.2.2" > rootfs/etc/resolv.conf
```

The network proxy sends all DNS requests to the DNS server of the Mac, so
any address is correct.

### Capabilities

`runsc spec` gives the container only three capabilities
(`CAP_AUDIT_WRITE`, `CAP_KILL`, `CAP_NET_BIND_SERVICE`). Docker gives more.
Without them, some images fail. For example, `nginx` fails with
`chown(...) failed (1: Operation not permitted)`. To get the capabilities of
Docker, set `process.capabilities` in `config.json` to:

```
CAP_CHOWN CAP_DAC_OVERRIDE CAP_FSETID CAP_FOWNER CAP_MKNOD CAP_NET_RAW
CAP_SETGID CAP_SETUID CAP_SETFCAP CAP_SETPCAP CAP_NET_BIND_SERVICE
CAP_SYS_CHROOT CAP_KILL CAP_AUDIT_WRITE
```

### Writable root filesystem

`runsc spec` makes the root filesystem read-only (`"readonly": true`).
Docker makes it writable. Set `root.readonly` to `false` in `config.json`
for images that write files, for example `apk add` or `pip install`.

Changes go to a layer in memory and are lost when the container stops.

### File owners

On macOS, `tar` cannot keep the owners of the files when you are not root.
After `docker export | tar -x`, the files belong to you, and the container
sees them as owned by `root`. `tar` can also remove mode bits, for example
the setgid and sticky bits.

Most images work. Images that need files owned by other users do not work.
For example, PostgreSQL fails with
`could not create lock file "/var/run/postgresql/.s.PGSQL.5432.lock": Permission denied`.

To keep the owners, give the image to `runsc` as a tar file. The Sentry then
makes the files in memory, with the owners and modes of the tar file:

1.  Export the image, and change the names in the tar file to start with
    `./`, as the Sentry needs:

    ```python
    # tarfix.py IN OUT
    import sys, tarfile
    with tarfile.open(sys.argv[1], "r|") as tin, tarfile.open(sys.argv[2], "w|", format=tarfile.PAX_FORMAT) as tout:
        root = tarfile.TarInfo("./")
        root.type, root.mode = tarfile.DIRTYPE, 0o755
        tout.addfile(root)
        for m in tin:
            name = m.name.lstrip("/")
            if name in ("", "."):
                continue
            m.name = "./" + name
            if m.islnk():
                m.linkname = "./" + m.linkname.lstrip("/")
            tout.addfile(m, tin.extractfile(m) if m.isreg() else None)
    ```

    ```bash
    docker export $(docker create postgres:16-alpine) > raw.tar
    python3 tarfix.py raw.tar image.tar
    mkdir -m 0755 rootfs        # Empty.
    ```

2.  In `config.json`, add the annotation
    `"dev.gvisor.tar.rootfs.upper": "/full/path/to/image.tar"`.

3.  Run with `runsc --allow-rootfs-tar-annotation ... run`.

The Sentry keeps all of the files of the image in memory. A large image
uses as much memory as its size.

### Ports

`runsc` on macOS has no port forwarding. A server in the container cannot
get connections from the Mac. Programs in the same container can connect to
it.

## Performance

No benchmarks with statistics are done for this branch. See the request
rates in [Results](#results). A system call of the application does not
leave the virtual machine. A system call of the Sentry to the host stops
the virtual machine.

Memory, measured on 2026-12-31 with a Python program that takes 4 GiB and
then frees it: the sandbox process had 4229 MiB, and 159 MiB after the
free. macOS showed 4 GiB more memory as reusable. The first access to
3 GiB of new memory takes about 1 s.

With the default listen backlog of 5, the result of the Python HTTP server
test changes by whole seconds from run to run, because connection attempts
are dropped and sent again. Use a backlog of 128 to compare.

## Not tested

-   `amd64` images. They do not run on macOS: the VM can run only `arm64`
    code.
-   Images that need a GPU, `--network=host`, or checkpoint and restore.
    These features are not available on macOS.
