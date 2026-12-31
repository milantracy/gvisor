#!/usr/bin/env python3
# Copyright 2026 The gVisor Authors.
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.
"""Starts the Linux Sentry on el1linux, as `runsc boot` starts it.

The Sentry gets an OCI spec as file 3 and a listening socket for its control
server as file 4. The script stops the Sentry after SECONDS, and prints the
names of the system calls that the Sentry made.

Usage: boot.py EL1LINUX SENTRY OUTDIR [SECONDS]
"""

import collections
import json
import os
import re
import socket
import subprocess
import sys

# Linux arm64 system call numbers of the calls that the Sentry makes.
NAMES = {
    17: "getcwd", 19: "eventfd2", 20: "epoll_create1", 21: "epoll_ctl",
    22: "epoll_pwait", 23: "dup", 24: "dup3", 25: "fcntl", 29: "ioctl",
    46: "ftruncate", 47: "fallocate", 48: "faccessat", 56: "openat",
    57: "close", 59: "pipe2", 61: "getdents64", 62: "lseek", 63: "read",
    64: "write", 65: "readv", 66: "writev", 67: "pread64", 68: "pwrite64",
    73: "ppoll", 78: "readlinkat", 79: "newfstatat", 80: "fstat",
    90: "capget", 91: "capset", 93: "exit", 94: "exit_group", 98: "futex",
    99: "set_robust_list", 101: "nanosleep", 113: "clock_gettime",
    123: "sched_getaffinity", 124: "sched_yield", 129: "kill", 131: "tgkill",
    132: "sigaltstack", 134: "rt_sigaction", 135: "rt_sigprocmask",
    139: "rt_sigreturn", 160: "uname", 163: "getrlimit", 166: "umask",
    167: "prctl", 172: "getpid", 173: "getppid", 174: "getuid",
    175: "geteuid", 176: "getgid", 177: "getegid", 178: "gettid",
    198: "socket", 200: "bind", 201: "listen", 202: "accept", 203: "connect",
    211: "sendmsg", 212: "recvmsg", 215: "munmap", 220: "clone",
    221: "execve", 222: "mmap", 226: "mprotect", 233: "madvise",
    242: "accept4", 261: "prlimit64", 277: "seccomp", 278: "getrandom",
    279: "memfd_create", 283: "membarrier", 291: "statx",
}


def main():
    probe, sentry, out = sys.argv[1:4]
    seconds = float(sys.argv[4]) if len(sys.argv) > 4 else 5
    os.makedirs(out + "/bundle/rootfs", exist_ok=True)
    with open(out + "/bundle/config.json", "w") as f:
        json.dump({
            "ociVersion": "1.0.0",
            "process": {"user": {"uid": 0, "gid": 0}, "args": ["/bin/true"], "cwd": "/"},
            "root": {"path": "rootfs", "readonly": True},
            "linux": {},
        }, f)
    spec = os.open(out + "/bundle/config.json", os.O_RDONLY)
    path = out + "/control.sock"
    if os.path.exists(path):
        os.unlink(path)
    ctl = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
    ctl.bind(path)
    ctl.listen(8)
    os.dup2(spec, 3, inheritable=True)
    os.dup2(ctl.fileno(), 4, inheritable=True)
    trace = out + "/boot.trace"
    args = [
        probe, sentry, "--debug", "--debug-log=/dev/stderr", "--directfs=false",
        "--platform=el1", "boot", "--bundle=" + out + "/bundle", "--spec-fd=3",
        "--controller-fd=4", "el1",
    ]
    with open(out + "/boot.log", "w") as log:
        try:
            r = subprocess.run(args, stdout=log, stderr=log, stdin=subprocess.DEVNULL,
                               pass_fds=(3, 4), env=dict(os.environ, EL1_TRACE=trace),
                               timeout=seconds)
            print("The Sentry stopped with exit status %d. See %s/boot.log." % (r.returncode, out))
        except subprocess.TimeoutExpired:
            print("The Sentry was in operation after %g s." % seconds)

    with open(out + "/boot.log", errors="replace") as log:
        for line in log:
            if re.search(r"Platform:|loader created|control server started|CalibratedClock|FATAL|^panic", line):
                print("  " + line.rstrip()[:160])
    used, missing = collections.Counter(), collections.Counter()
    with open(trace) as f:
        for line in f:
            m = re.match(r"\[\d+\] syscall (\d+)\(.*= (-?\d+)$", line)
            if m:
                name = NAMES.get(int(m.group(1)), m.group(1))
                used[name] += 1
                if m.group(2) == "-38":
                    missing[name] += 1
    print("%d different system calls: %s" % (len(used), ", ".join("%s (%d)" % kv for kv in used.most_common())))
    print("not implemented in the probe: %s" % (", ".join("%s (%d)" % kv for kv in missing.items()) or "none"))


if __name__ == "__main__":
    main()
