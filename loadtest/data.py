#!/usr/bin/env python3
"""Puts the system under test back to the same data before a run, and
records how much data it holds, so that runs against the two builds start
from the same data and their end states can be compared.

  data.py reset                  empty every Streamy database, Valkey and
                                 NATS, replace Garage's volume with an empty
                                 one, then restart the API's pods
  data.py settle                 wait until the data stops changing (events
                                 still in flight, transcodes) and no
                                 transcode job is unfinished; SETTLE_TIMEOUT
                                 seconds at most (3600)
  data.py snapshot OUT.json      rows per table, bytes per database, objects
                                 and bytes per bucket, Valkey's keys and
                                 NATS's messages, and when each transcode
                                 job was queued and finished
  data.py compare REF.json NEW.json
                                 exit 1 if NEW holds other data than REF:
                                 rows per table outside the bookkeeping, or
                                 objects per bucket

A levels run is then (loadtest/README.md, "Same data in every run"):

  data.py reset
  k6 run -e SEED_PHASE=content seed.js && k6 run -e SEED_PHASE=engagement seed.js
  data.py settle && data.py snapshot results/RUN_ID.data-start.json
  ./run.sh RUN_ID -e PROFILE=levels ...
  data.py settle && data.py snapshot results/RUN_ID.data-end.json

reset keeps the schemas, each module's schema_migrations and the categories
its migrations seed, so no migration has to run again. Both builds share the
PostgreSQL server, so it empties both builds' databases, not only the one
deployed.

Talks to the cluster with kubectl (KUBECTL, SUT_NAMESPACE as in
analysis/export_runs.py), and to Garage's S3 API through a port-forward,
with the release's own access key.

Garage is not emptied object by object: it keeps a tombstone of every
deleted object for a day, and a listing still steps over them. After a few
resets the object table held seventy entries for every live object, a
listing at 40 req/s took 0.6 s where it had taken 0.16, and every run was
slower than the one before it. reset gives it a new, empty volume instead,
and sets it up again with the chart's own bootstrap Job.
"""

import base64
import datetime as dt
import hashlib
import hmac
import json
import os
import re
import socket
import subprocess
import sys
import time
import urllib.error
import urllib.parse
import urllib.request
import xml.etree.ElementTree as ET

ENV = os.environ.get
KUBECTL = ENV("KUBECTL", "kubectl")
NAMESPACE = ENV("SUT_NAMESPACE", "streamy")
RELEASE = ENV("RELEASE", "streamy")
PG_POD = f"{RELEASE}-postgresql-0"
PG_USER = ENV("PG_USER", "streamy")
# Rows reset leaves: migration bookkeeping, and reference data the
# migrations insert (migrations/video/*_seed_categories.sql).
KEEP = {"schema_migrations"}
KEEP_QUALIFIED = {"video.categories"}
# Tables that record the machinery rather than the data: queues, dedup
# records, job leases, applied migrations, the analytics rollup's windows.
# They differ between the builds by design (the micro-services build relays
# every event through NATS, and keeps a database, and its migrations, per
# service), or with the clock (a seed that crosses an hour has a rollup
# window more), so they are reported but not compared.
BOOKKEEPING = re.compile(r"(^|_)(outbox|processed_events|jobs|index_state|credential_cleanups|"
                         r"object_deletions|deleted_videos|erased_accounts|schema_migrations|"
                         r"rollup_windows)$")
# Projections whose row counts depend on when a scheduled job last ran,
# not on the data: recommendations' decay job, which each of its pods (or
# the monolith's) queues when it starts and then every hour, deletes the
# affinities below MinWeight, a dislike's among them; its trending job
# (every 5 minutes) and co-visitation job (every 15) rebuild their tables
# from the views; analytics' rollup builds the hourly and daily tables
# from the raw events, and its maintenance prunes the realtime window.
# Whether one ran between the seed and the snapshot is chance: a scale-up
# during the seed starts a pod, and settle can return before a job's next
# tick (cal-1: trending 200 rows in the reference, 0 at a run's start).
# They are reported, and waited for by settle, but not compared, so that
# the check stops a series only on the data itself: the views, ratings and
# raw events they are built from are compared.
UNSTABLE = {
    "recommendation.affinities",
    "recommendation.trending",
    "recommendation.trending_snapshots",
    "recommendation.covisitation",
    "analytics.channel_hourly",
    "analytics.channel_daily",
    "analytics.video_hourly",
    "analytics.video_daily",
    "analytics.demographic_daily",
    "analytics.retention_daily",
    "analytics.traffic_daily",
    "analytics.realtime_views",
}
# The pods holding no data of their own, replaced after a reset so that no
# cache outlives the data it was built from.
STATELESS = re.compile(rf"{RELEASE}-(monolith|gateway|auth|users|video|transcode|playback|engagement|"
                       r"comments|playlists|search|feed|notifications|analytics|recommendations)$")
# The private and the public bucket (the chart's storage.bucket and
# storage.publicBucket). Not ListBuckets: Garage lists each alias of the
# public bucket as a bucket of its own.
BUCKETS = ENV("BUCKETS", f"{RELEASE},{RELEASE}-public").split(",")
S3_REGION = "us-east-1"
S3_PORT = int(ENV("S3_LOCAL_PORT", "39000"))
# How long reset waits after the restart, for the Gateway to stop sending to
# the pods it replaced (reset, below).
DRAIN_SECONDS = int(ENV("DRAIN_SECONDS", "60"))
GARAGE_POD = f"{RELEASE}-garage-0"
GARAGE_PVC = f"data-{GARAGE_POD}"
# The chart's bootstrap Job, a hook of the last sync, which reset runs again
# on the new volume.
GARAGE_BOOTSTRAP = f"{RELEASE}-garage-bootstrap"


def kubectl(*args, stdin=None):
    return subprocess.run([KUBECTL, "-n", NAMESPACE, *args], input=stdin, check=True,
                          capture_output=True, text=True).stdout


def psql(db, sql):
    out = kubectl("exec", "-i", PG_POD, "--", "psql", "-U", PG_USER, "-d", db,
                  "-v", "ON_ERROR_STOP=1", "-AtF", "\t", "-f", "-", stdin=sql)
    return [line.split("\t") for line in out.splitlines() if line]


def databases():
    return [r[0] for r in psql("postgres", "select datname from pg_database "
                               "where not datistemplate and datname <> 'postgres' order by 1")]


def tables(db):
    """Every table's qualified name, parents of partitions but not the
    partitions themselves, whose rows the parent already counts."""
    rows = psql(db, """
        select n.nspname || '.' || c.relname from pg_class c
        join pg_namespace n on n.oid = c.relnamespace
        where c.relkind in ('r', 'p') and not c.relispartition
          and n.nspname not in ('pg_catalog', 'information_schema') order by 1""")
    return [r[0] for r in rows]


def kept(table):
    return table in KEEP_QUALIFIED or table.split(".", 1)[1] in KEEP


def secret(name, key):
    return base64.b64decode(kubectl("get", "secret", name, "-o", f"jsonpath={{.data.{key}}}")).decode()


# Garage, over S3 ------------------------------------------------------------

class S3:
    """Just enough of S3 for listing, signed with SigV4."""

    def __init__(self, endpoint, access, secret_key):
        self.endpoint, self.access, self.secret = endpoint, access, secret_key

    def request(self, method, path, query=None, body=b""):
        query = query or {}
        now = dt.datetime.now(dt.timezone.utc)
        amz_date, day = now.strftime("%Y%m%dT%H%M%SZ"), now.strftime("%Y%m%d")
        host = urllib.parse.urlparse(self.endpoint).netloc
        payload = hashlib.sha256(body).hexdigest()
        qs = "&".join(f"{urllib.parse.quote(k, safe='-_.~')}={urllib.parse.quote(str(v), safe='-_.~')}"
                      for k, v in sorted(query.items()))
        headers = {"host": host, "x-amz-content-sha256": payload, "x-amz-date": amz_date}
        if body:
            headers["content-md5"] = base64.b64encode(hashlib.md5(body).digest()).decode()
        signed = ";".join(sorted(headers))
        canonical = "\n".join([method, urllib.parse.quote(path, safe="/-_.~"), qs,
                               "".join(f"{k}:{headers[k]}\n" for k in sorted(headers)), signed, payload])
        scope = f"{day}/{S3_REGION}/s3/aws4_request"
        to_sign = "\n".join(["AWS4-HMAC-SHA256", amz_date, scope,
                             hashlib.sha256(canonical.encode()).hexdigest()])
        key = f"AWS4{self.secret}".encode()
        for part in (day, S3_REGION, "s3", "aws4_request"):
            key = hmac.new(key, part.encode(), hashlib.sha256).digest()
        sig = hmac.new(key, to_sign.encode(), hashlib.sha256).hexdigest()
        headers["authorization"] = (f"AWS4-HMAC-SHA256 Credential={self.access}/{scope}, "
                                    f"SignedHeaders={signed}, Signature={sig}")
        req = urllib.request.Request(f"{self.endpoint}{path}{'?' + qs if qs else ''}",
                                     data=body or None, method=method, headers=headers)
        # A DeleteObjects of a thousand keys has taken over a minute.
        with urllib.request.urlopen(req, timeout=300) as r:
            return ET.fromstring(r.read() or b"<x/>")

    @staticmethod
    def find(el, tag):
        return el.findall(f".//{{*}}{tag}")

    def objects(self, bucket):
        """(key, size) of every object."""
        token = None
        while True:
            q = {"list-type": "2", "max-keys": "1000"}
            if token:
                q["continuation-token"] = token
            page = self.request("GET", f"/{bucket}", q)
            for c in self.find(page, "Contents"):
                yield c.find("{*}Key").text, int(c.find("{*}Size").text)
            nxt = self.find(page, "NextContinuationToken")
            if not nxt:
                return
            token = nxt[0].text


class Garage:
    """S3 to Garage through a port-forward, for as long as the block runs."""

    def __enter__(self):
        self.proc = subprocess.Popen([KUBECTL, "-n", NAMESPACE, "port-forward", f"svc/{RELEASE}-garage",
                                      f"{S3_PORT}:3900"], stdout=subprocess.DEVNULL,
                                     stderr=subprocess.DEVNULL)
        for _ in range(50):
            try:
                socket.create_connection(("127.0.0.1", S3_PORT), timeout=1).close()
                break
            except OSError:
                time.sleep(0.2)
        else:
            self.proc.kill()
            raise RuntimeError("port-forward to Garage did not come up")
        storage = ENV("STORAGE_SECRET", f"{RELEASE}-storage")
        return S3(f"http://127.0.0.1:{S3_PORT}", secret(storage, "accessKey"), secret(storage, "secretKey"))

    def __exit__(self, *exc):
        self.proc.terminate()
        self.proc.wait()


# Valkey and NATS ------------------------------------------------------------

def valkey(*args):
    return kubectl("exec", f"deploy/{RELEASE}-valkey", "--", "valkey-cli", *args).strip()


def nats_pod():
    names = kubectl("get", "pods", "-l", "app.kubernetes.io/component=nats", "-o", "name").split()
    return names[0].split("/", 1)[1] if names else None


def nats_usage():
    pod = nats_pod()
    if not pod:
        return None
    jsz = json.loads(kubectl("exec", pod, "--", "wget", "-qO-", "http://127.0.0.1:8222/jsz"))
    return {"streams": jsz.get("streams", 0), "messages": jsz.get("messages", 0), "bytes": jsz.get("bytes", 0)}


# Commands -------------------------------------------------------------------

def reset():
    for db in databases():
        doomed = [t for t in tables(db) if not kept(t)]
        if doomed:
            quoted = ", ".join(".".join(f'"{p}"' for p in t.split(".", 1)) for t in doomed)
            truncate(db, quoted)
        print(f"{db}: emptied {len(doomed)} tables", file=sys.stderr)

    fresh_garage()

    print(f"valkey: {valkey('FLUSHALL')}", file=sys.stderr)

    # JetStream keeps its streams on the broker's volume; the processes
    # declare them again as they start, so wipe it and restart the broker
    # before the services.
    pod = nats_pod()
    if pod:
        kubectl("exec", pod, "--", "sh", "-c", "rm -rf /data/jetstream")
        old = kubectl("get", "pod", pod, "-o", "jsonpath={.metadata.uid}")
        kubectl("delete", "pod", pod, "--wait=true")
        # kubectl wait fails at once on a pod the StatefulSet has not made
        # again yet.
        wait_for_new(f"pod/{pod}", old)
        kubectl("wait", "--for=condition=Ready", f"pod/{pod}", "--timeout=300s")
        print("nats: streams removed, broker restarted", file=sys.stderr)

    deployments = [d.split("/", 1)[1] for d in kubectl("get", "deploy", "-o", "name").split()]
    restart = [d for d in deployments if STATELESS.fullmatch(d)]
    replace_pods(restart)
    print(f"replaced the pods of {', '.join(restart)}", file=sys.stderr)

    # The new pods are ready, but the Gateway still sends to the old ones
    # until it sees them go: the seed's first registration, a second after a
    # reset, reached one and failed, and the seed came out an account short.
    print(f"waiting {DRAIN_SECONDS}s for the old pods to leave the Gateway", file=sys.stderr)
    time.sleep(DRAIN_SECONDS)


def truncate(db, quoted, attempts=5):
    """Empties the tables, retrying: the API is still running, and a
    truncate waiting on its locks once failed a reset midway."""
    for attempt in range(1, attempts + 1):
        try:
            psql(db, f"set lock_timeout = '10s'; truncate {quoted} restart identity cascade;")
            return
        except subprocess.CalledProcessError as e:
            if attempt == attempts:
                sys.exit(f"{db}: truncate failed {attempts} times: {e.stderr.strip()}")
            print(f"{db}: truncate failed, retrying: {e.stderr.strip()}", file=sys.stderr)
            time.sleep(5)


def pods(deployment):
    """The deployment's pods, as (name, ready) pairs."""
    selector = json.loads(kubectl("get", "deploy", deployment, "-o", "jsonpath={.spec.selector.matchLabels}"))
    items = json.loads(kubectl("get", "pod", "-l", ",".join(f"{k}={v}" for k, v in selector.items()),
                               "-o", "json"))["items"]
    return [(p["metadata"]["name"],
             any(c["type"] == "Ready" and c["status"] == "True" for c in p["status"].get("conditions", [])))
            for p in items if not p["metadata"].get("deletionTimestamp")]


def replace_pods(deployments, timeout=600):
    """Deletes every pod of the deployments, and waits until each has as many
    ready pods as it wants, none of them the old ones.

    Not with kubectl rollout restart: the annotation it puts on the pod
    template is drift to Argo CD, whose self-heal takes it off again, and the
    restart's ReplicaSet was back to no pods within a minute and a half, so
    the old pods, and whatever they held in memory, lived on.

    The HPA scales down after a run, so a pod listed here may be gone by
    the time it is deleted, and the replicas wanted may fall while waiting:
    a missing pod is not an error, and the replicas are read again each
    time."""
    old = {d: {name for name, _ in pods(d)} for d in deployments}
    for d, names in old.items():
        if names:
            kubectl("delete", "pod", "--wait=false", "--ignore-not-found", *sorted(names))
    deadline = time.time() + timeout
    for d in deployments:
        while True:
            want = int(kubectl("get", "deploy", d, "-o", "jsonpath={.spec.replicas}") or 1)
            now = pods(d)
            if sum(ready for name, ready in now if name not in old[d]) >= want and \
                    not any(name in old[d] for name, _ in now):
                break
            if time.time() > deadline:
                sys.exit(f"{d}: new pods not ready within {timeout}s")
            time.sleep(2)


def wait_for_new(ref, old, timeout=600):
    """Waits until ref exists with a uid other than old (any uid, for
    None)."""
    deadline = time.time() + timeout
    while time.time() < deadline:
        uid = subprocess.run([KUBECTL, "-n", NAMESPACE, "get", ref, "-o", "jsonpath={.metadata.uid}"],
                             capture_output=True, text=True).stdout
        if uid and uid != old:
            return
        time.sleep(2)
    sys.exit(f"{ref} was not made again within {timeout}s")


def fresh_garage():
    """Replaces Garage's volume with an empty one, and sets the node up
    again: layout, access key, both buckets, the public one's website.

    Not by scaling it to zero, which Argo CD's self-heal undoes, nor by
    emptying the volume in place, since the image has no shell: the claim
    goes first, held back until its pod has gone, then the pod, which the
    StatefulSet makes again with a new claim. The node's identity lives on
    the volume, so the new one starts without a layout until the Job gives
    it one."""
    old = kubectl("get", "pvc", GARAGE_PVC, "-o", "jsonpath={.metadata.uid}")
    kubectl("delete", "pvc", GARAGE_PVC, "--wait=false")
    kubectl("delete", "pod", GARAGE_POD, "--wait=true")
    wait_for_new(f"pvc/{GARAGE_PVC}", old)
    wait_for_new(f"pod/{GARAGE_POD}", None)
    kubectl("wait", "--for=condition=Ready", f"pod/{GARAGE_POD}", "--timeout=600s")

    # The hook's own Job, run again under another name. Without Argo CD's
    # tracking annotation, so that it does not prune it as a stray, and
    # without the selector and labels Kubernetes gave the original.
    job = json.loads(kubectl("get", "job", GARAGE_BOOTSTRAP, "-o", "json"))
    name = f"{GARAGE_BOOTSTRAP}-reset-{int(time.time())}"
    template = job["spec"]["template"]
    template["metadata"]["labels"] = {k: v for k, v in template["metadata"].get("labels", {}).items()
                                      if not k.endswith(("controller-uid", "job-name"))}
    spec = {k: v for k, v in job["spec"].items() if k not in ("selector", "manualSelector")}
    spec["template"] = template
    kubectl("create", "-f", "-", stdin=json.dumps({
        "apiVersion": "batch/v1", "kind": "Job",
        "metadata": {"name": name, "labels": job["metadata"].get("labels", {})},
        "spec": spec}))
    kubectl("wait", "--for=condition=Complete", f"job/{name}", "--timeout=600s")
    print(f"garage: new volume, {kubectl('logs', f'job/{name}').strip().splitlines()[-1]}", file=sys.stderr)
    kubectl("delete", "job", name, "--wait=false")


def domain_rows(snap):
    return {t: n for t, n in snap["tables"].items() if not BOOKKEEPING.search(t.split(".", 1)[1])}


def differences(ref, snap):
    """How snap's data differs from ref's: rows per table outside the
    bookkeeping and the unstable projections, and objects per
    bucket. Sizes in bytes are left out; a database's size depends on its
    history, not only its rows."""
    out = []
    a, b = domain_rows(ref), domain_rows(snap)
    for t in sorted((set(a) | set(b)) - UNSTABLE):
        if a.get(t) != b.get(t):
            out.append(f"{t}: {a.get(t)} rows, now {b.get(t)}")
    ba, bb = ref.get("buckets", {}), snap.get("buckets", {})
    for k in sorted(set(ba) | set(bb)):
        na, nb = (ba.get(k) or {}).get("objects"), (bb.get(k) or {}).get("objects")
        if na != nb:
            out.append(f"bucket {k}: {na} objects, now {nb}")
    return out


def active_databases():
    """The deployed build's databases: the monolith's one, or a database per
    service. The other build's stay on the shared server, but are not its
    data."""
    deployments = kubectl("get", "deploy", "-o", "name").split()
    dbs = databases()
    if f"deployment.apps/{RELEASE}-monolith" in deployments:
        return "monolith", [d for d in dbs if d == f"{RELEASE.replace('-', '_')}_monolith"]
    prefix = f"{RELEASE.replace('-', '_')}_"
    return "microservices", [d for d in dbs if d.startswith(prefix) and d != f"{prefix}monolith"]


def transcode_jobs(db):
    """Every transcode job as [queued, finished, state], times in Unix
    seconds and finished null while it is not, so that the analysis can tell
    how long transcoding went on after a run (export_runs.py)."""
    rows = psql(db, """
        select extract(epoch from queued_at), extract(epoch from completed_at), state
        from transcode.jobs order by queued_at;""")
    return [[float(q), float(c) if c else None, st] for q, c, st in rows]


def snapshot():
    build, dbs = active_databases()
    snap = {"taken": dt.datetime.now(dt.timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ"),
            "architecture": build, "tables": {}, "databases": {}, "buckets": {}}
    for db in dbs:
        names = tables(db)
        counts = " union all ".join(
            f"select '{t}', count(*) from {'.'.join(chr(34) + p + chr(34) for p in t.split('.', 1))}"
            for t in names)
        for table, n in psql(db, counts + ";") if names else []:
            snap["tables"][table] = snap["tables"].get(table, 0) + int(n)
        snap["databases"][db] = int(psql(db, f"select pg_database_size('{db}');")[0][0])
        if "transcode.jobs" in names:
            snap["transcode_jobs"] = transcode_jobs(db)
    with Garage() as s3:
        for bucket in BUCKETS:
            objects = list(s3.objects(bucket))
            snap["buckets"][bucket] = {"objects": len(objects), "bytes": sum(s for _, s in objects)}
    info = dict(line.split(":", 1) for line in valkey("INFO", "memory").splitlines() if ":" in line)
    snap["valkey"] = {"keys": int(valkey("DBSIZE") or 0), "used_memory": int(info.get("used_memory", 0))}
    snap["nats"] = nats_usage()
    return snap


def settle(quiet=60, timeout=int(ENV("SETTLE_TIMEOUT", "3600")), step=15):
    """Waits until no row count outside the bookkeeping tables, and no
    bucket's object count, has changed for `quiet` seconds, and no transcode
    job is left unfinished: a backlog behind a stalled worker changes
    nothing, but is not settled."""
    def state():
        snap = snapshot()
        pending = sum(1 for j in snap.get("transcode_jobs", []) if j[2] not in ("completed", "failed"))
        return domain_rows(snap), {b: v["objects"] for b, v in snap["buckets"].items()}, pending
    deadline = time.time() + timeout
    last, since = state(), time.time()
    while time.time() < deadline:
        time.sleep(step)
        now = state()
        if now != last:
            last, since = now, time.time()
        elif now[2] == 0 and time.time() - since >= quiet:
            print(f"settled: unchanged for {quiet}s", file=sys.stderr)
            return
    sys.exit(f"still changing after {timeout}s")


def main(argv):
    if not argv or argv[0] not in ("reset", "settle", "snapshot", "compare"):
        sys.exit(__doc__)
    if argv[0] == "compare":
        if len(argv) != 3:
            sys.exit(__doc__)
        with open(argv[1]) as f, open(argv[2]) as g:
            diff = differences(json.load(f), json.load(g))
        for line in diff:
            print(line, file=sys.stderr)
        sys.exit(1 if diff else 0)
    elif argv[0] == "reset":
        reset()
    elif argv[0] == "settle":
        settle()
    else:
        if len(argv) != 2:
            sys.exit(__doc__)
        with open(argv[1], "w") as f:
            json.dump(snapshot(), f, indent=1, sort_keys=True)


if __name__ == "__main__":
    main(sys.argv[1:])
