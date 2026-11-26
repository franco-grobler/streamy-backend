#!/usr/bin/env python3
"""Export load-test runs to CSV tables, for the thesis.

For each run ID, reads from RESULTS_DIR what loadtest/run.sh saved:

  <id>.json      k6's --summary-export
  <id>.csv.gz    k6's --out csv, every data point (optional: without it,
                 only endpoints with a latency threshold get percentiles,
                 and there are no levels)
  <id>.start, <id>.end, <id>.args   UTC times and the k6 -e settings
  <id>.data-start.json, <id>.data-end.json
                 data.py's snapshots around the run (optional)
  <id>.jwks-start.json, <id>.jwks-end.json
                 the key set auth published before and after the run
                 (optional; series.sh saves them)
  <id>.prep.json what series.sh's preparation found (optional)
  reference.data-start.json
                 the start data every run must match (optional;
                 REFERENCE_SNAPSHOT names another file)

and queries two Prometheus servers: the release's own, which k6 writes to
(request counts) and which scrapes Garage (S3 requests), and the cluster's
(CPU, memory, pods, network, volumes, the Gateway's Envoy, lab noise).

Writes to OUT_DIR:

  runs.csv            one row per run, with how long transcoding went on
                      after it ended (from the end snapshot's transcode
                      jobs), what that cost, and what transcoding used
                      meanwhile
  endpoints.csv       latency per endpoint, over the whole run
  live_store.csv      the live session store's share of playback requests
  resources.csv       CPU and memory used per component, over the whole run
  noise.csv           the lab's noise checks (docs: streamy-load-tests runbook)
  levels.csv          PROFILE=levels: per level, its steady state and its
                      bill, in total and by kind of charge; the bill
                      includes the level's share of the transcode drain
  components.csv      PROFILE=levels: the bill per level and component
  data.csv            what the system under test held before and after the
                      run, from data.py's snapshots
  raw/                PROFILE=levels: what the bill was made from, unpriced
                      and unrounded, to recalculate it under other rules:
                      each pod's requests every 30 s, each pod's network
                      bytes, volumes, the Gateway's bytes per backend, S3
                      requests by operation, k6's bytes and new connections,
                      and the prices and rules used (prices.csv)
  level_endpoints.csv PROFILE=levels: latency per endpoint and level, against
                      its budget in profiles.js
  timeseries/<id>.csv every 15 s, for plots
  validity.csv        one verdict per run, valid or not, with the reasons
                      (see "Validity" below)
  pooled_levels.csv   PROFILE=levels, per architecture and level, over its
                      valid runs: budgets judged on every run's steady
                      requests pooled, and the median and quartiles across
                      runs of cost, CPU and the rate achieved
  pooled_endpoints.csv
                      the same per endpoint: pooled percentiles, and the
                      median and quartiles of each run's p95 and p99
  level_services.csv  PROFILE=levels: each level's steady requests by the
                      service the gateway routes them to
                      (internal/gateway/routes.gen.go), and its share
  pooled_services.csv the same over each architecture's valid runs, with
                      the pooled p95 and p99 of each service's routes

MIX=service adds to levels.csv and pooled_levels.csv the collateral damage:
the budgets missed on the hot service's own routes and on the rest, the
cold route nearest or furthest past its budget, the cold routes' failures,
and whether the busiest host reached HOST_BUSY, the lab's ceiling rather
than the build's; and how long the hot component (the monolith, or the
service) ran at its HPA's most replicas, the ceiling's limit rather than
the build's. components.csv gives every component's.

Validity: a run is invalid, to be run again rather than left out quietly,
when etcd changed leader, a container of the system under test restarted
(an OOM kill among them), a level dropped DROP_BUDGET or more of its
iterations, the signing keys rotated during it, its preparation failed,
its start data differs from the reference, or (MIX=service) its hot service
took less than MIN_HOT_SHARE of a level's requests.

Usage: export_runs.py RESULTS_DIR OUT_DIR RUN_ID [RUN_ID ...]

Settings, from the environment (defaults are the homelab's):

  STREAMY_PROMETHEUS  the release's Prometheus URL
  CLUSTER_PROMETHEUS  the cluster's Prometheus API path, through kubectl
  KUBECTL             kubectl binary
  SUT_NAMESPACE       namespace of the system under test (streamy)
  SUT_EXCLUDE         pods that are not the system under test (regex):
                      observability, the frontend, one-off jobs
  PRICE_*             the bill's prices (USD; see "The bill" below)
  ZONES               availability zones the pods are spread over (3)
  GENERATOR, IMAGE    recorded with every run
  MIN_HOT_SHARE       MIX=service: the least share of a level's requests the
                      hot service must take (0.85)
  HPA_MAX_FILE        each HPA's time at its most replicas, per run, saved
                      while the cluster's Prometheus still held the window
                      (it keeps 15 days or 17 GB, whichever ends first): a
                      CSV of Run, HPA, Steady from, Steady to, Fraction at
                      max, Max replicas and Peak replicas. A level with no
                      row there is read from Prometheus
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

sys.path.insert(0, os.path.dirname(os.path.dirname(os.path.abspath(__file__))))
from data import differences  # noqa: E402  loadtest/data.py, beside this directory

ENV = os.environ.get
STREAMY_PROM = ENV("STREAMY_PROMETHEUS", "https://streamy-prometheus.apps.lab.bamboo.grobler.fyi")
CLUSTER_PROM = ENV(
    "CLUSTER_PROMETHEUS",
    "/api/v1/namespaces/monitoring/services/kube-prometheus-stack-prometheus:9090/proxy")
KUBECTL = ENV("KUBECTL", "kubectl")
NAMESPACE = ENV("SUT_NAMESPACE", "streamy")
EXCLUDE = ENV("SUT_EXCLUDE",
              "streamy-(prometheus|otel-collector|frontend|loadtest)-.*|.*-(migrate|bootstrap|databases)-.*")
# The bill: what AWS would charge to run the system under test as deployed
# (loadtest/README.md, "The bill"). us-east-1, on demand, list prices; check
# and cite them on the day you report them.
#
# EKS on Fargate, Linux/x86: per vCPU and GB an hour, of the pod size
# Fargate bills (fargate_size), not of the request alone.
PRICE_VCPU_HOUR = float(ENV("PRICE_VCPU_HOUR", "0.04048"))
PRICE_GIB_HOUR = float(ENV("PRICE_GIB_HOUR", "0.004445"))
# The EKS control plane, an hour.
PRICE_CLUSTER_HOUR = float(ENV("PRICE_CLUSTER_HOUR", "0.10"))
# Volumes, per GB-month of provisioned size: EBS gp3, and EFS Standard for
# ReadWriteMany claims (the nfs-sam class here).
PRICE_EBS_GB_MONTH = float(ENV("PRICE_EBS_GB_MONTH", "0.08"))
PRICE_EFS_GB_MONTH = float(ENV("PRICE_EFS_GB_MONTH", "0.30"))
RWX_CLASSES = ENV("RWX_CLASSES", "nfs-sam").split(",")
# S3 Standard in place of Garage: storage per GB-month, and requests per
# thousand, writes and lists apart from reads. Deletes are free.
PRICE_S3_GB_MONTH = float(ENV("PRICE_S3_GB_MONTH", "0.023"))
PRICE_S3_WRITE_1000 = float(ENV("PRICE_S3_WRITE_1000", "0.005"))
PRICE_S3_READ_1000 = float(ENV("PRICE_S3_READ_1000", "0.0004"))
# An Application Load Balancer in place of the Gateway: an hour, and per
# LCU-hour (alb_lcus).
PRICE_ALB_HOUR = float(ENV("PRICE_ALB_HOUR", "0.0225"))
PRICE_LCU_HOUR = float(ENV("PRICE_LCU_HOUR", "0.008"))
# Data out to the internet, per GB (the first 10 TB a month), and between
# availability zones, per GB in each direction.
PRICE_EGRESS_GB = float(ENV("PRICE_EGRESS_GB", "0.09"))
PRICE_CROSS_ZONE_GB = float(ENV("PRICE_CROSS_ZONE_GB", "0.01"))
# The pods are spread over this many zones, as here over three workers.
# With no zone-aware routing, a byte between two pods crosses a zone with
# probability (ZONES - 1) / ZONES.
ZONES = int(ENV("ZONES", "3"))
HOURS_A_MONTH = 730
GENERATOR = ENV("GENERATOR", "sam (Xeon E3-1220 v2, 4 cores, 1 GbE), k6 v1.8.2")
IMAGE = ENV("IMAGE", "")

PROFILES_JS = os.path.join(os.path.dirname(os.path.abspath(__file__)), "..", "profiles.js")
WORKERS = "10.10.50.2[0-2]:9100"
# The hosts node_exporter names by host name: the noise table's.
HOST_NAMES = "mike|norm|cliff|sam"
# lib/config.js's defaults, for settings a run did not pass.
DEFAULTS = {"PROFILE": "smoke", "VUS": "50", "HEARTBEAT_RATE": "200",
            "DURATION": "10m", "RAMP": "2m", "LEVELS": "40,80,120,160,200,240",
            "LEVEL_RAMP": "3m", "LEVEL_HOLD": "15m", "WARMUP": "5m",
            "SCENARIOS": "all", "ARCHITECTURE": "monolith", "MIX": "measured",
            "HOT": ""}
RELEASE = ENV("RELEASE", "streamy")
HPA_MAX_FILE = ENV("HPA_MAX_FILE", "")
# A pod's component from its name: a Deployment's pods end in the
# ReplicaSet's hash and five characters, a StatefulSet's in an ordinal.
POD_NAME = re.compile(rf"{RELEASE}-(.+?)-(?:[a-z0-9]{{6,10}}-[a-z0-9]{{5}}|[0-9]+)")


def with_component(q):
    """The same in PromQL: q with a component label."""
    return f'label_replace({q}, "component", "$1", "pod", "{POD_NAME.pattern}")'
# The object store, billed as S3 rather than as a pod.
OBJECT_STORE = "garage"
TREND_METRICS = ("http_req_duration", "streamy_live_store_duration",
                 "streamy_req_duration_excluding_live")
LIVE_ROUTES = ("POST /playback/sessions", "POST /playback/sessions/{id}/heartbeat",
               "DELETE /playback/sessions/{id}")
HEARTBEAT = "POST /playback/sessions/{id}/heartbeat"
# Fewer requests than this at a level say nothing about its p99.
MIN_SAMPLES = 20
ERROR_BUDGET = 0.01
# A level is offered its rate only if k6 started its iterations: more
# dropped than this (out of those scheduled) and it was offered less.
DROP_BUDGET = 0.01
# MIX=service plans HOT_SHARE (0.9) of requests on the hot service; less than
# this at a level and the run did not load the service it was meant to.
MIN_HOT_SHARE = float(ENV("MIN_HOT_SHARE", "0.85"))
# A host's CPU at this or more at a level, and the level found the lab's
# ceiling as much as the build's.
HOST_BUSY = 90.0
ROUTES_GO = os.path.join(os.path.dirname(os.path.abspath(__file__)), "..", "..",
                         "internal", "gateway", "routes.gen.go")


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

def parse_budgets(text, table="LATENCY"):
    """{endpoint: [(stat, limit_ms)]} from a table in profiles.js: LATENCY, or
    SERVICE_LATENCY, which MIX=service adds."""
    block = re.search(rf"const {table} = \{{(.*?)\n\}};", text, re.S)
    if not block:
        raise ValueError(f"no {table} table in profiles.js")
    budgets = {}
    for name, limits in re.findall(r"'([^']+)':\s*\[([^\]]*)\]", block.group(1)):
        budgets[name] = [(stat, float(limit)) for stat, limit in
                         re.findall(r"'(p\(\d+\))<(\d+(?:\.\d+)?)'", limits)]
    return budgets


def parse_routes(text):
    """{route template: service} from the gateway's generated table."""
    return dict(re.findall(r'Pattern: "([^"]+)", Module: "([^"]+)"', text))


def service_of(name, routes):
    """The service a request's name tag is routed to: its route template,
    less the query some names carry (GET /videos?channelId). Requests to the
    object store's presigned URLs never reach a service."""
    route = name.split("?", 1)[0]
    if route in routes:
        return routes[route]
    return "object store" if " /" not in route else "unrouted"


def service_shares(names, routes):
    """{service: requests} from {name: requests}."""
    out = {}
    for name, n in names.items():
        svc = service_of(name, routes)
        out[svc] = out.get(svc, 0) + n
    return out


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
    whole run, and per level the steady state's samples and time span.

    k6 counts a dropped iteration against the scenario, not a VU, so it
    carries none of the level tags a VU sets (lib/levels.js tagLevel). Those
    count against the level whose steady window holds their timestamp."""
    whole = {}
    levels = {}
    untagged_drops = []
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
                    "iterations": 0, "dropped": 0, "sent": 0.0, "received": 0.0,
                    "connections": 0, "names": {}, "failed_names": {}, "trends": {}})
                if metric == "http_reqs":
                    # The steady window is the span of its requests, not of
                    # every data point: an iteration's later metrics carry
                    # its tags past the end of the phase.
                    t = int(row[t_i])
                    lv["first"] = t if lv["first"] is None else min(lv["first"], t)
                    lv["last"] = t if lv["last"] is None else max(lv["last"], t)
                    lv["requests"] += 1
                    lv["names"][name] = lv["names"].get(name, 0) + 1
                    if row[e_i] == "false":
                        lv["failed"] += 1
                        lv["failed_names"][name] = lv["failed_names"].get(name, 0) + 1
                elif metric == "iterations":
                    lv["iterations"] += float(row[v_i])
                elif metric == "dropped_iterations":
                    lv["dropped"] += float(row[v_i])
                # What the load balancer would carry, and the connections
                # it would accept: a request that had to connect.
                elif metric == "data_sent":
                    lv["sent"] += float(row[v_i])
                elif metric == "data_received":
                    lv["received"] += float(row[v_i])
                elif metric == "http_req_connecting" and float(row[v_i]) > 0:
                    lv["connections"] += 1
            elif metric == "dropped_iterations" and "level" not in tags:
                untagged_drops.append((int(row[t_i]), float(row[v_i])))
            if metric in TREND_METRICS and name:
                value = float(row[v_i])
                whole.setdefault((metric, name), []).append(value)
                if steady:
                    lv["trends"].setdefault((metric, name), []).append(value)
    for t, n in untagged_drops:
        for lv in levels.values():
            if lv["first"] is not None and lv["first"] <= t <= lv["last"]:
                lv["dropped"] += n
                break
    return ({k: trend(v) for k, v in whole.items()},
            {rps: dict(lv, trends={k: trend(v) for k, v in lv["trends"].items()},
                       samples=lv["trends"])
             for rps, lv in levels.items()})


def judge(endpoints, budgets, failed_ratio, dropped_ratio=0.0):
    """Whether a level met every latency budget, the error budget and the
    drop budget, and which it missed. Endpoints with too few samples are not
    judged."""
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
    if dropped_ratio >= DROP_BUDGET:
        missed.append(f"dropped {100 * dropped_ratio:.2f}%>={100 * DROP_BUDGET:.0f}%")
    return not missed, missed


def collateral(endpoints, budgets, routes, hot, names=None, failed_names=None):
    """For MIX=service, a level's latency budgets split by whose routes they
    are: those missed on the hot service's own, and those missed on the
    rest, the collateral damage; the cold route that came closest to its
    budget, or went furthest past it, as (its stat over the budget, route
    and stat); and the share of the cold routes' requests that failed. The
    error and drop budgets cover the whole level, and stay with judge."""
    hot_eps, cold_eps = {}, {}
    for name, m in endpoints.items():
        (hot_eps if service_of(name, routes) == hot else cold_eps)[name] = m
    _, hot_missed = judge(hot_eps, budgets, 0.0)
    _, cold_missed = judge(cold_eps, budgets, 0.0)
    worst = max(((m[stat] / limit, f"{name} {stat}") for name, m in cold_eps.items()
                 if m["count"] >= MIN_SAMPLES for stat, limit in budgets.get(name, [])),
                default=None)
    cold = [n for n in names or {} if service_of(n, routes) != hot]
    requests = sum(names[n] for n in cold)
    failed = sum((failed_names or {}).get(n, 0) for n in cold)
    return {"hot_missed": hot_missed, "cold_missed": cold_missed, "worst": worst,
            "cold_failed_ratio": failed / requests if requests else 0.0}


def collateral_columns(c, host_cpu_max):
    """levels.csv's and pooled_levels.csv's columns from collateral (None
    outside MIX=service) and the busiest host's CPU."""
    worst = c["worst"] if c else None
    return {
        "Hot budgets missed": "; ".join(c["hot_missed"]) if c else "",
        "Cold misses": len(c["cold_missed"]) if c else "",
        "Cold budgets missed": "; ".join(c["cold_missed"]) if c else "",
        "Worst cold route": worst[1] if worst else "",
        "Worst cold / budget": f"{worst[0]:.2f}" if worst else "",
        "Cold failed (%)": f'{100 * c["cold_failed_ratio"]:.3f}' if c else "",
        "Lab saturated": "yes" if host_cpu_max >= HOST_BUSY else "",
    }


def key_ids(jwks):
    """The key IDs in a JWKS document."""
    return sorted(k.get("kid", "") for k in (jwks or {}).get("keys", []))


def validity(leader_changes, restarts, dropped, jwks=(None, None), prep=None, data_diff=(),
             hot=None):
    """Why a run is invalid, or nothing when it is valid. dropped is each
    level's share of iterations dropped; jwks the key sets before and after
    the run; prep what series.sh's preparation found; data_diff how its
    start data differs from the reference; hot, for MIX=service, the hot
    service and each level's share of requests it took."""
    reasons = []
    if leader_changes:
        reasons.append(f"etcd changed leader {leader_changes} time(s)")
    if restarts:
        reasons.append(f"{restarts} container restart(s) in the system under test")
    for rps in sorted(dropped):
        if dropped[rps] >= DROP_BUDGET:
            reasons.append(f"level {rps:g} dropped {100 * dropped[rps]:.2f}% of its iterations")
    before, after = jwks
    if before is not None and after is not None and key_ids(before) != key_ids(after):
        reasons.append("the signing keys rotated during the run")
    if prep is not None and prep.get("failed"):
        reasons.append(f"preparation failed: {prep['failed']}")
    if data_diff:
        reasons.append(f"start data differs from the reference ({len(data_diff)}): "
                       + "; ".join(data_diff[:3]))
    if hot:
        service, shares = hot
        for rps in sorted(shares):
            if shares[rps] < MIN_HOT_SHARE:
                reasons.append(f"level {rps:g}: {service} took {100 * shares[rps]:.1f}% of requests, "
                               f"under {100 * MIN_HOT_SHARE:.0f}%")
    return reasons


def spread(values):
    """Median and quartiles of a run-to-run spread: (q1, median, q3)."""
    v = sorted(values)
    return quantile(v, 0.25), quantile(v, 0.5), quantile(v, 0.75)


def pool(runs, budgets, routes=None):
    """One architecture's level over its valid runs. runs holds, per run,
    read_raw's level plus the run's cost, CPU, pods and achieved rate.
    Budgets are judged on every run's steady requests pooled: one verdict per
    level, far steadier near a budget than any single run's. With routes,
    the requests and latency of each service's routes too."""
    requests = sum(r["lv"]["requests"] for r in runs)
    failed = sum(r["lv"]["failed"] for r in runs)
    iterations = sum(r["lv"]["iterations"] for r in runs)
    dropped = sum(r["lv"]["dropped"] for r in runs)
    samples = {}
    per_run = {}
    for r in runs:
        for (metric, name), values in r["lv"]["samples"].items():
            if metric != "http_req_duration":
                continue
            samples.setdefault(name, []).extend(values)
            t = r["lv"]["trends"][(metric, name)]
            per_run.setdefault(name, []).append(t)
    endpoints = {name: trend(v) for name, v in samples.items()}
    failed_ratio = failed / requests if requests else 0.0
    dropped_ratio = dropped / (iterations + dropped) if iterations + dropped else 0.0
    ok, missed = judge(endpoints, budgets, failed_ratio, dropped_ratio)
    names, failed_names = {}, {}
    for r in runs:
        for name, n in r["lv"]["names"].items():
            names[name] = names.get(name, 0) + n
        for name, n in r["lv"].get("failed_names", {}).items():
            failed_names[name] = failed_names.get(name, 0) + n
    services = {}
    if routes is not None:
        by_service = {}
        for name, values in samples.items():
            by_service.setdefault(service_of(name, routes), []).extend(values)
        services = {svc: {"requests": n, "share": n / requests if requests else 0.0,
                          "latency": trend(by_service[svc]) if by_service.get(svc) else None}
                    for svc, n in service_shares(names, routes).items()}
    return {"ok": ok, "missed": missed, "requests": requests, "failed_ratio": failed_ratio,
            "dropped_ratio": dropped_ratio, "endpoints": endpoints, "per_run": per_run,
            "services": services, "names": names, "failed_names": failed_names,
            **{k: spread([r[k] for r in runs])
               for k in ("cost", "cost_unsized", "cpu_used", "cpu_requested", "pods", "achieved")}}


def transcode_drain(jobs, t0, t1):
    """How transcoding went on after a run, from data.py's end snapshot:
    jobs as [queued, finished, state] in Unix seconds, t0 and t1 the run's
    start and end. Of the jobs queued during the run: how many, how many were
    unfinished when it ended, how many never finished (by the snapshot), and
    how long after its end the last one finished (0 when none was left)."""
    run = [j for j in jobs if t0 <= j[0] <= t1]
    late = [j[1] for j in run if j[1] is not None and j[1] > t1]
    return {"jobs": len(run),
            "unfinished_at_end": sum(1 for j in run if j[1] is None or j[1] > t1),
            "never_finished": sum(1 for j in run if j[1] is None),
            "drain_s": max(late) - t1 if late else 0.0}


def drain_shares(jobs, t0, t1, ends):
    """Which level left each job unfinished when the run ended: the level
    whose steady window ends next after the job was queued (a ramp's jobs
    go to the level it ramps to), or the last level for jobs queued after
    every window. ends maps each level to its steady window's end. Returns
    each level's count; the drain's cost is shared out by them."""
    order = sorted(ends.items(), key=lambda kv: kv[1])
    shares = dict.fromkeys(ends, 0)
    for q, done, _ in jobs:
        if not order or not t0 <= q <= t1 or (done is not None and done <= t1):
            continue
        level = next((rps for rps, end in order if q <= end), order[-1][0])
        shares[level] += 1
    return shares


def turnaround(jobs, start, end):
    """Queued to completed, in seconds, of the jobs queued between start and
    end that completed: a level's transcoding latency, which a backlog
    stretches. Failed and unfinished jobs are left out."""
    return [j[1] - j[0] for j in jobs if start <= j[0] <= end and j[2] == "completed" and j[1] is not None]


def cost_per_hour(cpu_cores, mem_gib):
    return cpu_cores * PRICE_VCPU_HOUR + mem_gib * PRICE_GIB_HOUR


# The bill ------------------------------------------------------------------

# Fargate's pod sizes: each vCPU size, and the memory (GB) it can have.
FARGATE_SIZES = [
    (0.25, [0.5, 1, 2]),
    (0.5, [1, 2, 3, 4]),
    (1, list(range(2, 9))),
    (2, list(range(4, 17))),
    (4, list(range(8, 31))),
    (8, list(range(16, 61, 4))),
    (16, list(range(32, 121, 8))),
]
# What EKS adds to every pod's memory for the kubelet and its peers.
FARGATE_OVERHEAD_GIB = 0.25


def fargate_size(cpu, gib):
    """The (vCPU, GB) Fargate bills a pod requesting cpu cores and gib of
    memory: the smallest size that holds both, after the overhead."""
    gib += FARGATE_OVERHEAD_GIB
    for vcpu, memory in FARGATE_SIZES:
        if vcpu + 1e-9 < cpu:
            continue
        for m in memory:
            if m + 1e-9 >= gib:
                return vcpu, m
    raise ValueError(f"no Fargate size holds {cpu} vCPU and {gib} GiB")


def component_of(pod):
    m = POD_NAME.fullmatch(pod)
    return m.group(1) if m else pod


def alb_lcus(new_per_s, processed_gb_per_h, active=0.0, rule_evals_per_s=0.0):
    """Load balancer capacity units: the largest of the four dimensions an
    ALB is billed by. The first ten rule evaluations of a request are free,
    and the Gateway's routes need no more, so the last is usually 0."""
    return max(new_per_s / 25, active / 3000, processed_gb_per_h, rule_evals_per_s / 1000)


def cross_zone_fraction(zones=None):
    zones = ZONES if zones is None else zones
    return (zones - 1) / zones


# S3 operations by price, from Garage's api_endpoint label. Deletes, aborts
# and anything not listed are free.
S3_WRITES = {"PutObject", "CopyObject", "PostObject", "UploadPart", "UploadPartCopy",
             "CreateMultipartUpload", "CompleteMultipartUpload", "ListObjects", "ListObjectsV2",
             "ListMultipartUploads", "ListParts", "ListBuckets", "PutBucketWebsite",
             "PutBucketCors", "PutBucketLifecycleConfiguration"}
S3_READS = {"GetObject", "HeadObject", "HeadBucket", "GetBucketLocation", "GetBucketWebsite",
            "GetBucketCors", "GetBucketLifecycleConfiguration", "GetBucketVersioning"}


def s3_request_cost(by_endpoint, web_reads=0.0):
    """USD for S3 requests counted by Garage's endpoint names. Reads from
    the website endpoint (public images) are GETs."""
    writes = sum(n for e, n in by_endpoint.items() if e in S3_WRITES)
    reads = sum(n for e, n in by_endpoint.items() if e in S3_READS) + web_reads
    return writes / 1000 * PRICE_S3_WRITE_1000 + reads / 1000 * PRICE_S3_READ_1000


def bill(m, secs):
    """The bill for one level, from what measure_level found over its
    steady window of secs seconds. Returns rows per component, the shared
    charges among them, and the totals by kind of charge, all per hour.

    Per pod: Fargate compute at its billed size, and its volumes. Traffic
    between pods is counted where it is received, less what arrives from the
    Gateway (Envoy's bytes to each backend) and from the object store (S3 is
    free to read within a region), and a share (ZONES - 1) / ZONES of it is
    charged in both directions. The object store is S3: storage and
    requests. Shared: the control plane, the load balancer, and data out to
    the internet, which is what k6 received."""
    per_h = 3600 / secs
    gb = 1e9
    rows = {}

    def row(comp):
        return rows.setdefault(comp, {
            "pods": 0.0, "cpu": 0.0, "mem": 0.0, "vcpu": 0.0, "gb": 0.0, "compute": 0.0,
            "volume_gb": 0.0, "volume": 0.0, "internal_gb_h": 0.0, "cross_zone": 0.0, "s3": 0.0,
            "compute_unsized": 0.0})

    for comp, samples in m["pods"].items():
        r = row(comp)
        if comp == OBJECT_STORE or not samples:
            continue
        for step in samples:
            for cpu, mem in step:
                vcpu, gbs = fargate_size(cpu, mem)
                r["pods"] += 1
                r["cpu"] += cpu
                r["mem"] += mem
                r["vcpu"] += vcpu
                r["gb"] += gbs
        for k in ("pods", "cpu", "mem", "vcpu", "gb"):
            r[k] /= len(samples)
        r["compute"] = r["vcpu"] * PRICE_VCPU_HOUR + r["gb"] * PRICE_GIB_HOUR
        r["compute_unsized"] = cost_per_hour(r["cpu"], r["mem"])

    for comp, volumes in m["volumes"].items():
        if comp == OBJECT_STORE:
            continue
        r = row(comp)
        for size_gib, cls in volumes:
            r["volume_gb"] += size_gib
            price = PRICE_EFS_GB_MONTH if cls in RWX_CLASSES else PRICE_EBS_GB_MONTH
            r["volume"] += size_gib * price / HOURS_A_MONTH

    from_store = max(0.0, m["sent"].get(OBJECT_STORE, 0.0) - m["to_ingress"].get(OBJECT_STORE, 0.0))
    readers = [c for c in m["store_readers"] if c in m["received"]]
    for comp, received in m["received"].items():
        if comp == OBJECT_STORE:
            continue
        internal = received - m["from_ingress"].get(comp, 0.0)
        if comp in readers:
            internal -= from_store / len(readers)
        internal = max(0.0, internal)
        r = row(comp)
        r["internal_gb_h"] = internal / gb * per_h
        r["cross_zone"] = r["internal_gb_h"] * cross_zone_fraction() * 2 * PRICE_CROSS_ZONE_GB

    store = row(OBJECT_STORE)
    store["volume_gb"] = m["stored_bytes"] / gb
    store["s3"] = (m["stored_bytes"] / gb * PRICE_S3_GB_MONTH / HOURS_A_MONTH
                   + s3_request_cost(m["s3_requests"], m["s3_web_reads"]) * per_h)

    for r in rows.values():
        r["total"] = r["compute"] + r["volume"] + r["cross_zone"] + r["s3"]
        r["total_unsized"] = r["total"] - r["compute"] + r["compute_unsized"]

    processed = (m["k6_sent"] + m["k6_received"]) / gb * per_h
    lcus = alb_lcus(m["k6_connections"] / secs, processed)
    shared = {
        "load balancer": PRICE_ALB_HOUR + lcus * PRICE_LCU_HOUR,
        "internet egress": m["k6_received"] / gb * per_h * PRICE_EGRESS_GB,
        "control plane": PRICE_CLUSTER_HOUR,
    }
    totals = {
        "Compute": sum(r["compute"] for r in rows.values()),
        "Volumes": sum(r["volume"] for r in rows.values()),
        "Object storage": store["s3"],
        "Cross-zone traffic": sum(r["cross_zone"] for r in rows.values()),
        "Load balancer": shared["load balancer"],
        "Internet egress": shared["internet egress"],
        "Control plane": shared["control plane"],
    }
    extra = {"lcus": lcus, "processed_gb_h": processed,
             "compute_unsized": sum(r["compute_unsized"] for r in rows.values()),
             "egress_gb_h": m["k6_received"] / gb * per_h,
             "internal_gb_h": sum(r["internal_gb_h"] for r in rows.values())}
    return rows, shared, totals, extra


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


def component_cpu_used(end, secs):
    """Mean CPU used per component of the system under test over the secs
    before end."""
    used = f'namespace="{NAMESPACE}",pod!~"{EXCLUDE}",container!="",container!="POD"'
    cpu = with_component(f"rate(container_cpu_usage_seconds_total{{{used}}}[1m])")
    q = f"avg_over_time((sum by (component) ({cpu}))[{secs}s:30s])"
    return {r["metric"].get("component", ""): float(r["value"][1])
            for r in prom_cluster("/api/v1/query", {"query": q, "time": end})}


def hpa_at_max(end, secs):
    """Per component with an HPA, over the secs before end: the share of
    the time it ran at its most replicas, that most, and its peak. A build
    held at its ceiling found the ceiling's limit, not its own."""
    hpa = f'namespace="{NAMESPACE}"'
    current = f"max by (horizontalpodautoscaler) (kube_horizontalpodautoscaler_status_current_replicas{{{hpa}}})"
    most = f"max by (horizontalpodautoscaler) (kube_horizontalpodautoscaler_spec_max_replicas{{{hpa}}})"

    def per_hpa(q):
        return {r["metric"].get("horizontalpodautoscaler", "").removeprefix(f"{RELEASE}-"): float(r["value"][1])
                for r in prom_cluster("/api/v1/query", {"query": f"{q}[{secs}s:30s])", "time": end})}
    at_max = per_hpa(f"avg_over_time(({current} >= bool {most})")
    tops, peaks = per_hpa(f"max_over_time(({most})"), per_hpa(f"max_over_time(({current})")
    return {c: (f, tops.get(c, 0.0), peaks.get(c, 0.0)) for c, f in at_max.items()}


def read_hpa_max(path):
    """HPA_MAX_FILE's rows, as {(run, component): [(steady from, fraction at
    max, max replicas, peak replicas)]}."""
    saved = {}
    if not path:
        return saved
    with open(path, newline="") as f:
        for r in csv.DictReader(f):
            saved.setdefault((r["Run"], r["HPA"].removeprefix(f"{RELEASE}-")), []).append(
                (ts(r["Steady from"]).timestamp(), float(r["Fraction at max"]),
                 float(r["Max replicas"]), float(r["Peak replicas"])))
    return saved


def level_hpas(saved, run, first, end, secs):
    """A level's hpa_at_max: from HPA_MAX_FILE's rows for the run whose
    steady window starts within a minute of the level's, else from
    Prometheus."""
    rows = {comp: v[1:] for (r, comp), vs in saved.items() if r == run
            for v in vs if abs(v[0] - first) <= 60}
    return rows or hpa_at_max(end, secs)


def level_hosts(end, secs):
    """The busiest host and its peak CPU, and the workers' peak steal, over
    the secs before end: whether a level found the lab's ceiling rather
    than the build's."""
    busy = (f"max_over_time((1 - avg by (instance) (rate(node_cpu_seconds_total"
            f'{{instance=~"{HOST_NAMES}",mode="idle"}}[1m])))[{secs}s:30s])')
    peaks = {r["metric"].get("instance", ""): float(r["value"][1])
             for r in prom_cluster("/api/v1/query", {"query": busy, "time": end})}
    busiest = max(peaks, key=peaks.get) if peaks else ""
    steal = at(end, f'max(max_over_time((avg by (instance) (rate(node_cpu_seconds_total'
                    f'{{mode="steal",instance=~"{WORKERS}"}}[1m])))[{secs}s:30s]))')
    return {"busiest": busiest, "cpu_max": 100 * peaks.get(busiest, 0.0), "steal_max": 100 * steal}


# Components that read from the object store, whichever the build deploys:
# what they download is free within a region, so it is not cross-zone
# traffic. Transcode fetches each upload's source; in the monolith, the
# monolith does.
STORE_READERS = ENV("STORE_READERS", "transcode,monolith").split(",")


def measure_level(end, secs, lv, stored_bytes):
    """What bill() needs for the secs before end, from both Prometheus
    servers and k6's raw output (lv, read_raw's level)."""
    pods = f'namespace="{NAMESPACE}",pod!~"{EXCLUDE}"'
    # Only pods running at the time: the series is 0 for the others, which
    # would otherwise be billed as pods of no size.
    running = (f'(max by (namespace, pod) (kube_pod_status_phase{{{pods},'
               f'phase="Running"}}) == 1)')
    start = ts(end).timestamp() - secs
    rng = {"start": start, "end": ts(end).timestamp(), "step": "30"}

    def per_pod(resource):
        q = (f'sum by (pod) (kube_pod_container_resource_requests{{{pods},resource="{resource}"}}'
             f' * on (namespace, pod) group_left () {running})')
        return {r["metric"]["pod"]: {float(t): float(v) for t, v in r["values"]}
                for r in prom_cluster("/api/v1/query_range", dict(rng, query=q))}
    cpu, mem = per_pod("cpu"), per_pod("memory")
    steps = sorted(set().union(*cpu.values(), *mem.values())) if cpu else []
    by_comp = {}
    for pod in cpu:
        by_comp.setdefault(component_of(pod), []).append(pod)
    samples = {comp: [[(cpu[p][t], mem.get(p, {}).get(t, 0) / 2**30) for p in names if t in cpu[p]]
                      for t in steps] for comp, names in by_comp.items()}

    def instant(q, key):
        return {r["metric"].get(key, ""): float(r["value"][1])
                for r in prom_cluster("/api/v1/query", {"query": q, "time": end})}
    claims = prom_cluster("/api/v1/query", {"query": (
        f"kube_pod_spec_volumes_persistentvolumeclaims_info{{{pods}}}"
        f" * on (namespace, pod) group_left () {running}"), "time": end})
    size = instant(f'kube_persistentvolumeclaim_resource_requests_storage_bytes{{namespace="{NAMESPACE}"}}',
                   "persistentvolumeclaim")
    cls = {r["metric"]["persistentvolumeclaim"]: r["metric"].get("storageclass", "")
           for r in prom_cluster("/api/v1/query", {"query": (
               f'kube_persistentvolumeclaim_info{{namespace="{NAMESPACE}"}}'), "time": end})}
    volumes, seen, raw_volumes = {}, set(), []
    # A claim several components mount is billed once, to the first by name.
    for c in sorted(claims, key=lambda r: r["metric"]["pod"]):
        claim = c["metric"]["persistentvolumeclaim"]
        if claim in seen:
            continue
        seen.add(claim)
        comp = component_of(c["metric"]["pod"])
        volumes.setdefault(comp, []).append((size.get(claim, 0) / 2**30, cls.get(claim, "")))
        raw_volumes.append((claim, comp, size.get(claim, 0) / 2**30, cls.get(claim, "")))

    # Per pod, for the raw tables, summed per component for the bill.
    def net(direction):
        return instant(f'sum by (pod) (increase(container_network_{direction}_bytes_total'
                       f'{{{pods},interface="eth0"}}[{secs}s]))', "pod")

    def per_comp(by_pod):
        out = {}
        for pod, v in by_pod.items():
            out[component_of(pod)] = out.get(component_of(pod), 0) + v
        return out

    def envoy(direction):
        q = (f'sum by (envoy_cluster_name) (increase(envoy_cluster_upstream_cx_{direction}_bytes_total'
             f'{{envoy_cluster_name=~".*/{NAMESPACE}_{RELEASE}-.*"}}[{secs}s]))')
        out = {}
        for name, v in instant(q, "envoy_cluster_name").items():
            m = re.search(rf"/{NAMESPACE}_{RELEASE}-(.+)_[0-9]+$", name)
            if m:
                out[m.group(1)] = out.get(m.group(1), 0) + v
        return out

    s3 = {r["metric"].get("api_endpoint", ""): float(r["value"][1]) for r in prom_streamy(
        "/api/v1/query", {"query": f"sum by (api_endpoint) (increase(api_s3_request_counter[{secs}s]))",
                          "time": end})}
    web = prom_streamy("/api/v1/query", {"query": f"sum(increase(web_request_counter[{secs}s]))",
                                         "time": end})
    rx_pods, tx_pods = net("receive"), net("transmit")
    received = per_comp(rx_pods)
    from_ingress, to_ingress = envoy("tx"), envoy("rx")
    return {
        "pods": samples, "volumes": volumes,
        "received": received, "sent": per_comp(tx_pods),
        "from_ingress": from_ingress, "to_ingress": to_ingress,
        "store_readers": [c for c in STORE_READERS if c in received][:1],
        "stored_bytes": stored_bytes, "s3_requests": s3, "s3_web_reads": scalar(web),
        "k6_sent": lv["sent"], "k6_received": lv["received"], "k6_connections": lv["connections"],
        # What the bill was made from, unpriced and unrounded, for
        # recalculating it under other rules (raw/ in the export).
        "raw": {
            "pod_requests": [(t, pod, component_of(pod), cpu[pod][t], mem.get(pod, {}).get(t, 0) / 2**30)
                             for pod in sorted(cpu) for t in steps if t in cpu[pod]],
            "pod_network": [(pod, component_of(pod), rx_pods.get(pod, 0), tx_pods.get(pod, 0))
                            for pod in sorted(set(rx_pods) | set(tx_pods))],
            "volumes": raw_volumes,
            "ingress": [(b, from_ingress.get(b, 0), to_ingress.get(b, 0))
                        for b in sorted(set(from_ingress) | set(to_ingress))],
            "s3": sorted(s3.items()) + [("(website reads)", scalar(web))],
        },
    }


def stored_at(snaps, t):
    """Bytes in the object store at time t, between the run's snapshots."""
    if not snaps:
        return 0.0
    points = sorted((ts(s["taken"]).timestamp(), sum(b["bytes"] for b in s["buckets"].values()))
                    for s in snaps)
    if t <= points[0][0] or len(points) == 1:
        return points[0][1]
    if t >= points[-1][0]:
        return points[-1][1]
    (t0, b0), (t1, b1) = points[0], points[-1]
    return b0 + (b1 - b0) * (t - t0) / (t1 - t0)


def data_rows(run, start, end):
    """data.csv's rows: each table, database, bucket and store, before and
    after."""
    if not start and not end:
        return []
    a, b = start or {}, end or {}
    rows = []

    def add(kind, name, measure, x, y, bookkeeping=""):
        rows.append({"Run": run, "Architecture": (a or b).get("architecture", ""), "Kind": kind,
                     "Name": name, "Measure": measure, "Start": "" if x is None else x,
                     "End": "" if y is None else y, "Change": "" if x is None or y is None else y - x,
                     "Bookkeeping": bookkeeping})
    for t in sorted(set(a.get("tables", {})) | set(b.get("tables", {}))):
        add("table", t, "rows", a.get("tables", {}).get(t), b.get("tables", {}).get(t),
            "yes" if BOOKKEEPING.search(t.split(".", 1)[-1]) else "no")
    for d in sorted(set(a.get("databases", {})) | set(b.get("databases", {}))):
        add("database", d, "bytes", a.get("databases", {}).get(d), b.get("databases", {}).get(d))
    for k in sorted(set(a.get("buckets", {})) | set(b.get("buckets", {}))):
        for measure in ("objects", "bytes"):
            add("bucket", k, measure, (a.get("buckets", {}).get(k) or {}).get(measure),
                (b.get("buckets", {}).get(k) or {}).get(measure))
    for store, measures in (("valkey", ("keys", "used_memory")), ("nats", ("messages", "bytes"))):
        for measure in measures:
            add(store, store, measure, (a.get(store) or {}).get(measure), (b.get(store) or {}).get(measure))
    return rows


# As data.py's: tables that record the machinery rather than the data.
BOOKKEEPING = re.compile(r"(^|_)(outbox|processed_events|jobs|index_state|credential_cleanups|"
                         r"object_deletions|deleted_videos|erased_accounts)$")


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
    profiles = read(PROFILES_JS)
    base_budgets = parse_budgets(profiles)
    service_budgets = {**base_budgets, **parse_budgets(profiles, "SERVICE_LATENCY")}
    routes = parse_routes(read(ROUTES_GO))
    tables = {k: [] for k in ("runs", "endpoints", "live_store", "resources", "noise",
                              "levels", "level_endpoints", "components", "data", "validity",
                              "pooled_levels", "pooled_endpoints", "level_services",
                              "pooled_services")}
    # Each architecture's levels, from its valid runs only.
    pooled = {}
    reference = read(ENV("REFERENCE_SNAPSHOT", f"{results}/reference.data-start.json"), None)
    reference = json.loads(reference) if reference else None
    raw = {k: [] for k in ("pod_requests", "pod_network", "volumes", "ingress", "s3_requests",
                           "client")}
    os.makedirs(f"{out}/timeseries", exist_ok=True)
    saved_hpas = read_hpa_max(HPA_MAX_FILE)

    for run in runs:
        summary = json.loads(read(f"{results}/{run}.json"))["metrics"]
        start, end = read(f"{results}/{run}.start"), read(f"{results}/{run}.end")
        t0, t1 = ts(start), ts(end)
        secs = int((t1 - t0).total_seconds())
        win = f"{secs}s"
        s = parse_settings(read(f"{results}/{run}.args", ""))
        hot = s["HOT"] if s["MIX"] == "service" else ""
        budgets = service_budgets if hot else base_budgets
        sel = f'run_id="{run}"'
        raw_path = f"{results}/{run}.csv.gz"
        before, after = (json.loads(read(f"{results}/{run}.data-{w}.json", "null"))
                         for w in ("start", "end"))
        snaps = [x for x in (before, after) if x]
        tables["data"] += data_rows(run, before, after)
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

        # Transcoding left over when the run ended, finished during the
        # settle before the end snapshot: how long it went on, what it cost
        # (the bill, as a level's, for the system under test as it ran then,
        # with no load on it), and what transcoding used meanwhile. The
        # levels share the cost out below.
        jobs = (after or {}).get("transcode_jobs")
        drain_usd = 0.0
        if jobs is not None:
            d = transcode_drain(jobs, t0.timestamp(), t1.timestamp())
            drain = {"Transcode jobs": d["jobs"], "Transcodes unfinished at end": d["unfinished_at_end"],
                     "Transcodes never finished": d["never_finished"],
                     "Transcode drain (s)": f'{d["drain_s"]:.0f}',
                     "Transcode drain cost (USD)": "0", "Transcoding CPU in drain (core-s)": "0"}
            secs_d = d["drain_s"]
            if secs_d > 0:
                # Measured over at least a minute, Prometheus's resolution
                # here, and billed for the drain's own length.
                window = max(60, int(secs_d))
                drain_end = iso(t1.timestamp() + window)
                idle = {"sent": 0, "received": 0, "connections": 0}
                _, _, totals, _ = bill(measure_level(drain_end, window, idle,
                                                     stored_at(snaps, t1.timestamp())), window)
                drain_usd = sum(totals.values()) * secs_d / 3600
                comp = "monolith" if s["ARCHITECTURE"] == "monolith" else "transcode"
                cpu_q = with_component(
                    f'rate(container_cpu_usage_seconds_total{{namespace="{NAMESPACE}",pod!~"{EXCLUDE}",'
                    f'container!="",container!="POD"}}[1m])')
                busy = {x["metric"].get("component"): float(x["value"][1]) for x in prom_cluster(
                    "/api/v1/query", {"query": f"avg_over_time((sum by (component) ({cpu_q}))[{window}s:30s])",
                                      "time": drain_end})}.get(comp, 0.0)
                drain.update({
                    "Transcode drain cost (USD)": f"{drain_usd:.4f}",
                    "Transcoding CPU in drain (core-s)": f"{busy * secs_d:.0f}"})
            tables["runs"][-1].update(drain)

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

        # Every component the build ran, by pod name: the monolith, or each
        # service and the gateway, and the stores beside them.
        podsel = f'namespace="{NAMESPACE}",pod!~"{EXCLUDE}",container!="",container!="POD"'
        cpu = with_component(f"rate(container_cpu_usage_seconds_total{{{podsel}}}[1m])")
        mem = with_component(f"container_memory_working_set_bytes{{{podsel}}}")

        def by_comp(q):
            return {r["metric"].get("component", ""): float(r["value"][1]) for r in cq(q)}
        stats = {
            "CPU mean (cores)": (by_comp(f"avg_over_time((sum by (component) ({cpu}))[{win}:30s])"), 1, 2),
            "CPU max (cores)": (by_comp(f"max_over_time((sum by (component) ({cpu}))[{win}:30s])"), 1, 2),
            "Memory mean (MiB)": (by_comp(f"avg_over_time((sum by (component) ({mem}))[{win}:30s])"), 2**20, 0),
            "Memory max (MiB)": (by_comp(f"max_over_time((sum by (component) ({mem}))[{win}:30s])"), 2**20, 0),
        }
        for comp in sorted(set().union(*(v for v, _, _ in stats.values()))):
            tables["resources"].append({"Run": run, "Component": comp, **{
                col: f"{v.get(comp, 0) / unit:.{digits}f}" for col, (v, unit, digits) in stats.items()}})

        def busy(inst):
            return scalar(cq(f'max_over_time((1 - avg(rate(node_cpu_seconds_total{{instance="{inst}",'
                             f'mode="idle"}}[1m])))[{win}:30s])'))
        leaders = round(scalar(cq(f"sum(increase(etcd_server_leader_changes_seen_total[{win}]))")))
        tables["noise"].append({
            "Run": run,
            "etcd leader changes": leaders,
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
        span = max(1, int(steady))
        # The drain's cost, shared out by the transcodes each level left
        # unfinished, and spread over the level's steady window: what it adds
        # an hour to serve that rate, its work finished.
        shares = drain_shares(jobs or [], t0.timestamp(), t1.timestamp(),
                              {rps: lv["first"] + span for rps, lv in levels.items()})
        left = sum(shares.values())
        run_levels = {}
        hot_shares = {}
        for rps in sorted(levels):
            lv = levels[rps]
            # A run STOP_AT ended (services.sh CALIBRATE=1) stops partway
            # through its last level: that level's window is what it ran.
            span = max(1, int(steady))
            partial = lv["last"] - lv["first"] + 1 < 0.9 * span
            if partial:
                span = max(1, lv["last"] - lv["first"] + 1)
            achieved = lv["requests"] / span
            failed_ratio = lv["failed"] / lv["requests"] if lv["requests"] else 0.0
            endpoints = {name: m for (metric, name), m in lv["trends"].items()
                         if metric == "http_req_duration"}
            scheduled = lv["iterations"] + lv["dropped"]
            dropped_ratio = lv["dropped"] / scheduled if scheduled else 0.0
            ok, missed = judge(endpoints, budgets, failed_ratio, dropped_ratio)
            end_iso = iso(lv["first"] + span)
            r = sut_resources(end_iso, span)
            requested_cost = cost_per_hour(r["cpu_requested"], r["mem_requested"])
            stored = stored_at(snaps, lv["first"] + span / 2)
            measured = measure_level(end_iso, span, lv, stored)
            comps, shared, totals, extra = bill(measured, span)
            key = {"Run": run, "Architecture": s["ARCHITECTURE"], "Level (req/s)": f"{rps:g}"}
            m = measured["raw"]
            raw["pod_requests"] += [{**key, "Time (UTC)": iso(t), "Pod": pod, "Component": comp,
                                     "CPU requested (cores)": f"{c:.3f}", "Memory requested (GiB)": f"{g:.4f}"}
                                    for t, pod, comp, c, g in m["pod_requests"]]
            raw["pod_network"] += [{**key, "Pod": pod, "Component": comp, "Received (bytes)": f"{rx:.0f}",
                                    "Sent (bytes)": f"{tx:.0f}"} for pod, comp, rx, tx in m["pod_network"]]
            raw["volumes"] += [{**key, "Claim": claim, "Component": comp, "Size (GiB)": f"{gib:g}",
                                "Storage class": sc} for claim, comp, gib, sc in m["volumes"]]
            raw["ingress"] += [{**key, "Backend": b, "Gateway to backend (bytes)": f"{tx:.0f}",
                                "Backend to Gateway (bytes)": f"{rx:.0f}"} for b, tx, rx in m["ingress"]]
            raw["s3_requests"] += [{**key, "Operation": op, "Requests": f"{n:.0f}"} for op, n in m["s3"]]
            raw["client"].append({**key, "Window (s)": span, "Steady from (UTC)": iso(lv["first"]),
                                  "Steady to (UTC)": end_iso, "Requests": lv["requests"],
                                  "Sent (bytes)": f'{lv["sent"]:.0f}', "Received (bytes)": f'{lv["received"]:.0f}',
                                  "New connections": lv["connections"], "Object store (bytes)": f"{stored:.0f}"})
            drain_share = drain_usd * shares[rps] / left if left else 0.0
            totals["Transcode drain"] = drain_share * 3600 / span
            cost = sum(totals.values())
            # The same bill with each pod's compute at what it requested,
            # without Fargate's sizes: its overhead, its smallest size and
            # its rounding up, which weigh on many small pods most. What
            # the pricing model costs a build, apart from its architecture.
            cost_unsized = cost - totals["Compute"] + extra["compute_unsized"]
            run_levels[rps] = {"run": run, "lv": lv, "cost": cost, "cost_unsized": cost_unsized,
                               "cpu_used": r["cpu_used"],
                               "cpu_requested": r["cpu_requested"], "pods": r["pods"],
                               "achieved": achieved, "dropped_ratio": dropped_ratio,
                               "budgets": budgets, "hot": hot}
            by_service = service_shares(lv["names"], routes)
            for svc in sorted(by_service, key=lambda k: -by_service[k]):
                tables["level_services"].append({
                    "Run": run, "Architecture": s["ARCHITECTURE"], "Level (req/s)": f"{rps:g}",
                    "Service": svc, "Requests": by_service[svc],
                    "Share (%)": f'{100 * by_service[svc] / lv["requests"]:.2f}' if lv["requests"] else ""})
            hot_latency = None
            if hot:
                hot_shares[rps] = by_service.get(hot, 0) / lv["requests"] if lv["requests"] else 0.0
                hot_latency = trend([v for (metric, name), values in lv["samples"].items()
                                     if metric == "http_req_duration" and service_of(name, routes) == hot
                                     for v in values] or [0.0])
            hosts = level_hosts(end_iso, span)
            run_levels[rps]["host_cpu_max"] = hosts["cpu_max"]
            hpas = level_hpas(saved_hpas, run, lv["first"], end_iso, span)
            # The component the hot path loads: the monolith, or the service.
            hot_hpa = hpas.get("monolith" if s["ARCHITECTURE"] == "monolith" else hot) if hot else None
            run_levels[rps]["hot_at_max"] = hot_hpa[0] if hot_hpa else None
            coll = collateral(endpoints, budgets, routes, hot, lv["names"], lv["failed_names"]) if hot else None
            hb = endpoints.get(HEARTBEAT)
            waits = sorted(turnaround((after or {}).get("transcode_jobs") or [], lv["first"], lv["first"] + span))
            tables["levels"].append({
                "Run": run, "Architecture": s["ARCHITECTURE"], "Level (req/s)": f"{rps:g}",
                "Achieved (req/s)": f"{achieved:.1f}", "Failed (%)": f"{100 * failed_ratio:.3f}",
                "Dropped iterations": int(lv["dropped"]),
                "Dropped (%)": f"{100 * dropped_ratio:.3f}",
                "Heartbeat p95 (ms)": ms(hb["p(95)"]) if hb else "",
                "Heartbeat p99 (ms)": ms(hb["p(99)"]) if hb else "",
                "Hot service": hot,
                "Hot share (%)": f"{100 * hot_shares[rps]:.2f}" if hot else "",
                "Hot p95 (ms)": ms(hot_latency["p(95)"]) if hot_latency else "",
                "Hot p99 (ms)": ms(hot_latency["p(99)"]) if hot_latency else "",
                "Partial": "yes" if partial else "",
                "Busiest host": hosts["busiest"],
                "Busiest host CPU max (%)": f'{hosts["cpu_max"]:.0f}',
                "Worker steal max (%)": f'{hosts["steal_max"]:.1f}',
                "Transcodes": len(waits),
                "Transcode p50 (s)": f"{quantile(waits, 0.5):.1f}" if waits else "",
                "Transcode p95 (s)": f"{quantile(waits, 0.95):.1f}" if waits else "",
                "Transcodes left at end": shares[rps],
                "Transcode drain share (USD)": f"{drain_share:.4f}",
                "Budgets met": "yes" if ok else "no", "Budgets missed": "; ".join(missed),
                **collateral_columns(coll, hosts["cpu_max"]),
                "Hot time at max replicas (%)": f"{100 * hot_hpa[0]:.1f}" if hot_hpa else "",
                "Pods": f'{r["pods"]:.1f}',
                "CPU requested (cores)": f'{r["cpu_requested"]:.2f}',
                "Memory requested (GiB)": f'{r["mem_requested"]:.2f}',
                "CPU used (cores)": f'{r["cpu_used"]:.2f}',
                "Memory used (GiB)": f'{r["mem_used"]:.2f}',
                "Cost (USD/h)": f"{cost:.4f}",
                "Cost per million requests (USD)": f"{cost / (achieved * 3600) * 1e6:.4f}" if achieved else "",
                "Cost without Fargate sizing (USD/h)": f"{cost_unsized:.4f}",
                **{f"{kind} (USD/h)": f"{v:.4f}" for kind, v in totals.items()},
                "Fargate vCPU": f'{sum(c["vcpu"] for c in comps.values()):.2f}',
                "Fargate GB": f'{sum(c["gb"] for c in comps.values()):.2f}',
                "Cost at requests (USD/h)": f"{requested_cost:.4f}",
                "Internal traffic (GB/h)": f'{extra["internal_gb_h"]:.3f}',
                "Internet egress (GB/h)": f'{extra["egress_gb_h"]:.3f}',
                "LCUs": f'{extra["lcus"]:.3f}',
                "Steady from (UTC)": iso(lv["first"]), "Steady to (UTC)": iso(lv["first"] + span),
            })
            used = component_cpu_used(end_iso, span)
            for comp in sorted(comps):
                c = comps[comp]
                tables["components"].append({
                    "Run": run, "Architecture": s["ARCHITECTURE"], "Level (req/s)": f"{rps:g}",
                    "Component": comp, "Pods": f'{c["pods"]:.1f}',
                    "CPU requested (cores)": f'{c["cpu"]:.2f}', "Memory requested (GiB)": f'{c["mem"]:.2f}',
                    "CPU used (cores)": f'{used.get(comp, 0):.2f}',
                    **({"Max replicas": f"{hpas[comp][1]:.0f}", "Peak replicas": f"{hpas[comp][2]:.0f}",
                        "Time at max replicas (%)": f"{100 * hpas[comp][0]:.1f}"} if comp in hpas else
                       {"Max replicas": "", "Peak replicas": "", "Time at max replicas (%)": ""}),
                    "Fargate vCPU": f'{c["vcpu"]:.2f}', "Fargate GB": f'{c["gb"]:.2f}',
                    "Compute (USD/h)": f'{c["compute"]:.4f}',
                    "Storage (GB)": f'{c["volume_gb"]:.2f}', "Volumes (USD/h)": f'{c["volume"]:.5f}',
                    "Object storage (USD/h)": f'{c["s3"]:.5f}',
                    "Internal traffic received (GB/h)": f'{c["internal_gb_h"]:.3f}',
                    "Cross-zone traffic (USD/h)": f'{c["cross_zone"]:.5f}',
                    "Total (USD/h)": f'{c["total"]:.4f}',
                    "Compute without Fargate sizing (USD/h)": f'{c["compute_unsized"]:.4f}',
                    "Total without Fargate sizing (USD/h)": f'{c["total_unsized"]:.4f}',
                })
            for name, v in shared.items():
                tables["components"].append({
                    "Run": run, "Architecture": s["ARCHITECTURE"], "Level (req/s)": f"{rps:g}",
                    "Component": f"({name})", "Total (USD/h)": f"{v:.4f}"})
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

        restarts = round(scalar(cq(
            f'sum(increase(kube_pod_container_status_restarts_total{{namespace="{NAMESPACE}",'
            f'pod!~"{EXCLUDE}"}}[{win}]))')))
        jwks = tuple(json.loads(read(f"{results}/{run}.jwks-{w}.json", "null")) for w in ("start", "end"))
        prep = json.loads(read(f"{results}/{run}.prep.json", "null"))
        data_diff = differences(reference, before) if reference and before else []
        reasons = validity(leaders, restarts, {rps: v["dropped_ratio"] for rps, v in run_levels.items()},
                           jwks, prep, data_diff, (hot, hot_shares) if hot else None)
        tables["validity"].append({"Run": run, "Architecture": s["ARCHITECTURE"],
                                   "Valid": "no" if reasons else "yes", "Reasons": "; ".join(reasons),
                                   "Start data checked": "yes" if reference and before else "no",
                                   "Keys checked": "yes" if None not in jwks else "no"})
        if not reasons:
            for rps, v in run_levels.items():
                pooled.setdefault((s["ARCHITECTURE"], rps), []).append(v)

        timeseries(out, run, start, end, t0, sel)

    for (arch, rps), runs in sorted(pooled.items()):
        budgets = runs[0]["budgets"]
        hot = runs[0]["hot"]
        p = pool(runs, budgets, routes)
        key = {"Architecture": arch, "Level (req/s)": f"{rps:g}", "Runs": len(runs),
               "Run IDs": " ".join(r["run"] for r in runs)}
        h = p["services"].get(hot) if hot else None
        hl = h["latency"] if h else None
        host_cpu_max = max(r.get("host_cpu_max", 0.0) for r in runs)
        at_max = [r["hot_at_max"] for r in runs if r.get("hot_at_max") is not None]
        coll = collateral(p["endpoints"], budgets, routes, hot, p["names"], p["failed_names"]) if hot else None
        tables["pooled_levels"].append({
            **key, "Requests": p["requests"], "Failed (%)": f'{100 * p["failed_ratio"]:.3f}',
            "Dropped (%)": f'{100 * p["dropped_ratio"]:.3f}',
            "Budgets met": "yes" if p["ok"] else "no", "Budgets missed": "; ".join(p["missed"]),
            **{f"{label} {q}": f"{v:.{digits}f}"
               for k, label, digits in (("achieved", "Achieved (req/s)", 1), ("cost", "Cost (USD/h)", 4),
                                        ("cost_unsized", "Cost without Fargate sizing (USD/h)", 4),
                                        ("cpu_used", "CPU used (cores)", 2),
                                        ("cpu_requested", "CPU requested (cores)", 2),
                                        ("pods", "Pods", 1))
               for q, v in zip(("Q1", "median", "Q3"), p[k])},
            "Hot service": hot,
            "Hot share (%)": f'{100 * h["share"]:.2f}' if h else "",
            "Hot p95 (ms)": ms(hl["p(95)"]) if hl else "",
            "Hot p99 (ms)": ms(hl["p(99)"]) if hl else "",
            "Busiest host CPU max (%)": f"{host_cpu_max:.0f}",
            **collateral_columns(coll, host_cpu_max),
            "Hot time at max replicas (%) max": f"{100 * max(at_max):.1f}" if at_max else "",
        })
        for svc in sorted(p["services"], key=lambda k: -p["services"][k]["requests"]):
            v = p["services"][svc]
            lat = v["latency"]
            tables["pooled_services"].append({
                **key, "Service": svc, "Requests": v["requests"], "Share (%)": f'{100 * v["share"]:.2f}',
                "p50 (ms)": ms(lat["med"]) if lat else "", "p95 (ms)": ms(lat["p(95)"]) if lat else "",
                "p99 (ms)": ms(lat["p(99)"]) if lat else ""})
        for name in sorted(p["endpoints"]):
            m, limits = p["endpoints"][name], budgets.get(name, [])
            row = {**key, "Endpoint": name, "Requests": m["count"], "p50 (ms)": ms(m["med"]),
                   "p95 (ms)": ms(m["p(95)"]), "p99 (ms)": ms(m["p(99)"]),
                   "Budget": ", ".join(f"{st}<{lim:g}" for st, lim in limits),
                   "Met": ("" if not limits or m["count"] < MIN_SAMPLES else
                           "yes" if all(m[st] < lim for st, lim in limits) else "no")}
            for st in ("p(95)", "p(99)"):
                q1, med, q3 = spread([t[st] for t in p["per_run"][name]])
                row.update({f"Run {st} Q1 (ms)": ms(q1), f"Run {st} median (ms)": ms(med),
                            f"Run {st} Q3 (ms)": ms(q3)})
            tables["pooled_endpoints"].append(row)

    for name, rows in tables.items():
        write(f"{out}/{name}.csv", rows)
    os.makedirs(f"{out}/raw", exist_ok=True)
    for name, rows in raw.items():
        write(f"{out}/raw/{name}.csv", rows)
    write(f"{out}/raw/prices.csv", prices())


def prices():
    """The prices and rules the bill used, to recalculate it from raw/."""
    return [{"Setting": k, "Value": v} for k, v in (
        ("PRICE_VCPU_HOUR", PRICE_VCPU_HOUR), ("PRICE_GIB_HOUR", PRICE_GIB_HOUR),
        ("PRICE_CLUSTER_HOUR", PRICE_CLUSTER_HOUR), ("PRICE_EBS_GB_MONTH", PRICE_EBS_GB_MONTH),
        ("PRICE_EFS_GB_MONTH", PRICE_EFS_GB_MONTH), ("RWX_CLASSES", ",".join(RWX_CLASSES)),
        ("PRICE_S3_GB_MONTH", PRICE_S3_GB_MONTH), ("PRICE_S3_WRITE_1000", PRICE_S3_WRITE_1000),
        ("PRICE_S3_READ_1000", PRICE_S3_READ_1000), ("PRICE_ALB_HOUR", PRICE_ALB_HOUR),
        ("PRICE_LCU_HOUR", PRICE_LCU_HOUR), ("PRICE_EGRESS_GB", PRICE_EGRESS_GB),
        ("PRICE_CROSS_ZONE_GB", PRICE_CROSS_ZONE_GB), ("ZONES", ZONES), ("HOURS_A_MONTH", HOURS_A_MONTH),
        ("FARGATE_OVERHEAD_GIB", FARGATE_OVERHEAD_GIB),
        ("FARGATE_SIZES", "; ".join(f"{v} vCPU: {', '.join(f'{g:g}' for g in m)} GB" for v, m in FARGATE_SIZES)),
        ("S3_WRITES", " ".join(sorted(S3_WRITES))), ("S3_READS", " ".join(sorted(S3_READS))),
        ("STORE_READERS", ",".join(STORE_READERS)))]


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
