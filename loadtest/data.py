#!/usr/bin/env python3
"""Puts the system under test back to the same data before a run, and
records how much data it holds, so that runs against the two builds start
from the same data and their end states can be compared.

  data.py reset                  empty every Streamy database, both buckets,
                                 Valkey and NATS, then restart the API's pods
  data.py settle                 wait until the data stops changing (events
                                 still in flight, transcodes)
  data.py snapshot OUT.json      rows per table, bytes per database, objects
                                 and bytes per bucket, Valkey's keys and
                                 NATS's messages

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
# records, job leases. They differ between the builds by design (the
# micro-services build relays every event through NATS), so they are
# reported but not compared.
BOOKKEEPING = re.compile(r"(^|_)(outbox|processed_events|jobs|index_state|credential_cleanups|"
                         r"object_deletions|deleted_videos|erased_accounts)$")
# The pods holding no data of their own, restarted after a reset so that no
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
    """Just enough of S3 for listing and deleting, signed with SigV4."""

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

    def uploads(self, bucket):
        """(key, upload id) of every multipart upload never completed."""
        page = self.request("GET", f"/{bucket}", {"uploads": ""})
        for u in self.find(page, "Upload"):
            yield u.find("{*}Key").text, u.find("{*}UploadId").text

    def empty(self, bucket):
        keys = [k for k, _ in self.objects(bucket)]
        for i in range(0, len(keys), 1000):
            body = "<Delete><Quiet>true</Quiet>" + "".join(
                f"<Object><Key>{escape(k)}</Key></Object>" for k in keys[i:i + 1000]) + "</Delete>"
            self.request("POST", f"/{bucket}", {"delete": ""}, body.encode())
        aborted = 0
        for key, upload in self.uploads(bucket):
            self.request("DELETE", f"/{bucket}/{key}", {"uploadId": upload})
            aborted += 1
        return len(keys), aborted


def escape(text):
    return text.replace("&", "&amp;").replace("<", "&lt;").replace(">", "&gt;")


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
            psql(db, f"truncate {quoted} restart identity cascade;")
        print(f"{db}: emptied {len(doomed)} tables", file=sys.stderr)

    with Garage() as s3:
        for bucket in BUCKETS:
            deleted, aborted = s3.empty(bucket)
            print(f"bucket {bucket}: deleted {deleted} objects, aborted {aborted} uploads", file=sys.stderr)

    print(f"valkey: {valkey('FLUSHALL')}", file=sys.stderr)

    # JetStream keeps its streams on the broker's volume; the processes
    # declare them again as they start, so wipe it and restart the broker
    # before the services.
    pod = nats_pod()
    if pod:
        kubectl("exec", pod, "--", "sh", "-c", "rm -rf /data/jetstream")
        kubectl("delete", "pod", pod, "--wait=true")
        kubectl("wait", "--for=condition=Ready", f"pod/{pod}", "--timeout=300s")
        print("nats: streams removed, broker restarted", file=sys.stderr)

    deployments = [d.split("/", 1)[1] for d in kubectl("get", "deploy", "-o", "name").split()]
    restart = [d for d in deployments if STATELESS.fullmatch(d)]
    for d in restart:
        kubectl("rollout", "restart", f"deploy/{d}")
    for d in restart:
        kubectl("rollout", "status", f"deploy/{d}", "--timeout=600s")
    print(f"restarted {', '.join(restart)}", file=sys.stderr)

    # A rollout is done once the new pods are ready, but the Gateway still
    # sends to the old ones until it sees them go: the seed's first
    # registration, a second after a reset, reached one and failed, and the
    # seed came out an account short.
    print(f"waiting {DRAIN_SECONDS}s for the old pods to leave the Gateway", file=sys.stderr)
    time.sleep(DRAIN_SECONDS)


def domain_rows(snap):
    return {t: n for t, n in snap["tables"].items() if not BOOKKEEPING.search(t.split(".", 1)[1])}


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
    with Garage() as s3:
        for bucket in BUCKETS:
            objects = list(s3.objects(bucket))
            snap["buckets"][bucket] = {"objects": len(objects), "bytes": sum(s for _, s in objects)}
    info = dict(line.split(":", 1) for line in valkey("INFO", "memory").splitlines() if ":" in line)
    snap["valkey"] = {"keys": int(valkey("DBSIZE") or 0), "used_memory": int(info.get("used_memory", 0))}
    snap["nats"] = nats_usage()
    return snap


def settle(quiet=60, timeout=1800, step=15):
    """Waits until no row count outside the bookkeeping tables, and no
    bucket's object count, has changed for `quiet` seconds."""
    def state():
        snap = snapshot()
        return domain_rows(snap), {b: v["objects"] for b, v in snap["buckets"].items()}
    deadline = time.time() + timeout
    last, since = state(), time.time()
    while time.time() < deadline:
        time.sleep(step)
        now = state()
        if now != last:
            last, since = now, time.time()
        elif time.time() - since >= quiet:
            print(f"settled: unchanged for {quiet}s", file=sys.stderr)
            return
    sys.exit(f"still changing after {timeout}s")


def main(argv):
    if not argv or argv[0] not in ("reset", "settle", "snapshot"):
        sys.exit(__doc__)
    if argv[0] == "reset":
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
