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
"""Runs hvffuzz in gvisor_hvf_host for many seeds, and reports host errors.

Usage: run.py HOST HVFFUZZ WORKDIR FIRST_SEED COUNT [JOBS]

HOST is a build of gvisor_hvf_host, best with the race detector of Go.
The host program confines itself with its Seatbelt profile before hvffuzz
runs, so hvffuzz cannot open a file, use the network or start a program.

A run is an error of the host program if a signal stopped it, if the Go
runtime of the host program stopped it (a panic or a fatal error), or if
the race detector wrote a report. Another exit of the host program with a
status is not an error: hvffuzz can stop itself, for example when it
removes its own memory.
"""

import collections
import concurrent.futures
import os
import re
import subprocess
import sys
import threading

HOST, FUZZ, WORK = (os.path.abspath(p) for p in sys.argv[1:4])
FIRST, COUNT = int(sys.argv[4]), int(sys.argv[5])
JOBS = int(sys.argv[6]) if len(sys.argv) > 6 else 4
# The time of the calls of one run, and the limit for the run.
MILLISECONDS, LIMIT = 3000, 15

# A panic or a fatal error of the Go runtime of the host program: the stack
# has a function of its packages. hvffuzz is a Go program also, but its
# package is main. The last pattern is a report of the race detector.
REPORT = re.compile(rb"gvisor\.dev/gvisor/(?:runsc/hvfhost|pkg/hvf|pkg/seatbelt)\.|WARNING: DATA RACE")
# The part of the output of a run that is kept.
KEEP = 1 << 20


def one(seed):
    env = dict(os.environ, GORACE="halt_on_error=1")
    cmd = [HOST, FUZZ, str(seed), str(MILLISECONDS), "4"]
    # Files of the host for hvffuzz, which cannot open a file by path: a
    # file to read and write, the same file to read only, a directory and
    # a device.
    path = os.path.join(WORK, "file-%d" % seed)
    with open(path, "wb") as f:
        f.write(os.urandom(1 << 16))
    files = [os.open(path, os.O_RDWR), os.open(path, os.O_RDONLY),
             os.open(WORK, os.O_RDONLY), os.open("/dev/null", os.O_RDWR)]
    # The output is a pipe: hvffuzz writes much to it, and can also change
    # the size of a file.
    p = subprocess.Popen(cmd, cwd=WORK, env=env, stdin=subprocess.DEVNULL, stdout=subprocess.DEVNULL,
                         stderr=subprocess.PIPE, pass_fds=files)
    for fd in files:
        os.close(fd)
    timer = threading.Timer(LIMIT, p.kill)
    timer.start()
    head, tail, report = b"", b"", None
    while True:
        chunk = p.stderr.read(1 << 16)
        if not chunk:
            break
        if len(head) < KEEP:
            head += chunk
        # A report can be in two chunks.
        tail = (tail + chunk)[-(1 << 17):]
        m = REPORT.search(tail)
        if m and report is None:
            report = tail[m.start():].split(b"\n")[0]
    rc = p.wait()
    os.remove(path)
    timed_out = not timer.is_alive()
    timer.cancel()
    if timed_out:
        return seed, "timeout", ""
    if rc < 0 or report is not None:
        with open(os.path.join(WORK, "seed-%d.stderr" % seed), "wb") as f:
            f.write(head + b"\n[...]\n" + tail)
        return (seed, "ERROR signal %d" % -rc if rc < 0 else "ERROR report",
                (report or b"").decode(errors="replace")[:300])
    return seed, "exit %d" % rc, ""


def main():
    os.makedirs(WORK, exist_ok=True)
    kinds = collections.Counter()
    with concurrent.futures.ThreadPoolExecutor(JOBS) as ex:
        for seed, kind, line in ex.map(one, range(FIRST, FIRST + COUNT)):
            kinds[kind.split(" signal")[0] if kind.startswith("ERROR") else kind] += 1
            if kind.startswith("ERROR") or kind == "timeout":
                print("seed %d: %s %s" % (seed, kind, line), flush=True)
    print(dict(kinds))
    return 1 if any(k.startswith("ERROR") for k in kinds) else 0


if __name__ == "__main__":
    sys.exit(main())
