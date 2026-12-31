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
"""Runs a container: the Linux Sentry on el1linux, with an application.

The script does the work of `runsc run` for one container. It starts the
Sentry with an OCI spec, an EROFS image as the root file system (with an
overlay in memory, and no gofer), and pipes for the standard files. Then it
sends the start command to the control server of the Sentry, and waits for
the application.

Usage: run.py EL1LINUX SENTRY OUTDIR IMAGE [--env K=V]... ARG...
Environment: RUN_TIMEOUT (seconds, default 60), RUN_TRACE=1 (print the
system calls of the Sentry), RUN_STRACE=1 (the Sentry logs the system calls
of the application).
"""

import collections
import fcntl
import json
import os
import socket
import subprocess
import sys
import threading
import time


def call(sock, method, arg):
    """Makes one call to the control server of the Sentry."""
    sock.sendall(json.dumps({"method": method, "arg": arg}).encode())
    data = b""
    while True:
        part = sock.recv(65536)
        if not part:
            raise RuntimeError("%s: the Sentry closed the connection" % method)
        data += part
        try:
            reply = json.loads(data)
            break
        except ValueError:
            continue
    if not reply.get("success"):
        raise RuntimeError("%s: %s" % (method, reply.get("err")))
    return reply.get("result")


def pump(fd, out):
    while True:
        data = os.read(fd, 65536)
        if not data:
            return
        out.write(data)
        out.flush()


def main():
    probe, sentry, out, image = sys.argv[1:5]
    args = sys.argv[5:]
    env = ["PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin", "HOME=/"]
    while args and args[0] == "--env":
        env.append(args[1])
        args = args[2:]
    timeout = float(os.environ.get("RUN_TIMEOUT", "60"))
    os.makedirs(out + "/bundle/rootfs", exist_ok=True)
    with open(out + "/bundle/config.json", "w") as f:
        json.dump({
            "ociVersion": "1.0.0",
            "process": {"user": {"uid": 0, "gid": 0}, "args": args, "env": env, "cwd": "/"},
            "root": {"path": "rootfs", "readonly": False},
            "hostname": "el1",
            "linux": {},
        }, f)
    path = out + "/control.sock"
    if os.path.exists(path):
        os.unlink(path)
    ctl = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
    ctl.bind(path)
    ctl.listen(8)
    # The Sentry gets these files with these numbers. Move the files of
    # this script out of that range first.
    def high(fd):
        new = fcntl.fcntl(fd, fcntl.F_DUPFD_CLOEXEC, 100)
        os.close(fd)
        return new
    stdin_r, stdin_w = map(high, os.pipe())
    stdout_r, stdout_w = map(high, os.pipe())
    stderr_r, stderr_w = map(high, os.pipe())
    spec = high(os.open(out + "/bundle/config.json", os.O_RDONLY))
    root = high(os.open(image, os.O_RDONLY))
    ctl_fd = high(os.dup(ctl.fileno()))
    files = {3: spec, 4: ctl_fd, 5: root, 6: stdin_r, 7: stdout_w, 8: stderr_w}
    for num, fd in files.items():
        os.dup2(fd, num, inheritable=True)
        os.close(fd)
    cmd = [
        probe, sentry, "--debug", "--debug-log=/dev/stderr", "--directfs=false",
        "--platform=el1", "--network=none", "--overlay2=root:memory",
    ]
    if os.environ.get("RUN_STRACE"):
        cmd += ["--strace"]
    cmd += [
        "boot", "--bundle=" + out + "/bundle", "--spec-fd=3", "--controller-fd=4",
        "--io-fds=5", "--gofer-mount-confs=erofs:memory", "--stdio-fds=6,7,8", "el1",
    ]
    trace = out + "/run.trace"
    log = open(out + "/run.log", "wb")
    p = subprocess.Popen(cmd, stdin=subprocess.DEVNULL, stdout=log, stderr=log, pass_fds=tuple(files),
                         env=dict(os.environ, EL1_TRACE=trace))
    for num in files:
        if num != 4:
            os.close(num)
    os.close(stdin_w)
    pumps = [threading.Thread(target=pump, args=(stdout_r, sys.stdout.buffer), daemon=True),
             threading.Thread(target=pump, args=(stderr_r, sys.stderr.buffer), daemon=True)]
    for t in pumps:
        t.start()

    status = None
    error = None

    def control():
        nonlocal status, error
        try:
            c = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
            c.connect(path)
            # The loopback interface, as runsc gives it with --network=none.
            call(c, "containerManager.SetNetworkArgs", {"LoopbackLinks": [{
                "Name": "lo",
                "Addresses": ["127.0.0.1/8", "::1/128"],
                "Routes": [{"Destination": "127.0.0.0/8", "Gateway": "", "MTU": 0},
                           {"Destination": "::1/128", "Gateway": "", "MTU": 0}],
            }]})
            call(c, "containerManager.StartRoot", {"CID": "el1"})
            status = call(c, "containerManager.Wait", "el1")
        except Exception as e:  # pylint: disable=broad-except
            error = e

    t = threading.Thread(target=control, daemon=True)
    t.start()
    deadline = time.monotonic() + timeout
    while t.is_alive() and p.poll() is None and time.monotonic() < deadline:
        t.join(0.05)
    t.join(1)
    if t.is_alive():
        error = "the Sentry stopped" if p.poll() is not None else "no result after %g s" % timeout
    p.terminate()
    try:
        p.wait(10)
    except subprocess.TimeoutExpired:
        p.kill()
    for t in pumps:
        t.join(2)
    log.close()
    if os.environ.get("RUN_TRACE") and os.path.exists(trace):
        counts = collections.Counter(l.split()[1] for l in open(trace) if l.startswith("sys "))
        print("system calls of the Sentry (number: count): " +
              " ".join("%s:%d" % kv for kv in counts.most_common()), file=sys.stderr)
    if error is not None:
        print("run.py: %s; see %s/run.log" % (error, out), file=sys.stderr)
        sys.exit(125)
    # A wait status of Linux.
    code = (status >> 8) & 0xff if status & 0x7f == 0 else 128 + (status & 0x7f)
    print("run.py: the application stopped with exit status %d" % code, file=sys.stderr)
    sys.exit(code)


if __name__ == "__main__":
    main()
