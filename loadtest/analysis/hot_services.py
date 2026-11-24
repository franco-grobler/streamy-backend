#!/usr/bin/env python3
"""A hot-service campaign (services.sh) in one table.

Reads CAMPAIGN_DIR/SERVICE/pooled_levels.csv, each service's series as
export_runs.py pooled it over its valid runs, and writes
CAMPAIGN_DIR/services.csv: per service and architecture, the median and
quartiles of cost across runs, the CPU requested and used and the pods,
the share of requests the hot service took and the pooled p95 and p99 of
its routes, and whether every budget was met; and per service, what the
micro-services build costs over the monolith.

Usage: hot_services.py CAMPAIGN_DIR
"""

import csv
import os
import sys

MONOLITH, MICROSERVICES = "monolith", "microservices"


def load(path):
    with open(path, newline="") as f:
        return list(csv.DictReader(f))


def summarise(by_service):
    """Rows of services.csv from {service: pooled_levels rows}."""
    out = []
    for svc in sorted(by_service):
        rows = {r["Architecture"]: r for r in by_service[svc]}
        mono, micro = rows.get(MONOLITH), rows.get(MICROSERVICES)
        ratio = ""
        if mono and micro and float(mono["Cost (USD/h) median"]):
            ratio = f'{float(micro["Cost (USD/h) median"]) / float(mono["Cost (USD/h) median"]):.3f}'
        for arch in (MONOLITH, MICROSERVICES):
            r = rows.get(arch)
            if not r:
                continue
            out.append({
                "Service": svc, "Architecture": arch, "Level (req/s)": r["Level (req/s)"],
                "Runs": r["Runs"],
                "Cost (USD/h) median": r["Cost (USD/h) median"],
                "Cost (USD/h) Q1": r["Cost (USD/h) Q1"], "Cost (USD/h) Q3": r["Cost (USD/h) Q3"],
                "CPU requested (cores) median": r["CPU requested (cores) median"],
                "CPU used (cores) median": r["CPU used (cores) median"],
                "Pods median": r["Pods median"],
                "Hot share (%)": r["Hot share (%)"],
                "Hot p95 (ms)": r["Hot p95 (ms)"], "Hot p99 (ms)": r["Hot p99 (ms)"],
                "Failed (%)": r["Failed (%)"], "Dropped (%)": r["Dropped (%)"],
                "Budgets met": r["Budgets met"], "Budgets missed": r["Budgets missed"],
                "Micro-services cost / monolith": ratio,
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
        print(f'{r["Service"]:<14}{r["Architecture"]:<15}{r["Cost (USD/h) median"]:>8} USD/h  '
              f'{r["Pods median"]:>5} pods  hot {r["Hot share (%)"]:>6}%  '
              f'p95/p99 {r["Hot p95 (ms)"]}/{r["Hot p99 (ms)"]} ms  budgets {r["Budgets met"]}'
              + (f'  (micro/mono {r["Micro-services cost / monolith"]})'
                 if r["Architecture"] == MICROSERVICES else ""))


if __name__ == "__main__":
    if len(sys.argv) != 2:
        sys.exit(__doc__)
    main(sys.argv[1])
