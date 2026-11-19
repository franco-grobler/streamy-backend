# streamy Helm chart

Deploys Streamy and everything it runs against: PostgreSQL, Garage, Valkey, an
OpenTelemetry collector and Prometheus. `mode` picks the build: the **monolith**
(`mode: monolith`, the default), or the **micro-services** build
(`mode: microservices`, see
[The micro-services build](#the-micro-services-build)). Both run against the
same bundled infrastructure, configured by the same keys, so that the two are
measured against identical dependencies.

For the local kind setup and the load tests, start with
[deploy/README.md](../../README.md). This page covers what the chart deploys,
and why.

## What it deploys

| Component      | Kind                       | Notes                                                                  |
| -------------- | -------------------------- | ---------------------------------------------------------------------- |
| monolith       | Deployment, Service        | `monolith serve`, every module on one port. Optional Ingress and HPA   |
| migrations     | Job (Helm hook)            | `monolith migrate`, before every rollout                               |
| key replacer   | Deployment (1 replica)     | Writes and rotates the JWT signing keys                                |
| signing keys   | PersistentVolumeClaim      | Shared by the key replacer (read-write) and the monolith (read-only)   |
| PostgreSQL     | StatefulSet, Services      | Official `postgres` image, 17.x. One database, a schema per module     |
| Garage         | StatefulSet, Services      | S3 store, one node, two buckets; see [Object storage](#object-storage) |
| Valkey         | Deployment (1), Service    | Shared live state, no persistence; see [Valkey](#valkey)               |
| bootstrap      | Job (Helm hook)            | Gives Garage its layout, key and buckets; opens the public bucket      |
| OTel collector | Deployment, ConfigMap      | `config/otel/collector-config.yaml`, the file Compose uses             |
| Prometheus     | Deployment, PVC, ConfigMap | Scrapes the collector; accepts k6 results over remote write            |
| credentials    | Secrets (Helm hooks)       | Generated once and kept, or supplied                                   |
| disruption     | PodDisruptionBudget        | Keeps one monolith replica up through node drains                      |

That is `mode: monolith`. `mode: microservices` deploys, in place of the
monolith and its migration, a service per module, the gateway and NATS; see
[The micro-services build](#the-micro-services-build).

Every bundled component can be switched off (`postgresql.enabled`,
`garage.enabled`, `valkey.enabled`, `otelCollector.enabled`,
`prometheus.enabled`) to point the monolith at your own (`database.host`,
`storage.endpoint`, `valkey.address`, `telemetry.otlpEndpoint`).

```sh
helm upgrade --install streamy deploy/helm/streamy \
  --namespace streamy --create-namespace \
  --set monolith.image.repository=registry.example/streamy-monolith \
  --set monolith.image.tag=<tag> \
  --set auth.keyReplacer.image.repository=registry.example/streamy-key-replacer \
  --set auth.keyReplacer.image.tag=<tag> \
  --wait --wait-for-jobs
```

## Configuration the monolith receives

The monolith reads `config/monolith.yaml` from its image and the chart overrides
it with `STREAMY_MONOLITH_*` environment variables, built in one helper
(`streamy.monolith.env`) that the Deployment and the migration Job share, so the
two can never disagree about which database they use.

| Values                                     | Becomes                                               |
| ------------------------------------------ | ----------------------------------------------------- |
| `monolith.port`                            | `server.port`                                         |
| `database.*`, the generated password       | `database.host/port/user/password/name/sslmode`       |
| `database.maxOpenConns`, `maxIdleConns`    | `database.maxOpenConns/maxIdleConns`                  |
| `storage.backend`                          | `storage.backend` (`s3` by default here)              |
| `storage.*`, Garage's address and keys     | `storage.s3.*`; `ensureBucket` is always false        |
| `storage.local.*`                          | `storage.local.*`, when `backend: local`              |
| `monolith.bus.*`                           | `bus.workers/buffer/maxAttempts`                      |
| `valkey.address`, or the bundled Service   | `valkey.address/db/password`                          |
| a Valkey being configured                  | `STREAMY_PLAYBACK_SESSIONS_STORE=valkey`, else memory |
| `auth.keys.mountPath`                      | `STREAMY_AUTH_JWT_SECRETS_DIRECTORY`                  |
| `telemetry.*`                              | `OTEL_EXPORTER_OTLP_*`, `OTEL_RESOURCE_ATTRIBUTES`    |
| `monolith.env`, `extraEnv`, `extraEnvFrom` | anything else                                         |

Note that the monolith's own default storage backend is `local`; the chart
defaults to `s3`, which is what the experiments use.

Telemetry is the standard OpenTelemetry environment (see
`docs/design/telemetry.md`): every process exports OTLP/gRPC to the bundled
collector, and carries `streamy.architecture=monolith`,
`deployment.environment`, `service.instance.id` (the pod) and, when
`telemetry.runId` is set, `streamy.run_id`. The collector turns resource
attributes into Prometheus labels, so every series can be grouped by
architecture and run.

## Signing keys

The monolith signs and verifies JWTs with the ECDSA keys in one directory, and
the key replacer (`cmd/key-replacer`) writes a new key there on start-up and
every 12 hours, keeping the newest three. Every replica must see the same set,
or a token signed by one would fail verification on another, and the set must
keep changing.

The chart answers that with **one shared volume and one writer**:

- A PersistentVolumeClaim (`auth.keys.persistence`) holds the directory. The key
  replacer is its only writer: a single-replica Deployment with the `Recreate`
  strategy, so even an upgrade never runs two of them.
- Every monolith replica mounts it read-only, and re-reads it periodically, so a
  rotated key reaches every replica without a restart. A new key only signs
  once it is an hour old, by when every replica (and, through the JWKS, every
  service) has loaded it; a replica that signed with it sooner would make tokens
  the others reject.
- The replacer rotates when the newest key is twelve hours old, not whenever it
  starts, so restarting it (on an upgrade, or a switch between the builds) adds
  no key.
- Each monolith pod has a `wait-for-signing-key` init container that blocks
  until a key exists (up to `auth.keys.waitTimeoutSeconds`). On a fresh install
  the replacer writes the first key within seconds of starting, so this only
  ever waits for that; it never writes a key itself, which keeps the
  single-writer rule and the replacer's retention count meaningful.

Alternatives considered and rejected: an init container running
`key-replacer -once` in every pod adds a key per pod start, so a rolling restart
of a few replicas would push still-valid keys out of the retention window; a
Secret per key would need the replacer to talk to the Kubernetes API and a
restart (or a projected-volume refresh delay) to propagate.

**Access modes.** `ReadWriteOnce` (the default) is enough when every pod that
mounts the claim is on one node, which is the case on kind and on any
single-node cluster; the local-path provisioner pins the pods to the volume's
node. On a multi-node cluster set

```yaml
auth:
  keys:
    persistence:
      accessModes: ["ReadWriteMany"]
      storageClass: <an RWX class: NFS, CephFS, EFS, Azure Files, Longhorn RWX...>
```

or bring your own claim with `auth.keys.persistence.existingClaim`. With RWO on
a multi-node cluster, replicas scheduled to another node cannot attach the
volume and stay Pending.

## Migrations and hook ordering

`monolith migrate` runs as a Job hook before new pods roll out: on every upgrade
it is a `pre-upgrade` hook. On the **first install** it depends on where the
database is:

- **External database** (`postgresql.enabled: false`): `pre-install`. Nothing
  starts before the schema exists.
- **Bundled PostgreSQL**: `post-install`, because pre-install hooks run before
  any release resource is created, PostgreSQL included, so a pre-install
  migration would wait for a database that cannot appear. The monolith pods are
  created alongside PostgreSQL, wait for it in their `wait-for-database` init
  container, and the migration runs as soon as the release is up. The only
  window this leaves is on that first install, before any data exists.

`monolith.migrations.installHook` overrides `auto`. The database and storage
credential Secrets are themselves `pre-install,pre-upgrade` hooks (weight -20),
so they exist before the migration hook needs them. Hooks are re-created on
every upgrade, so each Secret looks its current value up and keeps it rather
than generating a new one; as hooks they also survive `helm uninstall`, which
keeps them matching the PostgreSQL and Garage volumes that also survive it.
Delete the namespace to start from nothing.

**Under Argo CD** this ordering does not hold. Argo CD maps Helm's hooks onto
its own sync phases and has no install or upgrade of its own, so it turns any
`pre-` hook, `pre-upgrade` included, into a PreSync hook: the migration would
run before anything else exists and wait in `wait-for-database` for a PostgreSQL
that is only created once it finishes. Give the Job Argo CD's own hook, which
takes precedence over Helm's:

```yaml
monolith:
  migrations:
    annotations:
      argocd.argoproj.io/hook: PostSync
      argocd.argoproj.io/hook-delete-policy: BeforeHookCreation
```

It then runs once everything else is healthy, on install and on every sync. On
an upgrade that means the new pods start before the migration finishes; their
readiness asks only that the database answers, so a release whose code needs the
new schema can fail requests for the seconds the migration takes.

The migration Job is kept after it succeeds, until the next release replaces it,
so its log can be read:

```sh
kubectl -n streamy logs job/streamy-monolith-migrate
```

## Object storage

The store is **Garage**, a single node (`garage.*`), with two buckets:

| Bucket                                    | Holds                                           | Read through                        |
| ----------------------------------------- | ----------------------------------------------- | ----------------------------------- |
| `storage.bucket` (`streamy`)              | `source/`, `renditions/`, `captions/`           | Presigned URLs only                 |
| `storage.publicBucket` (`streamy-public`) | `images/`: thumbnails, storyboards, channel art | Garage's website endpoint, unsigned |

Images are public and cacheable (storage.md, "Images: public"); nothing else may
be read without a signature. Garage can make a whole bucket public, through its
website endpoint, but not a prefix of one, so the public prefix is its own
bucket. The monolith's S3 store (`pkg/blob`) puts every key under `images/` in
the public bucket and everything else in the private one, so the modules still
see one store.

The bootstrap Job (`deploy/garage/bootstrap.sh`, a post-install and post-upgrade
hook) talks to Garage's admin API, and every step is idempotent:

1. waits for the node, and gives it a layout the first time (`garage.capacity`);
2. imports the access key from the storage Secret;
3. creates both buckets and grants the key read, write and owner on them;
4. turns on website access for the public bucket, and gives it an alias for
   every host clients read it by.

The website endpoint picks a bucket by the request's `Host`, port aside, so the
public bucket answers to the host in `storage.publicBaseURL`, the in-cluster
Service (`streamy-garage`), and `storage.publicHosts`. A request under any other
host, or for the private bucket, is a 404; an unsigned request to the S3 API is
a 403.

Garage needs keys in its own shapes: an access key of `GK` and 24 hex digits, a
secret of 64 hex digits. Generated ones are; supplied ones
(`storage.credentials`) must be, or the bootstrap Job fails saying so. Its RPC
secret and admin token are generated into their own Secret (`streamy-garage`),
or read from `garage.auth.existingSecret` (keys `rpcSecret`, 64 hex digits, and
`adminToken`).

**Under Argo CD**, set all three existing secrets (`database.auth`,
`storage.credentials`, `garage.auth`). Generated values are kept across upgrades
by looking up the Secret already in the cluster, and Argo CD renders the chart
without cluster access, so there they would change on every sync, away from what
PostgreSQL and Garage were first set up with.

The image is the upstream `dxflrs/garage`, pinned by digest. It has no shell, so
the bootstrap Job runs in `curlimages/curl`, also pinned. CI and `just test-s3`
run the same release binary on the host (`deploy/garage/dev.sh`).

### Public endpoint

Presigned URLs are signed for a host, so the host in the URL must be one that
the client can reach **and** that the request arrives with. The monolith talks
to Garage on `storage.endpoint` (the in-cluster Service by default) and signs
URLs for `storage.publicEndpoint`, with `storage.publicUseSSL` for its scheme.
Public images are linked at `storage.publicBaseURL` instead.

- On kind, `deploy/kind/values.yaml` sets `publicEndpoint: localhost:9000` and
  `publicBaseURL: http://localhost:9002`, which the kind config maps to Garage's
  S3 and website NodePorts, so a browser, curl or k6 on the host can use the
  URLs directly. Without the port mappings,
  `kubectl -n streamy port-forward svc/streamy-garage 9000:3900 9002:3902` gives
  the same addresses.
- Inside the cluster `localhost:9000` is the pod itself, so the in-cluster k6
  Job sends presigned requests to `http://streamy-garage:3900` instead and sets
  the `Host` header to the signed one (`STORAGE_ENDPOINT_OVERRIDE`, see
  `loadtest/README.md`). Garage validates the signature against the Host header,
  so this is accepted, and a plain request to the rewritten URL is refused.
- On a real cluster, set `publicEndpoint` to the externally reachable name of
  the S3 API and `publicBaseURL` to that of the website endpoint (an Ingress or
  LoadBalancer in front of each, or a real S3 and CDN), with
  `publicUseSSL: true`.

## Valkey

Playback keeps every open session's live state (last heartbeat, position, watch
time, what the next flush owes the database) in Valkey, so that the replicas
behind the Service, which each receive some of a session's heartbeats, apply
them to one state atomically (see the live session state section of
`docs/design/playback.md`). The chart bundles one Valkey
(`valkey/valkey:8.1.4-alpine`, pinned by digest) and points the monolith at it;
`valkey.address` points it at your own instead, with
`valkey.auth.existingSecret` for a password.

It is a Deployment with one replica, recreated rather than rolled, and no
volume: Valkey holds nothing PostgreSQL cannot rebuild. A session it loses, on a
restart or after its TTL, is reseeded from the database on its next heartbeat;
only what changed since the last flush (a second or so of watch time) is lost.
It runs with `maxmemory-policy noeviction`, so a full Valkey refuses writes
rather than silently dropping what the database is owed; size `valkey.maxmemory`
for the concurrent sessions you expect (well under 1 KiB each).

The release refuses to render more than one monolith replica (or the autoscaler)
with neither the bundled Valkey nor `valkey.address`: replicas each holding
their own sessions miscount watch time. The monolith's readiness includes Valkey
when one is configured.

## The micro-services build

`mode: microservices` deploys each module as a service of its own
(`cmd/<module>`, built from `deploy/service/Containerfile`), the gateway in
front of them, and NATS between them. Everything else is the monolith's: the
same PostgreSQL server, Garage, Valkey, collector, Prometheus and signing keys.

| Component  | Kind                                  | Notes                                                                 |
| ---------- | ------------------------------------- | --------------------------------------------------------------------- |
| a service  | Deployment, Service, headless Service | One per module, `streamy-<module>`. HTTP on 8080; its port on 9090    |
| gateway    | Deployment, Service                   | The API: every route proxied to its module. Optional Ingress and HPA  |
| NATS       | StatefulSet, Service, PVC             | JetStream: each module's events in a stream of its own                |
| databases  | Job (Helm hook, weight -1)            | Creates any missing `streamy_<module>` database on the bundled server |
| migrations | Job per module (Helm hook, weight 0)  | `<module> migrate`, against its own database, before every rollout    |

A service's settings are `microservices.defaults` with
`microservices.modules.<name>` merged over them, so a module sets only what
differs (transcode, for one, gets more CPU, memory and scratch space for
ffmpeg). Every module must be listed; an empty map takes the defaults. Each
reaches the others' ports on their headless Service
(`dns:///<fullname>-<module>-grpc:9090`, where `<fullname>` is the release name,
with `-streamy` appended unless it already contains it), so its gRPC client
balances over every replica rather than holding one connection to one pod, and
verifies tokens against auth's published key set. Only auth mounts the signing
keys.

The bundled PostgreSQL creates databases only when its data directory is first
initialised, so a databases Job hook creates whatever is missing on every
install and upgrade, in either mode, before the migrations: a release switched
from one build to the other works without a new volume. Both builds' databases
are always listed, so switching does not restart PostgreSQL.
`database.perModule` renames a module's database.

Switching an installed release between modes with a NodePort on the API (as the
kind values set) needs the old build's Service to release the port first,
because Helm creates the new Service before deleting the old one:
`kubectl patch service <fullname>-monolith --type merge -p '{"spec":{"type":"ClusterIP"}}'`
(or `-gateway` to switch back). `deploy/kind/up.sh` does this itself.

NATS stores at most `nats.maxFileStore` (1.5 GiB of its 2Gi volume) and each
stream at most `microservices.bus.maxBytes` (100 MiB), oldest events first, so
a long run cannot fill the broker's disk. JetStream reserves each stream's cap
up front, so the chart refuses caps whose sum exceeds the store.

That cap is a known limit: the oldest events go whether every group has read
them or not, so a group further behind than its stream holds (over an hour of
heartbeats at the load test's rate) loses the evicted events, dead letters
included, with no error. `streamy.bus.consumer.pending` reports each group's
unacknowledged messages; raise both caps for longer runs.

The mode refuses `storage.backend: local` (no other service could read one pod's
disk), more than one playback replica without Valkey, and a missing broker
(`nats.enabled: false` with no `nats.url`).

On kind, `MODE=microservices deploy/kind/up.sh` builds every service and the
gateway, and the gateway takes the NodePort the monolith uses, so
`localhost:8080` is the API whichever build is installed.

## Comparing the builds

The defaults make each build work, not the two equal. Before a measured run, set
the budgets the comparison needs and record them with the results. With the kind
values the application tier gets:

|                        | Monolith (`monolith.*`)                        | Micro-services (`microservices.*`)                                                                       |
| ---------------------- | ---------------------------------------------- | -------------------------------------------------------------------------------------------------------- |
| Replicas               | 2                                              | 1 per module, 2 gateways                                                                                 |
| CPU / memory limits    | 2 CPU / 1Gi each: 4 CPU, 2Gi                   | 1 CPU / 512Mi per service (transcode 2 CPU / 1Gi, auth 2 CPU / 768Mi), gateways 2 CPU / 512Mi: about 19 CPU, 8Gi |
| Event handlers at once | 16 per replica: 32                             | 8 per service: 104                                                                                       |
| Database connections   | 50 per replica: 100                            | 12 per service: 156, plus each relay's listener                                                          |
| Concurrent encodes     | `transcode.workers.concurrency` per replica: 2 | the same, per transcode replica: 1                                                                       |

Common choices are equal total CPU and memory limits across the two, or no CPU
limits in either on a dedicated node. Either way, keep concurrent encodes equal
(transcode replicas times its concurrency) and note the handler and connection
totals, which differ by design.

The two images share a Debian release, user and Go version, but their base image
tags and apt `ffmpeg` float. Build both from one commit in one run (CI does), or
pin the base by digest, so a monolith image and a transcode image built on
different days do not carry different encoders.

## Values layout

```yaml
mode: monolith # or microservices
monolith: { ... } # what only the monolith build has
microservices: # what only the micro-services build has
  defaults: { ... } #   merged under every module
  modules: { auth: {}, ... } #   one per module
  gateway: { ... }
  bus: { ... } #   the monolith's bus settings, for NATS
nats: { ... } # the micro-services build's broker
auth: { ... } # shared by both builds
database: { ... } #   database.perModule names the per-module DBs
storage: { ... }
telemetry: { ... }
postgresql/garage/valkey/otelCollector/prometheus: { ... } # bundled infrastructure
```

Everything a build shares with the other sits outside its own block, so the two
are configured, and measured, against the same dependencies.

## Checking the chart

```sh
devbox run -- just helm-check
```

lints both charts and validates the rendered manifests with
`kubeconform -strict`, with the default and the kind values, in both modes.
