#!/usr/bin/env python3
"""A hot-service campaign (services.sh) in one table.

Reads CAMPAIGN_DIR/SERVICE/pooled_levels.csv, each service's series as
export_runs.py pooled it over its valid runs, and writes
CAMPAIGN_DIR/services.csv: per service, level and architecture, the
median and quartiles of cost across runs, the CPU requested and used and
the pods, the share of requests the hot service took and the pooled p95
and p99 of its routes, whether every budget was met, and the collateral
damage: the budgets missed on other services' routes, and whether the lab
saturated (export_runs.py collateral); how long the hot component ran at
its HPA's most replicas, in the run where it ran there longest; and per
service and level, what the micro-services build costs over the monolith,
on the bill and on the bill without Fargate's sizes (each pod's compute at
what it requested), to tell the pricing model from the architecture.

Usage: hot_services.py CAMPAIGN_DIR
"""

import csv
import os
import sys

MONOLITH, MICROSERVICES = "monolith", "microservices"
# export_runs.py's collateral damage, carried over: empty in an export
# from before it.
COLLATERAL = ("Hot budgets missed", "Cold misses", "Cold budgets missed", "Worst cold route",
               "Worst cold / budget", "Cold failed (%)",
               "Busiest host CPU max (%)", "Lab saturated", "Hot time at max replicas (%) max")
UNSIZED = "Cost without Fargate sizing (USD/h) median"


def load(path):
    with open(path, newline="") as f:
        return list(csv.DictReader(f))


def cost_ratio(mono, micro, column):
    """The micro-services build's cost over the monolith's, or nothing
    without both (or, from an export before the column, without it)."""
    if not (mono and micro and mono.get(column) and micro.get(column) and float(mono[column])):
        return ""
    return f"{float(micro[column]) / float(mono[column]):.3f}"


def summarise(by_service):
    """Rows of services.csv from {service: pooled_levels rows}."""
    out = []
    for svc in sorted(by_service):
        # A service may run at several levels (services.sh LEVELS): a row
        # per level and architecture.
        rows = {(float(r["Level (req/s)"]), r["Architecture"]): r for r in by_service[svc]}
        for level, arch in sorted(rows, key=lambda k: (k[0], k[1] != MONOLITH)):
            r = rows[(level, arch)]
            mono, micro = rows.get((level, MONOLITH)), rows.get((level, MICROSERVICES))
            ratio, unsized = cost_ratio(mono, micro, "Cost (USD/h) median"), cost_ratio(mono, micro, UNSIZED)
            out.append({
                "Service": svc, "Architecture": arch, "Level (req/s)": r["Level (req/s)"],
                "Runs": r["Runs"],
                "Cost (USD/h) median": r["Cost (USD/h) median"],
                "Cost (USD/h) Q1": r["Cost (USD/h) Q1"], "Cost (USD/h) Q3": r["Cost (USD/h) Q3"],
                UNSIZED: r.get(UNSIZED, ""),
                "CPU requested (cores) median": r["CPU requested (cores) median"],
                "CPU used (cores) median": r["CPU used (cores) median"],
                "Pods median": r["Pods median"],
                "Hot share (%)": r["Hot share (%)"],
                "Hot p95 (ms)": r["Hot p95 (ms)"], "Hot p99 (ms)": r["Hot p99 (ms)"],
                "Failed (%)": r["Failed (%)"], "Dropped (%)": r["Dropped (%)"],
                "Budgets met": r["Budgets met"], "Budgets missed": r["Budgets missed"],
                **{k: r.get(k, "") for k in COLLATERAL},
                "Micro-services cost / monolith": ratio,
                "Micro-services cost / monolith without Fargate sizing": unsized,
            })
    return out


def main(campaign):
    by_service = {}
    for svc in sorted(os.listdir(campaign)):
        path = os.path.join(campaign, svc, "pooled_levels.csv")
        if os.path.exists(path):
            by_service[svc] = load(path)
    rows = summarise(by_service)
    if not rows:
        sys.exit(f"no pooled_levels.csv under {campaign}")
    with open(os.path.join(campaign, "services.csv"), "w", newline="") as f:
        w = csv.DictWriter(f, fieldnames=list(rows[0]))
        w.writeheader()
        w.writerows(rows)
    for r in rows:
        print(f'{r["Service"]:<14}{r["Architecture"]:<15}{r["Level (req/s)"]:>5}  {r["Cost (USD/h) median"]:>8} USD/h  '
              f'{r["Pods median"]:>5} pods  hot {r["Hot share (%)"]:>6}%  '
              f'p95/p99 {r["Hot p95 (ms)"]}/{r["Hot p99 (ms)"]} ms  budgets {r["Budgets met"]}  '
              f'cold misses {r["Cold misses"] or "-"}{"  LAB" if r["Lab saturated"] else ""}'
              + (f'  (micro/mono {r["Micro-services cost / monolith"]}, '
                 f'without Fargate sizing {r["Micro-services cost / monolith without Fargate sizing"] or "-"})'
                 if r["Architecture"] == MICROSERVICES else ""))


if __name__ == "__main__":
    if len(sys.argv) != 2:
        sys.exit(__doc__)
    main(sys.argv[1])
