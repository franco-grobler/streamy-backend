---
Status: Draft
Version: 1.0.0
Owner: Franco Grobler
Last Updated: 2026-09-07
---

# Telemetry

<!--toc:start-->

- [Telemetry](#telemetry)
  - [Introduction](#introduction)
  - [Current state](#current-state)
  - [Pipeline](#pipeline)
  - [Resource attributes](#resource-attributes)
  - [Traces](#traces)
  - [Metrics](#metrics)
  - [Logs](#logs)
  - [Error recovery](#error-recovery)
  - [The measurement plan](#the-measurement-plan)
  - [Sampling](#sampling)
  <!--toc:end-->

## Introduction

### Purpose

Telemetry is not a supporting concern in this project — it is the instrument the
thesis measures with. Every claim the work makes about latency, throughput,
failure behaviour or recovery comes from what is described here. It therefore
has to be specified as carefully as the modules it observes, and it has to
behave identically in both architectures so that differences in the data are
differences in the architecture.

### Scope

In scope: the OpenTelemetry pipeline, resource attributes, span and metric
conventions, error-recovery instrumentation, and how a monolith run is compared
against a micro-services run.

Out of scope: creator-facing analytics, which is a product feature served by the
`analytics` module and is described in [analytics](./analytics.md). The two are
easy to confuse. Telemetry answers "how did the system behave"; analytics
answers "how did the audience behave". They share an event or two and nothing
else.

## Current state

`pkg/telemetry/otel.go` sets up traces, metrics and logs correctly — propagator,
three providers, joined shutdown — but exports all three to **stdout**
(`stdouttrace`, `stdoutmetric`, `stdoutlog`), with a metric interval of three
seconds described in its own comment as being for demonstration.

Meanwhile `docker-compose.yaml` already runs an `otel-collector` listening on
4317 and 4318, and a Prometheus scraping it. Nothing reaches either. Closing
that gap is the first piece of work this document implies, and until it is
closed no measurement is possible.

## Pipeline

```
module → OTLP/gRPC → collector → ┬→ traces  → Tempo
                                 ├→ metrics → Prometheus
                                 └→ logs    → Loki
```

`SetupOTelSDK` gains OTLP exporters in place of the stdout ones, pointed at the
endpoint in configuration (`STREAMY_<MODULE>_TELEMETRY_ENDPOINT`), with the
stdout exporters retained behind the existing `handler: console` key in
`config/telemetry.yaml` for local debugging.

The collector is the seam that makes the comparison fair. In the monolith one
process exports; in micro-services twelve do. Both write to the same collector
with the same batching, so the export path contributes equally to both and can
be discounted.

Batch settings are pinned and identical across builds — an unequal batch timeout
would show up as a latency difference in the metrics pipeline and be mistaken
for one in the system.

## Resource attributes

Every signal carries:

| Attribute                | Value                            |
| ------------------------ | -------------------------------- |
| `service.name`           | The module name, in both builds  |
| `service.version`        | Build version                    |
| `service.instance.id`    | Instance identifier              |
| `deployment.environment` | `local`, `experiment`            |
| `streamy.architecture`   | `monolith` or `microservices`    |
| `streamy.run_id`         | Identifier of the experiment run |

`streamy.architecture` is the attribute the entire thesis pivots on. It is the
only dimension that distinguishes two otherwise identical datasets, so every
comparison in the results is a group-by on it.

Setting `service.name` to the **module** name rather than the binary name in
both builds is deliberate, and is what makes the comparison possible at all. In
the monolith, thirteen modules report as thirteen services from one process. A trace
therefore has the same service topology in both builds, and per-module latency
is directly comparable — where naming the monolith's spans `monolith` would
collapse the very structure being measured.

`streamy.run_id` lets several runs share a backend without being averaged
together.

## Traces

Instrumentation follows the OpenTelemetry semantic conventions, so that nothing
has to be re-derived per module:

| Boundary           | Convention                     | Notes                                     |
| ------------------ | ------------------------------ | ----------------------------------------- |
| Inbound HTTP       | HTTP server                    | Route template, not the raw path          |
| Outbound port call | RPC client, or in-process span | Same span name in both builds             |
| Inbound port call  | RPC server                     | Absent in the monolith by construction    |
| Database           | Database client                | Statement summary, never bound parameters |
| Object storage     | HTTP/S3 client                 | Operation, bucket, key prefix             |
| Publish            | Messaging producer             | Subject as destination                    |
| Consume            | Messaging consumer             | **Linked** to the producer, not nested    |

Consumer spans link rather than nest because a consumer outlives the request
that produced its message. Nesting them would produce traces that never end and
latency figures that include arbitrary queue time.

Span names are chosen so they are the same string in both builds. A
`users.GetChannels` span exists whether it was a function call or a gRPC round
trip; only its attributes and duration differ. That is the whole comparison in
one line: same span, two costs.

A `streamy.transport` attribute (`local`, `grpc`, `nats`) on each cross-module
span records which adapter served it.

## Metrics

### Per endpoint

Request rate, error rate and duration histogram, by route template, method and
status class. These are the headline numbers.

### Per cross-module interaction

| Metric                         | Type      | Purpose                                  |
| ------------------------------ | --------- | ---------------------------------------- |
| `streamy.port.duration`        | histogram | Cost of a call, by port and transport    |
| `streamy.port.errors`          | counter   | Failures by port and cause               |
| `streamy.bus.publish.duration` | histogram | Cost of publishing                       |
| `streamy.bus.delivery.lag`     | histogram | Publish to consume, the key async figure |
| `streamy.bus.queue.depth`      | gauge     | Backlog, by subject                      |
| `streamy.bus.redeliveries`     | counter   | Retry pressure                           |
| `streamy.bus.dlq.depth`        | gauge     | Messages that gave up                    |

`streamy.bus.delivery.lag` is the number that decides whether the event-driven
build keeps up under the heartbeat firehose, and it is measured the same way in
both — which is why the in-memory bus had to be asynchronous.

### Domain

| Metric                                      | Owner       | Purpose                                         |
| ------------------------------------------- | ----------- | ----------------------------------------------- |
| `streamy.upload.duration`, `.bytes`         | `video`     | Ingest cost                                     |
| `streamy.transcode.queue.depth`             | `transcode` | Backlog of work waiting                         |
| `streamy.transcode.job.duration`            | `transcode` | By profile and source resolution                |
| `streamy.transcode.job.failures`            | `transcode` | By cause                                        |
| `streamy.playback.startup.latency`          | `playback`  | Request to first segment — the user-visible one |
| `streamy.playback.manifest.cache.hits`      | `playback`  | Cache effectiveness                             |
| `streamy.feed.build.duration`               | `feed`      | Hydration cost, where fan-out concentrates      |
| `streamy.search.query.duration`             | `search`    | By result count                                 |
| `streamy.analytics.rollup.duration`, `.lag` | `analytics` | Freshness of creator figures                    |

### Infrastructure

Go runtime metrics, process metrics, database pool utilisation (in use, idle,
wait count, wait duration), and cache hit rate.

The database pool is worth calling out. In the monolith one pool serves twelve
modules; in micro-services each has its own. Total connections differ, and
saturation will not arrive at the same load. Instrumenting the pool is what
turns that from a confusing result into a finding.

## Logs

`otelslog` bridges `slog` into the OTel pipeline, as `internal/auth/logger.go`
already does. Every log record carries trace and span identifiers, so a log line
can be pivoted to its trace.

Levels: `Error` for something that needs attention, `Warn` for degraded but
handled — the pattern `internal/auth/api/main.go` uses when a login timestamp
fails to record — `Info` for lifecycle, `Debug` for development only.

Credentials, tokens, password hashes, key material and bound SQL parameters are
never logged, in any build, at any level.

## Error recovery

The thesis evaluates recovery, so recovery has to be observable rather than
inferred from an absence of errors.

| Instrument                    | Records                                |
| ----------------------------- | -------------------------------------- |
| `streamy.retry.attempts`      | Retries by port and outcome            |
| `streamy.circuit.state`       | Breaker state as a gauge, by port      |
| `streamy.circuit.transitions` | Open and close events                  |
| `streamy.degraded.responses`  | Responses served without optional data |
| `streamy.dependency.up`       | Per-dependency health                  |

Faults are injected deliberately — a module stopped, a broker partitioned,
latency added, the database paused — and the recovery measured as:

1. **Detection**: fault to first failed request or breaker trip.
2. **Degradation**: what the user got while it lasted, from
   `streamy.degraded.responses` and the error rate.
3. **Recovery**: dependency restored to error rate back at baseline.
4. **Backlog drain**: for async paths, queue depth back to baseline.

The monolith cannot exhibit most of these faults at all — a module cannot be
partitioned from itself. That asymmetry is a result, and the instrumentation
exists in both builds precisely so it can be reported as "zero" rather than as
"not measured".

## The measurement plan

A run is: one architecture, one load profile, one fault schedule, a fixed
duration, and a `streamy.run_id`. The same load generator and the same profiles
drive both architectures.

Load profiles map onto what the platform actually does:

| Profile | Shape                                                         |
| ------- | ------------------------------------------------------------- |
| Browse  | Feed, search, video page — read-heavy, hydration-heavy        |
| Watch   | Playback start plus sustained heartbeats — the firehose       |
| Engage  | Ratings, subscriptions, comments — write-heavy, fan-out-heavy |
| Publish | Upload and transcode — long-running and asynchronous          |
| Mixed   | A weighted blend, closest to real traffic                     |

Reported per run, grouped by `streamy.architecture`: request latency percentiles
by endpoint, throughput at fixed error budget, cross-module call count and cost
per request, bus delivery lag, resource use per unit of work, and the recovery
figures above.

Two things are held constant so they cannot explain a difference: PostgreSQL and
the object store are the same deployment for both builds, and their client-side
latency is recorded separately so it can be subtracted.

## Sampling

Traces are sampled parent-based, with the ratio in configuration. Experiment
runs sample at 100% and accept the overhead, because a percentile computed from
a sample of a sample is not defensible. The overhead is itself measured, by a
baseline run with tracing disabled, so the cost of the instrument is known
rather than assumed.

Metrics are never sampled.
