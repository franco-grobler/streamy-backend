#!/usr/bin/env python3
"""A calibration campaign (services.sh CALIBRATE=1) in one table.

Calibration climbs each hot service through rising levels, one run per
build, to find where each build scales out and where the lab runs out,
before the campaign's level is chosen. It is not thesis data: one run a
build, short holds, and the last level cut short when the run is stopped.

Reads CAMPAIGN_DIR/SERVICE/levels.csv and components.csv, as services.sh
exports them, and writes CAMPAIGN_DIR/calibration.csv: per service, build
and level, the rate achieved, failures and drops, the hot service's p95
and p99 and whether every budget was met; the hot component's pods and
the CPU it used against what it requested (the monolith in the monolith,
the service in micro-services), the gateway's pods, the whole build's
pods and cost, on the bill and without Fargate's sizes; how long the hot
component ran at its HPA's most replicas; the busiest host and the
workers' steal; and the collateral damage, the budgets missed on other
services' routes (export_runs.py collateral). Then, per service and
build, the first level the hot component scaled out at and the last level
that met every budget.

Usage: calibration.py CAMPAIGN_DIR
"""

import csv
import os
import sys

from export_runs import HOST_BUSY

MONOLITH = "monolith"
# export_runs.py's collateral damage, carried over: empty in an export
# from before it.
COLLATERAL = ("Hot budgets missed", "Cold misses", "Cold budgets missed", "Worst cold route",
               "Worst cold / budget", "Cold failed (%)")


def load(path):
    if not os.path.exists(path):
        return []
    with open(path, newline="") as f:
        return list(csv.DictReader(f))


def hot_component(arch, service):
    return MONOLITH if arch == MONOLITH else service


def rows_for(service, levels, components):
    """calibration.csv's rows for one service, from its levels.csv and
    components.csv rows."""
    comps = {(c["Run"], c["Level (req/s)"], c["Component"]): c for c in components}
    out = []
    for lv in sorted(levels, key=lambda r: (r["Architecture"], float(r["Level (req/s)"]))):
        arch, level, run = lv["Architecture"], lv["Level (req/s)"], lv["Run"]
        hot = comps.get((run, level, hot_component(arch, service)), {})
        gateway = comps.get((run, level, "gateway"), {})
        busy = float(lv.get("Busiest host CPU max (%)") or 0)
        out.append({
            "Service": service, "Architecture": arch, "Level (req/s)": level, "Run": run,
            "Partial": lv.get("Partial", ""),
            "Achieved (req/s)": lv["Achieved (req/s)"],
            "Failed (%)": lv["Failed (%)"], "Dropped (%)": lv["Dropped (%)"],
            "Hot share (%)": lv.get("Hot share (%)", ""),
            "Hot p95 (ms)": lv.get("Hot p95 (ms)", ""), "Hot p99 (ms)": lv.get("Hot p99 (ms)", ""),
            "Budgets met": lv["Budgets met"], "Budgets missed": lv["Budgets missed"],
            **{k: lv.get(k, "") for k in COLLATERAL},
            "Hot component": hot_component(arch, service),
            "Hot pods": hot.get("Pods", ""),
            "Hot CPU used (cores)": hot.get("CPU used (cores)", ""),
            "Hot CPU requested (cores)": hot.get("CPU requested (cores)", ""),
            "Hot peak / max replicas": (f'{hot["Peak replicas"]}/{hot["Max replicas"]}'
                                        if hot.get("Max replicas") else ""),
            "Hot time at max replicas (%)": hot.get("Time at max replicas (%)", ""),
            "Gateway pods": gateway.get("Pods", ""),
            "Pods": lv["Pods"],
            "CPU used (cores)": lv["CPU used (cores)"],
            "CPU requested (cores)": lv["CPU requested (cores)"],
            "Cost (USD/h)": lv["Cost (USD/h)"],
            "Cost without Fargate sizing (USD/h)": lv.get("Cost without Fargate sizing (USD/h)", ""),
            "Busiest host": lv.get("Busiest host", ""),
            "Busiest host CPU max (%)": lv.get("Busiest host CPU max (%)", ""),
            "Worker steal max (%)": lv.get("Worker steal max (%)", ""),
            "Lab saturated": "yes" if busy >= HOST_BUSY else "",
        })
    return out


def verdicts(rows):
    """Per service and build: the first level the hot component ran more
    pods than at the lowest, and the last whole level that met every
    budget."""
    out = {}
    for r in rows:
        out.setdefault((r["Service"], r["Architecture"]), []).append(r)
    summary = []
    for (svc, arch), rs in sorted(out.items()):
        pods = [(r["Level (req/s)"], float(r["Hot pods"] or 0)) for r in rs]
        base = pods[0][1] if pods else 0
        scaled = next((lvl for lvl, p in pods if p > base + 0.5), "")
        met = [r["Level (req/s)"] for r in rs if r["Budgets met"] == "yes" and not r["Partial"]]
        summary.append({"Service": svc, "Architecture": arch,
                        "Hot pods at lowest": f"{base:.1f}",
                        "Scaled out at (req/s)": scaled,
                        "Highest level within budgets (req/s)": met[-1] if met else "",
                        "Top level reached (req/s)": rs[-1]["Level (req/s)"],
                        "Lab saturated at (req/s)": next(
                            (r["Level (req/s)"] for r in rs if r["Lab saturated"]), "")})
    return summary


def main(campaign):
    rows = []
    for svc in sorted(os.listdir(campaign)):
        d = os.path.join(campaign, svc)
        if os.path.isdir(d):
            rows += rows_for(svc, load(os.path.join(d, "levels.csv")), load(os.path.join(d, "components.csv")))
    if not rows:
        sys.exit(f"no levels.csv under {campaign}")
    for name, table in (("calibration.csv", rows), ("calibration_summary.csv", verdicts(rows))):
        with open(os.path.join(campaign, name), "w", newline="") as f:
            w = csv.DictWriter(f, fieldnames=list(table[0]))
            w.writeheader()
            w.writerows(table)
    for r in rows:
        print(f'{r["Service"]:<14}{r["Architecture"]:<15}{r["Level (req/s)"]:>5}{"*" if r["Partial"] else " "} '
              f'{r["Achieved (req/s)"]:>6} req/s  failed {r["Failed (%)"]:>6}%  dropped {r["Dropped (%)"]:>6}%  '
              f'hot {r["Hot pods"]:>4} pods {r["Hot CPU used (cores)"]:>5}/{r["Hot CPU requested (cores)"]:<5} cores  '
              f'p95/p99 {r["Hot p95 (ms)"]}/{r["Hot p99 (ms)"]} ms  budgets {r["Budgets met"]:<3}  '
              f'{r["Cost (USD/h)"]} USD/h  {r["Busiest host"]} {r["Busiest host CPU max (%)"]}%'
              f'  cold misses {r["Cold misses"] or "-"}'
              f'{"  LAB" if r["Lab saturated"] else ""}')
    print()
    for v in verdicts(rows):
        print(f'{v["Service"]:<14}{v["Architecture"]:<15}scaled out at {v["Scaled out at (req/s)"] or "-":>4}  '
              f'within budgets to {v["Highest level within budgets (req/s)"] or "-":>4}  '
              f'reached {v["Top level reached (req/s)"]}  lab saturated at {v["Lab saturated at (req/s)"] or "-"}')


if __name__ == "__main__":
    if len(sys.argv) != 2:
        sys.exit(__doc__)
    main(sys.argv[1])
