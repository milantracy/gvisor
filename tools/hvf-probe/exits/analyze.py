#!/usr/bin/env python3
"""analyze.py RESULTS.json...: prints a table of the exits.py results."""
import json, sys
EXIT_NS = 683  # HVC round trip, Phase 0 probe 1.
rows = {}
for f in sys.argv[1:]:
    for r in json.load(open(f)):
        if r.get("rc") == 0:
            rows[r["name"]] = r
out = []
for name, r in rows.items():
    h, v = r["delta"]["host"], r["delta"]["hvf"]
    svc, runs = v["svc"], v["runs"]
    sn = [v["sn%d" % i] for i in range(8)]
    st = [v["st%d" % i] for i in range(8)]
    hostsc = h["unix"] + h["mach"]
    own = v["waits"] + v["wakes"] + v["dumps"]
    other = hostsc - own
    over = (v["switch_ns"] - v["guest_ns"]) + runs * EXIT_NS
    per = over / runs
    guest_app = v["guest_ns"] - runs * EXIT_NS
    sentry_busy = sum(st[:6])  # under 100 us
    busy = guest_app + over + sentry_busy
    fast1 = sum(sn[:2]); fast2 = sum(sn[:3])
    out.append({
        "name": name, "wall_s": round(r["wall_s"], 2), "svc": svc,
        "faults_signals": v["sig"], "intr": v["intr"],
        "host_sc": hostsc, "handoff_sc": own, "other_host_sc": other,
        "other_per_svc": round(other / svc, 3),
        "csw": h["csw"],
        "share_lt_0.5us": round(sn[0] / sum(sn), 3),
        "share_lt_1us": round(fast1 / sum(sn), 3),
        "share_lt_2us": round(fast2 / sum(sn), 3),
        "overhead_ns_per_switch": round(per),
        "app_ms": round(guest_app / 1e6), "overhead_ms": round(over / 1e6),
        "sentry_busy_ms": round(sentry_busy / 1e6),
        "overhead_share_of_busy": round(over / busy, 3),
        "saving_share_lt1us": round(fast1 * per / busy, 3),
        "saving_share_lt2us": round(fast2 * per / busy, 3),
        "sentry_cpu_s": round(h["cpu_ns"] / 1e9, 2),
        "idle_host_sc_per_s": (r["idle_2s"]["host"]["unix"] + r["idle_2s"]["host"]["mach"]) / 2.6,
    })
json.dump(out, sys.stdout, indent=1)
print()
hdr = ["name", "wall_s", "svc", "other_host_sc", "other_per_svc", "share_lt_1us", "share_lt_2us", "overhead_ns_per_switch", "app_ms", "overhead_ms", "sentry_busy_ms", "overhead_share_of_busy", "saving_share_lt1us", "saving_share_lt2us"]
print("| " + " | ".join(hdr) + " |")
for o in out:
    print("| " + " | ".join(str(o[k]) for k in hdr) + " |")
