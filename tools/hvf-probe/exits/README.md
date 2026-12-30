# exits: host work for each application system call

This directory answers one question for the in-guest Sentry analysis: how
many application system calls does the Sentry handle with no host work?

-   `hvf-stats.patch` adds counters to the `hvf` platform of the
    `macos-port/prototype` branch (commit `e91e762d4`). It is for measurement
    only. Do not merge it.
-   `exits.py` starts an idle sandbox for each workload, runs the workload
    with `runsc exec`, and records the change of the platform counters and of
    the host system call counters of the Sentry process (`proc_pidinfo`).
-   `analyze.py` prints the table.
-   `wl/` holds the workload scripts. `results/` holds three runs on an Apple
    M2 Max with macOS 26.6.2.

## Run

```
cd ../gvisor-prototype && git apply ../gvisor-probe/tools/hvf-probe/exits/hvf-stats.patch
# Build runsc, gvisor_sentry and runsc-netgofer into RUNSC_DIR, then:
git checkout -- pkg/sentry/platform/hvf && rm pkg/sentry/platform/hvf/stats_darwin_arm64.go
python3 exits.py RUNSC_DIR IMG_DIR OUT_DIR [workload ...]
python3 analyze.py OUT_DIR/results-all.json
```

`IMG_DIR/NAME/rootfs` is the exported root file system of the Docker image
`NAME` (`python`, `redis`, `node`, `golang`), and `IMG_DIR/NAME/env.json` is
its environment (`docker inspect --format '{{json .Config.Env}}'`).

`STRACE=1` adds the names of the application system calls (slow; the logs
are large). `SAMPLE=N` takes stack samples of the Sentry for N seconds.
