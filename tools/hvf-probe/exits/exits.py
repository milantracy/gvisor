#!/usr/bin/env python3
"""exits.py: counts application system calls and Sentry host system calls.

For each workload it starts an idle sandbox, then runs the workload with
"runsc exec" and reports the change of:
  - the counters of the measurement build of the hvf platform (HVFSTATS
    lines in the Sentry log), and
  - the host system call counters of the Sentry process (proc_pidinfo).

Usage: exits.py RUNSC_DIR IMG_DIR OUT_DIR [workload ...]
"""
import ctypes, glob, json, os, re, subprocess, sys, time

RUNSC_DIR, IMG_DIR, OUT = sys.argv[1:4]
ONLY = sys.argv[4:]
RUNSC = os.path.join(RUNSC_DIR, "runsc")
ROOT = os.path.join(OUT, "root")
STRACE = os.environ.get("STRACE") == "1"

libproc = ctypes.CDLL("/usr/lib/libproc.dylib", use_errno=True)

class TaskInfo(ctypes.Structure):
    _fields_ = [(n, ctypes.c_uint64) for n in (
        "virtual_size", "resident_size", "total_user", "total_system",
        "threads_user", "threads_system")] + [(n, ctypes.c_int32) for n in (
        "policy", "faults", "pageins", "cow_faults", "messages_sent",
        "messages_received", "syscalls_mach", "syscalls_unix", "csw",
        "threadnum", "numrunning", "priority")]

def host(pid):
    ti = TaskInfo()
    n = libproc.proc_pidinfo(pid, 4, 0, ctypes.byref(ti), ctypes.sizeof(ti))
    if n != ctypes.sizeof(ti):
        raise OSError(ctypes.get_errno(), "proc_pidinfo")
    # CPU times are in Mach time units: 125/3 ns on Apple silicon.
    return {"mach": ti.syscalls_mach, "unix": ti.syscalls_unix, "csw": ti.csw,
            "cpu_ns": (ti.total_user + ti.total_system) * 125 // 3,
            "faults": ti.faults, "threads": ti.threadnum}

def hvfstats(logdir):
    last = None
    for f in glob.glob(os.path.join(logdir, "*")):
        with open(f, errors="replace") as fh:
            for line in fh:
                i = line.find("HVFSTATS ")
                if i >= 0:
                    d = dict(kv.split("=") for kv in line[i + 9:].split())
                    d = {k: int(v) for k, v in d.items()}
                    if last is None or d["t"] > last["t"]:
                        last = d
    return last or {}

def snap(pid, logdir):
    time.sleep(0.3)
    return {"host": host(pid), "hvf": hvfstats(logdir), "wall": time.time()}

def delta(a, b):
    return {k: {x: b[k][x] - a[k].get(x, 0) for x in b[k]} for k in ("host", "hvf")}

def runsc(*args, **kw):
    return subprocess.run([RUNSC, "--root=" + ROOT] + list(args), **kw)

def strace_counts(logdir):
    names = {}
    pat = re.compile(r"\] \S+ X (\w+)\(")
    for f in glob.glob(os.path.join(logdir, "*")):
        with open(f, errors="replace") as fh:
            for line in fh:
                m = pat.search(line)
                if m:
                    names[m.group(1)] = names.get(m.group(1), 0) + 1
    return names

def measure(name, image, cmd, setup=None):
    b = os.path.join(OUT, "b-" + name)
    logdir = os.path.join(b, "logs")
    subprocess.run(["rm", "-rf", b]); os.makedirs(logdir)
    rootfs = os.path.join(IMG_DIR, image, "rootfs")
    wl = os.path.join(rootfs, "wl")
    os.makedirs(wl, exist_ok=True)
    for f in glob.glob(os.path.join(os.path.dirname(os.path.abspath(__file__)), "wl", "*")):
        subprocess.run(["cp", f, wl], check=True)
    subprocess.run([RUNSC, "spec", "--", "/bin/sleep", "1000000"], cwd=b, check=True)
    c = json.load(open(os.path.join(b, "config.json")))
    env = json.load(open(os.path.join(IMG_DIR, image, "env.json"))) or []
    c["process"]["env"] = env + ["HOME=/root"]
    c["process"]["terminal"] = False
    c["root"] = {"path": rootfs, "readonly": False}
    caps = ["CAP_" + x for x in "CHOWN DAC_OVERRIDE FSETID FOWNER MKNOD NET_RAW SETGID SETUID SETFCAP SETPCAP NET_BIND_SERVICE SYS_CHROOT KILL AUDIT_WRITE".split()]
    c["process"]["capabilities"] = {k: caps for k in ("bounding", "effective", "permitted")}
    json.dump(c, open(os.path.join(b, "config.json"), "w"), indent=1)
    cid = "ex-%s-%d" % (name, os.getpid())
    flags = ["--network=sandbox", "--debug-log=" + logdir + "/"]
    if STRACE:
        flags += ["--debug", "--strace"]
    res = {"name": name, "image": image, "cmd": cmd}
    try:
        runsc(*flags, "create", "--bundle", b, cid, check=True, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
        runsc(*flags, "start", cid, check=True)
        st = json.loads(runsc("state", cid, capture_output=True, check=True).stdout)
        pid = st["pid"]
        res["sentry"] = subprocess.run(["ps", "-o", "comm=", "-p", str(pid)], capture_output=True, text=True).stdout.strip()
        if setup:
            r = runsc(*flags, "exec", cid, "/bin/sh", "-c", setup, capture_output=True, text=True)
            if r.returncode != 0:
                res["setup_error"] = (r.stdout + r.stderr)[-2000:]
                return res
        time.sleep(1)
        i0 = snap(pid, logdir); time.sleep(2); i1 = snap(pid, logdir)
        res["idle_2s"] = delta(i0, i1)
        pre = strace_counts(logdir) if STRACE else {}
        a = snap(pid, logdir)
        t0 = time.time()
        if os.environ.get("SAMPLE"):
            subprocess.Popen(["sample", str(pid), os.environ["SAMPLE"], "-file", os.path.join(OUT, "sample-%s.txt" % name)],
                             stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
        r = runsc(*flags, "exec", cid, "/bin/sh", "-c", cmd, capture_output=True, text=True)
        res["wall_s"] = time.time() - t0
        bsnap = snap(pid, logdir)
        res["rc"] = r.returncode
        res["out"] = (r.stdout + r.stderr)[-1500:]
        res["delta"] = delta(a, bsnap)
        res["snap_gap_s"] = bsnap["wall"] - a["wall"] - res["wall_s"]
        if STRACE:
            post = strace_counts(logdir)
            res["strace"] = {k: post[k] - pre.get(k, 0) for k in post if post[k] - pre.get(k, 0)}
    finally:
        runsc("kill", cid, "KILL", capture_output=True)
        time.sleep(0.5)
        runsc("delete", "--force", cid, capture_output=True)
    return res

WORKLOADS = [
    # name, image, command, setup
    ("getpid", "python", "python3 /wl/getpid.py 1000000", None),
    ("py-start", "python", "for i in $(seq 100); do python3 -c pass; done", None),
    ("py-http", "python", "python3 /wl/httploop.py 5000", None),
    ("py-files", "python", "python3 /wl/files.py /root/wlf 30000", None),
    ("py-files-tmpfs", "python", "python3 /wl/files.py /dev/shm/wlf 30000", None),
    ("py-readtree", "python", "python3 /wl/readtree.py /usr/local/lib/python3.13", None),
    ("py-sqlite", "python", "python3 /wl/sqlite.py /root/wl.db 20000", None),
    ("py-ext-http", "python", "python3 /wl/fetch.py http://dl-cdn.alpinelinux.org/alpine/v3.20/releases/aarch64/alpine-minirootfs-3.20.0-aarch64.tar.gz 10", None),
    ("redis", "redis", "redis-benchmark -q -n 100000 -t set,get", "redis-server --daemonize yes --save '' --dir /tmp >/dev/null && sleep 1 && redis-cli ping"),
    ("redis-1c", "redis", "redis-benchmark -q -c 1 -n 50000 -t set,get", "redis-server --daemonize yes --save '' --dir /tmp >/dev/null && sleep 1 && redis-cli ping"),
    ("node-http", "node", "node /wl/httploop.js 20000", None),
    ("go-build", "golang", "cd /root/hello && go build -a -o /root/hello/hello . && ./hello", "mkdir -p /root/hello && cd /root/hello && cp /wl/hello.go . && (test -f go.mod || go mod init hello) 2>&1"),
]

os.makedirs(ROOT, exist_ok=True)
results = []
for w in WORKLOADS:
    if ONLY and w[0] not in ONLY:
        continue
    r = measure(*w)
    results.append(r)
    d = r.get("delta", {})
    print(json.dumps({k: r.get(k) for k in ("name", "rc", "wall_s", "setup_error")}), flush=True)
    if d:
        print("   host", d["host"], flush=True)
        print("   hvf ", {k: v for k, v in d["hvf"].items() if not k.startswith(("sn", "st"))}, flush=True)
        print("   sentry-time buckets n", [d["hvf"].get("sn%d" % i) for i in range(8)], flush=True)
    if r.get("rc"):
        print("   out:", r.get("out"), flush=True)
suffix = "-strace" if STRACE else ""
tag = "-".join(ONLY) if ONLY else "all"
json.dump(results, open(os.path.join(OUT, "results%s-%s.json" % (suffix, tag)), "w"), indent=1)
