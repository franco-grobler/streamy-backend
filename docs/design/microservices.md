---
Status: Draft
Version: 1.0.0
Owner: Franco Grobler
Last Updated: 2026-11-13
---

# The micro-services build

<!--toc:start-->

- [The micro-services build](#the-micro-services-build)
  - [Introduction](#introduction)
  - [What differs from the monolith](#what-differs-from-the-monolith)
  - [Processes](#processes)
  - [Configuration](#configuration)
  - [Ports over gRPC](#ports-over-grpc)
  - [Events over NATS JetStream](#events-over-nats-jetstream)
  - [Authentication](#authentication)
  - [The gateway](#the-gateway)
  - [Lifecycle](#lifecycle)
  - [Deployment](#deployment)
  - [Differences that are findings](#differences-that-are-findings)
  - [Testing](#testing)
  <!--toc:end-->

## Introduction

### Purpose

Streamy is built twice from the same modules: once as a modular monolith and
once as a set of independently deployed services (see
[the system design](./index.md)). This document is the second build: how each
module runs as a process of its own, how those processes reach each other, and
how a client reaches them, so that the thesis can compare it with the monolith.

One constraint decides most of what follows: **the public HTTP API does not
change.** `docs/api/openapi.yaml` describes both builds, a client points the
same base URL at either, and the k6 scripts and `scripts/smoke.py` run against
both without edits. The module code does not change either; every difference
lives in the binary that wires a module, never in the module.

### Scope

In scope: the per-module entrypoints, the gRPC and NATS adapters, the token
verifier the services use, the gateway in front of them, their configuration,
and their deployment with Compose and Helm.

Out of scope: any change to a module, its HTTP API, its published contract or
its schema. The [inter-module communication](./inter-module-communication.md)
contract is followed here, not redefined.

## What differs from the monolith

| Concern            | Monolith (`cmd/monolith`)          | Micro-services (`cmd/<module>`)                       |
| ------------------ | ---------------------------------- | ----------------------------------------------------- |
| Processes          | One, every module                  | One per module, plus `cmd/gateway`                    |
| Port calls         | Local adapter, a function call     | gRPC client and server, generated from the contract   |
| Events             | In-memory bus                      | NATS JetStream                                        |
| Databases          | `streamy_monolith`, one per schema | `streamy_<module>`, one per module, same server       |
| Monolith overlay   | Applied (`migrations/monolith`)    | Not applied: there is no shared database to constrain |
| Token verification | auth's key set, in process         | auth's published JWKS, fetched over HTTP              |
| Signing key volume | Mounted by every replica           | Mounted by `auth` only                                |
| Object storage     | `s3` or `local`                    | `s3` only                                             |
| HTTP entry         | The monolith's own mux             | The gateway, which proxies to the owning service      |

Everything else is shared code: `platform.Module`, the outbox, the resilience
policies around every port, the per-module telemetry providers and the error
middleware all run identically in both builds.

## Processes

Each module has `cmd/<module>/main.go`. It is short, and reads like the part of
`cmd/monolith/wire.go` that builds that module: it loads the module's
configuration, hands `New` the module's dependencies and the ports it consumes,
and, if the module provides a port, registers it with the gRPC server. The rest
(telemetry, the database, the bus, the HTTP and gRPC servers, health, shutdown)
is `internal/service`, which every entrypoint shares, as `internal/monolith` is
the monolith's.

A service binary has the monolith's two commands:

| Command   | Does                                                                   |
| --------- | ---------------------------------------------------------------------- |
| `serve`   | The default. Serves the module's HTTP API and, if it has one, its port |
| `migrate` | Applies the module's migrations to its own database, then exits        |

`cmd/<module>/migrator` is replaced by `migrate`, as the monolith has done from
the start. The standalone `cmd/auth/main.go` that predates `platform.Module` is
replaced by an entrypoint of the same shape as the others, so `auth` serves its
port and relays its outbox like every other module.

Each service listens on two ports: HTTP on 8080 and gRPC on 9090. `playback` and
`feed` provide no port, so they serve no gRPC.

## Configuration

A module's own settings stay in `config/<module>.yaml`, read exactly as the
monolith reads them. What a service process needs besides is in
`config/service.yaml`, overridden by `STREAMY_SERVICE_*`, and plays the part
`config/monolith.yaml` plays for the monolith:

| Key                     | Default                   | Notes                                                                                                                              |
| ----------------------- | ------------------------- | ---------------------------------------------------------------------------------------------------------------------------------- |
| `server.port`           | `8080`                    | HTTP                                                                                                                               |
| `grpc.port`             | `9090`                    | gRPC, when the module provides a port                                                                                              |
| `grpc.maxConnectionAge` | `1m`                      | Makes clients re-resolve, so new replicas receive calls                                                                            |
| `database.*`            | host, user, password, ssl | The server the monolith uses                                                                                                       |
| `database.name`         | empty                     | Empty means `streamy_<module>`                                                                                                     |
| `database.maxOpenConns` | `12`                      | Per service: thirteen pools instead of one                                                                                         |
| `storage.s3.*`          | as the monolith's         | `local` is refused                                                                                                                 |
| `nats.url`              | `nats://localhost:4222`   |                                                                                                                                    |
| `nats.workers`          | `8`                       | Handlers at once across the service's subscriptions, below the pool, which each running one holds; an idle subscription holds none |
| `nats.maxAttempts`      | `5`                       | As the in-memory bus's                                                                                                             |
| `nats.maxAge`           | `24h`                     | How long a stream keeps an event                                                                                                   |
| `nats.maxBytes`         | `0` (no cap)              | The most a stream stores; the chart sets 100 MiB                                                                                   |
| `valkey.*`              | none                      | As the monolith's                                                                                                                  |
| `auth.issuer`           | `streamy-auth`            | Must match `auth`'s `jwt.issuer`                                                                                                   |
| `auth.jwksURL`          | `http://auth:8080/...`    | auth's published key set                                                                                                           |
| `peers.<module>`        | `dns:///<module>:9090`    | One per module, the gRPC target its consumers dial                                                                                 |

The database settings in some modules' own configuration (`auth`, `users` and
others carry a `database` block from before `platform.Module`) are read by
neither build.

## Ports over gRPC

The contracts already declare a gRPC service per port, and `doc.go` in
`pkg/contracts` already says that a Port method has exactly the shape of the
generated server method. What the generated code lacks is the last step in each
direction, because a generated client method takes variadic call options and a
generated server must embed its `Unimplemented` type. `internal/tools/genports`
(formerly `genresilient`, which wrote only the resilient wrappers) therefore
writes, next to `resilient.gen.go`, a `grpc.gen.go` per contract:

```go
// NewServer serves p as the module's gRPC service.
func NewServer(p Port) UsersServiceServer

// NewClient returns the Port that calls the module's gRPC service on conn.
func NewClient(conn grpc.ClientConnInterface) Port
```

Both forward every call unchanged. Port errors are already gRPC status errors in
both builds, so a status crosses the wire intact, and a caller's
`status.Code(err)` reads the same in either. The caller's deadline travels as
the gRPC deadline.

`pkg/rpc` holds the plumbing every service shares:

- **Server:** `otelgrpc`'s stats handler on the providing module's providers, so
  the server span belongs to the provider; keepalive with `maxConnectionAge`, so
  that clients re-resolve and new replicas start receiving calls.
- **Client:** a target per peer (`dns:///users:9090`), the `round_robin`
  balancer over every address it resolves to, and `otelgrpc`'s stats handler on
  the calling module's providers. In Kubernetes the target is a headless
  Service, so the balancer sees each pod rather than one virtual IP.

A consumer wraps the client exactly as the monolith wraps the local adapter:
`userscontract.Resilient(userscontract.NewClient(conn), policy)`. The timeout,
retry and circuit breaker code is the same code in both builds; across a network
it can finally trip. A call is judged by its deadline the same way in both
builds:

- A call that runs out the caller's own deadline counts against the provider:
  feed and search set deadlines shorter than the policy's timeout, so that is
  how a hung provider shows.
- An answer after the deadline counts as none, in process as over gRPC, where
  the deadline ends the call.
- A caller with no time left does not call, and charges the provider nothing.
- A call the caller cancelled does not count, since it says nothing about the
  provider; a cancellation within 10ms of the deadline is the deadline, as the
  provider's side of a gRPC call sees either first.

## Events over NATS JetStream

`pkg/bus` gains a second implementation, `bus.NATS`, behind the same `Bus`
interface the in-memory bus implements. It keeps that bus's contract
(at-least-once, unordered, redelivered with backoff, dead-lettered after
`maxAttempts`), its metric names, and its consumer span, so the two builds
differ only in `messaging.system`.

| Concern      | Behaviour                                                                                                                                                                                                                                                                                                                                                  |
| ------------ | ---------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| Streams      | One per publishing module, `STREAMY_<MODULE>` over `streamy.<module>.>`, created by whichever process needs it first                                                                                                                                                                                                                                       |
| Retention    | Limits: file storage, `maxAge` (24h), `maxBytes` where set, duplicate window of two minutes. At a limit the oldest events go, whether every group has read them or not                                                                                                                                                                                     |
| Envelope     | `event_id` is `Nats-Msg-Id`, so a re-relayed outbox row is dropped by the broker; `occurred_at`, the attempt and every header (`traceparent`) travel as headers                                                                                                                                                                                            |
| Consumers    | One durable pull consumer per (group, subject), named `<group>__<subject>`, filtered on the subject; replicas of a service share it and compete for its messages                                                                                                                                                                                           |
| Delivery     | `DeliverAll` when a consumer is first created, so nothing published before a consumer's first start is missed; explicit acks                                                                                                                                                                                                                               |
| Retry        | A failed handler is negatively acknowledged with the bus's backoff as the delay                                                                                                                                                                                                                                                                            |
| Dead letters | A permanent error, or the last attempt failing, publishes `<subject>.dlq` with the group and error as headers, then terminates the message                                                                                                                                                                                                                 |
| Concurrency  | At most `workers` handlers run at once across the process, as the in-memory bus's worker pool. A subscription takes a worker only to run a handler and pulls only while a worker is free: one message if its last pull was empty, otherwise twice what it last received, up to its share of the free workers. A message waiting for a worker stays claimed |
| Backlog      | `streamy.bus.consumer.pending`, read from the broker, is how many of a group's messages it holds unacknowledged                                                                                                                                                                                                                                            |
| Shutdown     | Stop pulling, hand back what has not started (it has been delivered once more, which counts against `maxAttempts`), finish in-flight handlers, flush and close the connection                                                                                                                                                                              |

A stream per publishing module, rather than one for every subject, keeps the
heartbeat firehose (`streamy.playback.heartbeat.recorded`) from sharing limits
with everything else, and lets a module's events be inspected, purged or sized
on their own. A dead letter lands in its subject's stream, so it is kept as long
as the event it failed to deliver, and counts against the same limits.

Limits retention rather than interest retention is deliberate. Under interest
retention a message published before any consumer exists is dropped, and on a
first deployment services start in no particular order: the first
`streamy.users.profile.created` could be gone before `analytics` ever
subscribed. Limits retention plus `DeliverAll` on a new consumer means a
consumer created late reads the stream from its start, and the processed-event
table each consumer keeps makes that replay harmless.

## Authentication

Tokens are verified offline in both builds; only where the keys come from
differs. The monolith hands `authn.New` the very `JwtService` that signs. A
service hands it `authn.JWKS`, which:

- fetches `auth.jwksURL` at start and every five minutes, keeping the last good
  set when a fetch fails;
- fetches again, at most once every ten seconds, when a token names a key it
  does not hold, so a key `auth` rotated in is honoured at once;
- reports ready once it holds a key set, which the service's readiness includes.

`auth` itself verifies with its own keys, as in the monolith, and fetches
nothing.

## The gateway

A client sees one base URL. In the monolith that is the monolith; here it is
`cmd/gateway`, a reverse proxy that sends each request to the service owning its
route.

Ownership cannot be decided by path prefix. `/users/*` is served by `users`,
`engagement`, `notifications` and `playlists`; `/channels/*` and `/videos/*` are
split as well. Ownership is decided by route instead: `internal/tools/genroutes`
reads every module's generated server (`internal/<module>/api/server.gen.go`)
and writes the patterns each registers, with the owning module, to
`internal/gateway/routes.gen.go`. The gateway registers those same patterns on
an `http.ServeMux`, each proxying to its owner.

That is the whole trick: the gateway's mux holds exactly the patterns the
monolith's mux holds, so it resolves every request the same way, including the
`404` for an unknown path and the `405` with its `Allow` header for a known path
and the wrong method. A test regenerates the table and fails if it has drifted
from the generated servers.

| Concern   | Behaviour                                                                                                                                                                                                                                               |
| --------- | ------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| Upstreams | `upstreams.<module>` in `config/gateway.yaml`, `http://<module>:8080` by default                                                                                                                                                                        |
| Host      | The client's `Host` is passed through, as are `X-Forwarded-For`, `-Host` and `-Proto`                                                                                                                                                                   |
| Bodies    | Streamed, never buffered                                                                                                                                                                                                                                |
| Failure   | An unreachable service is a `502` problem document; the monolith has no equivalent                                                                                                                                                                      |
| Telemetry | Its own `service.name`, `gateway`, with the route pattern as the span name                                                                                                                                                                              |
| Health    | `/healthz` and `/readyz`, answered by the gateway itself                                                                                                                                                                                                |
| Pooling   | Keep-alive connections to each service, each retired after about `rotateEvery` (30s), give or take a quarter, by the next request on it asking the service to close it, so new replicas receive requests; retirements are spaced out, never all at once |

Uploads never pass through it: media goes to object storage on pre-signed URLs,
in both builds.

## Lifecycle

A service starts in this order: telemetry; configuration; the database, which
must answer; Valkey, if configured; the NATS connection; the module, with its
ports; `Subscribe`; then `Run`, the HTTP server and the gRPC server together. A
gRPC client connects lazily, so no service waits for the services it calls, and
there is no start order to get right.

`/healthz` answers as soon as the process serves. `/readyz` answers when the
database (and Valkey, if configured) responds and the key set has loaded. The
bus is deliberately not checked: requests write events to the outbox, so a
broker outage delays events without taking the service out of rotation. Neither
probe is recorded as the module's traffic.

On `SIGTERM` the order matters more than in the monolith: the service stops
taking events (handing back those not yet started, so another replica has them
at once) before it stops the module's background work, which handlers may depend
on.

On `SIGTERM` a service stops taking requests (HTTP shutdown, gRPC graceful
stop), cancels the module's background work, then closes the bus, which waits
for in-flight handlers and drains the connection, all within fifteen seconds, as
the monolith does.

## Deployment

### Compose

`docker-compose.yaml` keeps its infrastructure (PostgreSQL, Valkey, the key
replacer, the collector, Prometheus) and gains NATS and Garage. The services,
their migrations and the gateway sit under the `microservices` profile:

```sh
docker compose --profile microservices up -d --build
```

The gateway publishes 8080, which is where `just smoke` and `just loadtest`
point by default.

### Helm

The chart's `mode` value has been reserved for this build since it was written.
`mode: microservices` renders, instead of the monolith:

- per module: a Deployment, a Service (HTTP), a headless Service (gRPC), and a
  migration Job hook, with `microservices.defaults` merged under
  `microservices.modules.<name>`;
- the gateway: Deployment, Service, optional Ingress, autoscaler and disruption
  budget, under `microservices.gateway`;
- NATS with JetStream, under `nats`, which the mode requires.

Everything both builds share (`auth`, `database`, `storage`, `telemetry`, the
bundled infrastructure) keeps its keys. `database.perModule` names the
per-module databases, and the PostgreSQL StatefulSet already creates whatever it
lists. The kind values expose the gateway on the NodePort the monolith uses, so
`localhost:8080` reaches whichever build is installed.

### Images

`deploy/service/Containerfile` builds any service, or the gateway, by
`--build-arg MODULE=<name>`, on the same Debian base as the monolith's image, so
the two builds differ in what runs, not in the userland under it. `transcode`
installs the same Debian `ffmpeg` the monolith ships, since a different encoder
build would be a confound in exactly the module where the work is heaviest.

## Differences that are findings

These are properties of the architecture, recorded rather than smoothed over:

- **The gateway is a hop the monolith does not have.** Its own spans and
  `http.server` metrics measure it, so it can be reported or subtracted.
- **No cross-schema constraints.** The monolith overlay's foreign keys have no
  equivalent; the events that reconcile references are the only guarantee.
- **Thirteen connection pools.** Total connections differ from the monolith's
  single pool, and saturate at a different load.
- **Failures are partial.** A service can be down while others answer; the
  resilience policies and degraded responses exist in both builds, but only here
  can they trip.
- **Pulling costs a round trip.** A subscription asks the broker for messages as
  workers free up, so a worker can sit idle for a round trip between messages
  the in-memory bus hands over at once: small next to a handler's database work,
  but proportional to it.
- **A group that falls far enough behind loses events.** In the monolith a
  backlog waits in the outbox, because the in-memory bus makes the relay wait
  while its queue is full. Over NATS a stream's limits evict its oldest events
  whether every group has read them or not: past `maxAge`, and past `maxBytes`
  where the chart sets it (100 MiB holds over an hour of heartbeats at the load
  test's rate). A group further behind than its stream holds loses what was
  evicted, dead letters included, with no error. `streamy.bus.consumer.pending`
  shows how far behind each group is.

## Testing

| Layer              | Test                                                                                                                                    |
| ------------------ | --------------------------------------------------------------------------------------------------------------------------------------- |
| Generated adapters | Every contract round-trips a call over an in-memory gRPC connection; status codes and deadlines survive                                 |
| `pkg/rpc`          | Trace context crosses a call; the balancer spreads calls over several servers                                                           |
| `bus.NATS`         | The in-memory bus's behaviours, against an embedded NATS server: groups, redelivery, dead letters, late consumers, duplicates, shutdown |
| `authn.JWKS`       | Verification against a served key set, rotation, refresh failure, unknown key IDs                                                       |
| `internal/service` | Configuration defaults and refusals; readiness                                                                                          |
| `internal/gateway` | The route table matches the generated servers; routing, `404`, `405` and `502` match the monolith's                                     |
| End to end         | `just smoke` and the k6 `smoke` profile through the gateway, under Compose and on kind                                                  |
