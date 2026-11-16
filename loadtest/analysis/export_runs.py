#!/usr/bin/env python3
"""Export load-test runs to CSV tables, for the thesis.

For each run ID, reads from RESULTS_DIR what loadtest/run.sh saved:

  <id>.json      k6's --summary-export
  <id>.csv.gz    k6's --out csv, every data point (optional: without it,
                 only endpoints with a latency threshold get percentiles,
                 and there are no levels)
  <id>.start, <id>.end, <id>.args   UTC times and the k6 -e settings

and queries two Prometheus servers: the release's own, which k6 writes to
(request counts), and the cluster's (CPU, memory, pods, lab noise).

Writes to OUT_DIR:

  runs.csv            one row per run
  endpoints.csv       latency per endpoint, over the whole run
  live_store.csv      the live session store's share of playback requests
  resources.csv       CPU and memory per component, over the whole run
  noise.csv           the lab's noise checks (docs: streamy-load-tests runbook)
  levels.csv          PROFILE=levels: per level, its steady state and cost
  level_endpoints.csv PROFILE=levels: latency per endpoint and level, against
                      its budget in profiles.js
  timeseries/<id>.csv every 15 s, for plots

Usage: export_runs.py RESULTS_DIR OUT_DIR RUN_ID [RUN_ID ...]

Settings, from the environment (defaults are the homelab's):

  STREAMY_PROMETHEUS  the release's Prometheus URL
  CLUSTER_PROMETHEUS  the cluster's Prometheus API path, through kubectl
  KUBECTL             kubectl binary
  SUT_NAMESPACE       namespace of the system under test (streamy)
  SUT_EXCLUDE         pods that are not the system under test (regex):
                      observability, the frontend, one-off jobs
  PRICE_VCPU_HOUR     price of one requested vCPU for an hour (USD)
  PRICE_GIB_HOUR      price of one requested GiB of memory for an hour (USD)
  GENERATOR, IMAGE    recorded with every run
"""

import csv
import datetime as dt
import gzip
import json
import os
import re
import subprocess
import sys
import urllib.parse
import urllib.request

ENV = os.environ.get
STREAMY_PROM = ENV("STREAMY_PROMETHEUS", "https://streamy-prometheus.apps.lab.bamboo.grobler.fyi")
CLUSTER_PROM = ENV(
    "CLUSTER_PROMETHEUS",
    "/api/v1/namespaces/monitoring/services/kube-prometheus-stack-prometheus:9090/proxy")
KUBECTL = ENV("KUBECTL", "kubectl")
NAMESPACE = ENV("SUT_NAMESPACE", "streamy")
EXCLUDE = ENV("SUT_EXCLUDE",
              "streamy-(prometheus|otel-collector|frontend|loadtest)-.*|.*-(migrate|bootstrap)-.*")
# AWS Fargate, Linux/x86, us-east-1, on demand: a public list price for
# exactly what a pod requests. Check and cite the price on the day you
# report it.
PRICE_VCPU_HOUR = float(ENV("PRICE_VCPU_HOUR", "0.04048"))
PRICE_GIB_HOUR = float(ENV("PRICE_GIB_HOUR", "0.004445"))
GENERATOR = ENV("GENERATOR", "sam (Xeon E3-1220 v2, 4 cores, 1 GbE), k6 v1.8.2")
IMAGE = ENV("IMAGE", "")

PROFILES_JS = os.path.join(os.path.dirname(os.path.abspath(__file__)), "..", "profiles.js")
WORKERS = "10.10.50.2[0-2]:9100"
# lib/config.js's defaults, for settings a run did not pass.
DEFAULTS = {"PROFILE": "smoke", "VUS": "50", "HEARTBEAT_RATE": "200",
            "DURATION": "10m", "RAMP": "2m", "LEVELS": "40,80,120,160,200,240",
            "LEVEL_RAMP": "3m", "LEVEL_HOLD": "15m", "WARMUP": "5m",
            "SCENARIOS": "all", "ARCHITECTURE": "monolith"}
COMPONENTS = {
    "monolith": "streamy-monolith-[a-z0-9]+-[a-z0-9]+",
    "postgresql": "streamy-postgresql-.*",
    "valkey": "streamy-valkey-.*",
    "garage": "streamy-garage-[0-9]+",
}
TREND_METRICS = ("http_req_duration", "streamy_live_store_duration",
                 "streamy_req_duration_excluding_live")
LIVE_ROUTES = ("POST /playback/sessions", "POST /playback/sessions/{id}/heartbeat",
               "DELETE /playback/sessions/{id}")
HEARTBEAT = "POST /playback/sessions/{id}/heartbeat"
# Fewer requests than this at a level say nothing about its p99.
MIN_SAMPLES = 20
ERROR_BUDGET = 0.01


# Statistics ----------------------------------------------------------------

def quantile(sorted_vals, q):
    """Linear interpolation between closest ranks, as k6 computes it."""
    if not sorted_vals:
        raise ValueError("quantile of no values")
    pos = (len(sorted_vals) - 1) * q
    lo = int(pos)
    hi = min(lo + 1, len(sorted_vals) - 1)
    return sorted_vals[lo] + (sorted_vals[hi] - sorted_vals[lo]) * (pos - lo)


def trend(values):
    v = sorted(values)
    return {"count": len(v), "avg": sum(v) / len(v), "med": quantile(v, 0.5), "p(90)": quantile(v, 0.9),
            "p(95)": quantile(v, 0.95), "p(99)": quantile(v, 0.99), "max": v[-1]}


# Inputs --------------------------------------------------------------------

def parse_budgets(text):
    """{endpoint: [(stat, limit_ms)]} from the LATENCY table in profiles.js."""
    block = re.search(r"const LATENCY = \{(.*?)\n\};", text, re.S)
    if not block:
        raise ValueError("no LATENCY table in profiles.js")
    budgets = {}
    for name, limits in re.findall(r"'([^']+)':\s*\[([^\]]*)\]", block.group(1)):
        budgets[name] = [(stat, float(limit)) for stat, limit in
                         re.findall(r"'(p\(\d+\))<(\d+(?:\.\d+)?)'", limits)]
    return budgets


def parse_settings(raw):
    """k6 -e settings ("-e PROFILE=load -e VUS=30") over the defaults."""
    s = dict(DEFAULTS)
    for kv in raw.replace("-e ", " ").split():
        k, sep, v = kv.partition("=")
        if sep:
            s[k] = v
    return s


def duration_s(text):
    """k6 duration strings (1h30m, 15m, 90s, 500ms) in seconds."""
    units = {"h": 3600, "m": 60, "s": 1, "ms": 0.001}
    parts = re.findall(r"(\d+(?:\.\d+)?)(ms|h|m|s)", text)
    if not parts or "".join(n + u for n, u in parts) != text:
        raise ValueError(f"not a duration: {text}")
    return sum(float(n) * units[u] for n, u in parts)


def parse_tags(extra):
    """k6 csv's extra_tags column: a=1&b=2."""
    return dict(p.split("=", 1) for p in extra.split("&") if "=" in p) if extra else {}


def read_raw(path):
    """One pass over k6's csv output: trends per (metric, endpoint) for the
    whole run, and per level the steady state's samples and time span."""
    whole = {}
    levels = {}
    with gzip.open(path, "rt", newline="") as f:
        rows = csv.reader(f)
        col = {name: i for i, name in enumerate(next(rows))}
        m_i, v_i, t_i = col["metric_name"], col["metric_value"], col["timestamp"]
        n_i, x_i, e_i = col["name"], col["extra_tags"], col["expected_response"]
        for row in rows:
            metric, name = row[m_i], row[n_i]
            tags = parse_tags(row[x_i])
            steady = tags.get("phase") == "steady"
            if steady:
                lv = levels.setdefault(float(tags["level"]), {
                    "first": None, "last": None, "requests": 0, "failed": 0,
                    "dropped": 0, "trends": {}})
                if metric == "http_reqs":
                    # The steady window is the span of its requests, not of
                    # every data point: an iteration's later metrics carry
                    # its tags past the end of the phase.
                    t = int(row[t_i])
                    lv["first"] = t if lv["first"] is None else min(lv["first"], t)
                    lv["last"] = t if lv["last"] is None else max(lv["last"], t)
                    lv["requests"] += 1
                    if row[e_i] == "false":
                        lv["failed"] += 1
                elif metric == "dropped_iterations":
                    lv["dropped"] += float(row[v_i])
            if metric in TREND_METRICS and name:
                value = float(row[v_i])
                whole.setdefault((metric, name), []).append(value)
                if steady:
                    lv["trends"].setdefault((metric, name), []).append(value)
    return ({k: trend(v) for k, v in whole.items()},
            {rps: dict(lv, trends={k: trend(v) for k, v in lv["trends"].items()})
             for rps, lv in levels.items()})


def judge(endpoints, budgets, failed_ratio):
    """Whether a level met every latency budget and the error budget, and
    which it missed. Endpoints with too few samples are not judged."""
    missed = []
    for name, limits in budgets.items():
        m = endpoints.get(name)
        if not m or m["count"] < MIN_SAMPLES:
            continue
        for stat, limit in limits:
            if m[stat] >= limit:
                missed.append(f"{name} {stat} {m[stat]:.0f}>={limit:.0f}")
    if failed_ratio >= ERROR_BUDGET:
        missed.append(f"failed {100 * failed_ratio:.2f}%>={100 * ERROR_BUDGET:.0f}%")
    return not missed, missed


def cost_per_hour(cpu_cores, mem_gib):
    return cpu_cores * PRICE_VCPU_HOUR + mem_gib * PRICE_GIB_HOUR


# Prometheus ----------------------------------------------------------------

def prom_streamy(path, params):
    url = f"{STREAMY_PROM}{path}?{urllib.parse.urlencode(params)}"
    with urllib.request.urlopen(url, timeout=60) as r:
        return json.load(r)["data"]["result"]


def prom_cluster(path, params):
    url = f"{CLUSTER_PROM}{path}?{urllib.parse.urlencode(params)}"
    out = subprocess.run([KUBECTL, "get", "--raw", url], check=True,
                         capture_output=True, text=True).stdout
    return json.loads(out)["data"]["result"]


def scalar(result, default=0.0):
    return float(result[0]["value"][1]) if result else default


def at(end, query):
    return scalar(prom_cluster("/api/v1/query", {"query": query, "time": end}))


def sut_resources(end, secs):
    """Mean pods, requested and used CPU and memory of the system under test
    over the secs before end."""
    pods = f'namespace="{NAMESPACE}",pod!~"{EXCLUDE}"'
    running = (f'max by (namespace, pod) (kube_pod_status_phase{{{pods},'
               f'phase="Running"}})')

    def requested(resource):
        return (f'sum(kube_pod_container_resource_requests{{{pods},resource="{resource}"}}'
                f' * on (namespace, pod) group_left () {running})')

    def mean(q):
        return at(end, f"avg_over_time(({q})[{secs}s:30s])")
    used = f'{pods},container!="",container!="POD"'
    return {
        "pods": mean(f"sum({running})"),
        "cpu_requested": mean(requested("cpu")),
        "mem_requested": mean(requested("memory")) / 2**30,
        "cpu_used": mean(f"sum(rate(container_cpu_usage_seconds_total{{{used}}}[1m]))"),
        "mem_used": mean(f"sum(container_memory_working_set_bytes{{{used}}})") / 2**30,
    }


# Output --------------------------------------------------------------------

def ms(x):
    return f"{x:.1f}"


def read(path, default=None):
    try:
        with open(path) as f:
            return f.read().strip()
    except FileNotFoundError:
        return default


def iso(ts):
    return dt.datetime.fromtimestamp(ts, dt.timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ")


def ts(s):
    return dt.datetime.fromisoformat(s.replace("Z", "+00:00"))


def write(path, rows):
    if not rows:
        return
    with open(path, "w", newline="") as f:
        w = csv.DictWriter(f, fieldnames=list(rows[0]))
        w.writeheader()
        w.writerows(rows)


def export(results, out, runs):
    budgets = parse_budgets(read(PROFILES_JS))
    tables = {k: [] for k in ("runs", "endpoints", "live_store", "resources", "noise",
                              "levels", "level_endpoints")}
    os.makedirs(f"{out}/timeseries", exist_ok=True)

    for run in runs:
        summary = json.loads(read(f"{results}/{run}.json"))["metrics"]
        start, end = read(f"{results}/{run}.start"), read(f"{results}/{run}.end")
        t0, t1 = ts(start), ts(end)
        secs = int((t1 - t0).total_seconds())
        win = f"{secs}s"
        s = parse_settings(read(f"{results}/{run}.args", ""))
        sel = f'run_id="{run}"'
        raw_path = f"{results}/{run}.csv.gz"
        whole, levels = read_raw(raw_path) if os.path.exists(raw_path) else ({}, {})

        def by_name(extra=""):
            q = f"sum by (name) (max_over_time(k6_http_reqs_total{{{sel}{extra}}}[{win}]))"
            res = prom_streamy("/api/v1/query", {"query": q, "time": end})
            return {r["metric"]["name"]: float(r["value"][1]) for r in res}
        reqs, failed = by_name(), by_name(',expected_response="false"')

        def cq(q):
            return prom_cluster("/api/v1/query", {"query": q, "time": end})

        # The summary export marks a threshold true when it was crossed.
        passed = not any(v for m in summary.values() for v in m.get("thresholds", {}).values())
        http = summary["http_req_duration"]
        tables["runs"].append({
            "Run": run, "Architecture": s["ARCHITECTURE"], "Profile": s["PROFILE"],
            "VUs": s["VUS"] if s["PROFILE"] in ("load", "stress") else "",
            "Heartbeats/s": s["HEARTBEAT_RATE"] if s["PROFILE"] in ("load", "stress") else "",
            "Levels (req/s)": s["LEVELS"] if s["PROFILE"] == "levels" else "",
            "Start (UTC)": start, "End (UTC)": end, "Duration (s)": secs,
            "Requests": summary["http_reqs"]["count"],
            "Requests/s": f'{summary["http_reqs"]["rate"]:.1f}',
            "Failed (%)": f'{100 * summary["http_req_failed"]["value"]:.3f}',
            "Checks passed (%)": f'{100 * summary["checks"]["value"]:.2f}',
            "Dropped iterations": summary.get("dropped_iterations", {}).get("count", 0),
            "p50 (ms)": ms(http["med"]), "p95 (ms)": ms(http["p(95)"]),
            "p99 (ms)": ms(http["p(99)"]),
            "Traffic (KB/s)": f'{(summary["data_received"]["rate"] + summary["data_sent"]["rate"]) / 1000:.0f}',
            "Thresholds": "pass" if passed else "fail",
            "Generator": GENERATOR, "Image": IMAGE,
        })

        # Every endpoint from the raw output, or only those with a threshold
        # from the summary, which keeps percentiles for no others.
        endpoint_stats = {name: m for (metric, name), m in whole.items()
                          if metric == "http_req_duration"} or {
            key[len("http_req_duration{name:"):-1]: m for key, m in summary.items()
            if key.startswith("http_req_duration{name:")}
        for name in sorted(endpoint_stats):
            m, n = endpoint_stats[name], reqs.get(name, 0)
            tables["endpoints"].append({
                "Run": run, "Endpoint": name, "Requests": int(n),
                "Requests/s": f"{n / secs:.2f}", "Failed": int(failed.get(name, 0)),
                "Mean (ms)": ms(m["avg"]), "p50 (ms)": ms(m["med"]), "p90 (ms)": ms(m["p(90)"]),
                "p95 (ms)": ms(m["p(95)"]), "p99 (ms)": ms(m["p(99)"]), "Max (ms)": ms(m["max"]),
            })

        for metric, part in (("http_req_duration", "Total"),
                             ("streamy_live_store_duration", "Live store"),
                             ("streamy_req_duration_excluding_live", "Excluding live store")):
            for route in LIVE_ROUTES:
                m = whole.get((metric, route)) or summary.get(f"{metric}{{name:{route}}}")
                if m:
                    tables["live_store"].append({
                        "Run": run, "Endpoint": route, "Part": part,
                        "p50 (ms)": ms(m["med"]), "p95 (ms)": ms(m["p(95)"]),
                        "p99 (ms)": ms(m["p(99)"]), "Max (ms)": ms(m["max"]),
                    })

        for comp, pod in COMPONENTS.items():
            podsel = f'namespace="{NAMESPACE}",pod=~"{pod}",container!="",container!="POD"'
            cpu = f"sum(rate(container_cpu_usage_seconds_total{{{podsel}}}[1m]))"
            mem = f"sum(container_memory_working_set_bytes{{{podsel}}})"
            tables["resources"].append({
                "Run": run, "Component": comp,
                "CPU mean (cores)": f"{scalar(cq(f'avg_over_time(({cpu})[{win}:30s])')):.2f}",
                "CPU max (cores)": f"{scalar(cq(f'max_over_time(({cpu})[{win}:30s])')):.2f}",
                "Memory mean (MiB)": f"{scalar(cq(f'avg_over_time(({mem})[{win}:30s])')) / 2**20:.0f}",
                "Memory max (MiB)": f"{scalar(cq(f'max_over_time(({mem})[{win}:30s])')) / 2**20:.0f}",
            })

        def busy(inst):
            return scalar(cq(f'max_over_time((1 - avg(rate(node_cpu_seconds_total{{instance="{inst}",'
                             f'mode="idle"}}[1m])))[{win}:30s])'))
        tables["noise"].append({
            "Run": run,
            "etcd leader changes": int(scalar(cq(f"sum(increase(etcd_server_leader_changes_seen_total[{win}]))"))),
            "Router softirq max (core)": f'{scalar(cq(f"max(max_over_time(rate(node_cpu_seconds_total{{instance=\"router\",mode=\"softirq\"}}[1m])[{win}:30s]))")):.2f}',
            "mike CPU max (%)": f"{100 * busy('mike'):.0f}",
            "norm CPU max (%)": f"{100 * busy('norm'):.0f}",
            "cliff CPU max (%)": f"{100 * busy('cliff'):.0f}",
            "sam CPU max (%)": f"{100 * busy('sam'):.0f}",
            "Worker steal max (%)": f'{100 * scalar(cq(f"max(max_over_time((avg by (instance) (rate(node_cpu_seconds_total{{mode=\"steal\",instance=~\"{WORKERS}\"}}[1m])))[{win}:30s]))")):.1f}',
            "etcd WAL fsync p99 max (ms)": f'{1000 * scalar(cq(f"max(max_over_time(histogram_quantile(0.99, sum by (le, instance) (rate(etcd_disk_wal_fsync_duration_seconds_bucket[1m])))[{win}:30s]))")):.0f}',
        })

        # Each level's steady state: what was offered and served, whether it
        # met every budget, and what the system under test requested for it.
        # Requests tagged steady are those of iterations started in the
        # steady window, so they divide by its length from the schedule; the
        # span of their timestamps runs on by the last iterations' length.
        steady = duration_s(s["LEVEL_HOLD"]) - min(duration_s(s["WARMUP"]), duration_s(s["LEVEL_HOLD"]))
        for rps in sorted(levels):
            lv = levels[rps]
            span = max(1, int(steady))
            achieved = lv["requests"] / span
            failed_ratio = lv["failed"] / lv["requests"] if lv["requests"] else 0.0
            endpoints = {name: m for (metric, name), m in lv["trends"].items()
                         if metric == "http_req_duration"}
            ok, missed = judge(endpoints, budgets, failed_ratio)
            r = sut_resources(iso(lv["first"] + span), span)
            cost = cost_per_hour(r["cpu_requested"], r["mem_requested"])
            hb = endpoints.get(HEARTBEAT)
            tables["levels"].append({
                "Run": run, "Architecture": s["ARCHITECTURE"], "Level (req/s)": f"{rps:g}",
                "Achieved (req/s)": f"{achieved:.1f}", "Failed (%)": f"{100 * failed_ratio:.3f}",
                "Dropped iterations": int(lv["dropped"]),
                "Heartbeat p95 (ms)": ms(hb["p(95)"]) if hb else "",
                "Heartbeat p99 (ms)": ms(hb["p(99)"]) if hb else "",
                "Budgets met": "yes" if ok else "no", "Budgets missed": "; ".join(missed),
                "Pods": f'{r["pods"]:.1f}',
                "CPU requested (cores)": f'{r["cpu_requested"]:.2f}',
                "Memory requested (GiB)": f'{r["mem_requested"]:.2f}',
                "CPU used (cores)": f'{r["cpu_used"]:.2f}',
                "Memory used (GiB)": f'{r["mem_used"]:.2f}',
                "Cost (USD/h)": f"{cost:.4f}",
                "Cost per million requests (USD)": f"{cost / (achieved * 3600) * 1e6:.4f}" if achieved else "",
                "Steady from (UTC)": iso(lv["first"]), "Steady to (UTC)": iso(lv["first"] + span),
            })
            for name in sorted(endpoints):
                m = endpoints[name]
                limits = budgets.get(name, [])
                tables["level_endpoints"].append({
                    "Run": run, "Level (req/s)": f"{rps:g}", "Endpoint": name,
                    "Requests": m["count"], "p50 (ms)": ms(m["med"]), "p95 (ms)": ms(m["p(95)"]),
                    "p99 (ms)": ms(m["p(99)"]),
                    "Budget": ", ".join(f"{st}<{lim:g}" for st, lim in limits),
                    "Met": ("" if not limits or m["count"] < MIN_SAMPLES else
                            "yes" if all(m[st] < lim for st, lim in limits) else "no"),
                })

        timeseries(out, run, start, end, t0, sel)

    for name, rows in tables.items():
        write(f"{out}/{name}.csv", rows)


def timeseries(out, run, start, end, t0, sel):
    """Every 15 s over the run, for plots. k6's per-interval percentiles
    cannot be combined across series, so the heartbeat's is the worst
    series' (they differ only by tags such as scenario)."""
    rng = {"start": start, "end": end, "step": "15"}
    pods = f'namespace="{NAMESPACE}",pod!~"{EXCLUDE}"'

    def series(fn, q):
        res = fn("/api/v1/query_range", dict(rng, query=q))
        return {float(t): float(v) for t, v in res[0]["values"]} if res else {}
    cols = {
        "VUs": series(prom_streamy, f"sum(k6_vus{{{sel}}})"),
        "Requests/s": series(prom_streamy, f"sum(rate(k6_http_reqs_total{{{sel}}}[30s]))"),
        "Failed/s": series(prom_streamy, f'sum(rate(k6_http_reqs_total{{{sel},expected_response="false"}}[30s]))'),
        "Heartbeat p95 (ms)": series(prom_streamy, f'max(k6_http_req_duration_p95{{{sel},name="{HEARTBEAT}"}}) * 1000'),
        "Pods": series(prom_cluster, f'sum(max by (pod) (kube_pod_status_phase{{{pods},phase="Running"}}))'),
        "CPU requested (cores)": series(prom_cluster, f'sum(kube_pod_container_resource_requests{{{pods},resource="cpu"}} * on (namespace, pod) group_left () max by (namespace, pod) (kube_pod_status_phase{{{pods},phase="Running"}}))'),
        "CPU used (cores)": series(prom_cluster, f'sum(rate(container_cpu_usage_seconds_total{{{pods},container!="",container!="POD"}}[1m]))'),
        "Memory used (MiB)": series(prom_cluster, f'sum(container_memory_working_set_bytes{{{pods},container!="",container!="POD"}}) / 1048576'),
        "Worker steal max (%)": series(prom_cluster, f'max(avg by (instance) (rate(node_cpu_seconds_total{{mode="steal",instance=~"{WORKERS}"}}[1m]))) * 100'),
    }
    times = sorted(set().union(*cols.values()))
    with open(f"{out}/timeseries/{run}.csv", "w", newline="") as f:
        w = csv.writer(f)
        w.writerow(["Time (s)", *cols])
        for t in times:
            w.writerow([int(t - t0.timestamp()),
                        *(f"{c[t]:.2f}" if t in c else "" for c in cols.values())])


if __name__ == "__main__":
    if len(sys.argv) < 4:
        sys.exit(__doc__)
    export(sys.argv[1], sys.argv[2], sys.argv[3:])
