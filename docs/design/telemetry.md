---
Status: Draft
Version: 1.0.0
Owner: Franco Grobler
Last Updated: 2026-10-28
---

# Telemetry

<!--toc:start-->

- [Telemetry](#telemetry)
  - [Introduction](#introduction)
  - [Current state](#current-state)
  - [Pipeline](#pipeline)
  - [Resource attributes](#resource-attributes)
    - [Per-module providers](#per-module-providers)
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

`pkg/telemetry` sets up traces, metrics and logs — propagator, providers per
module over one shared pipeline, joined shutdown (see
[Per-module providers](#per-module-providers)). Where each signal goes is
chosen by the standard OpenTelemetry environment variables rather than a
Streamy-specific key:

| Variable                                        | Effect                                                    |
| ----------------------------------------------- | --------------------------------------------------------- |
| `OTEL_EXPORTER_OTLP_ENDPOINT`                   | Set: every signal is exported over OTLP. Unset: stdout.   |
| `OTEL_EXPORTER_OTLP_PROTOCOL`                   | `grpc` (default) or `http/protobuf`                       |
| `OTEL_{TRACES,METRICS,LOGS}_EXPORTER`           | Per signal override: `otlp`, `console`, `none`, or a list |
| `OTEL_SERVICE_NAME`, `OTEL_RESOURCE_ATTRIBUTES` | Resource attributes, read by the SDK                      |
| `STREAMY_RUN_ID`                                | Shorthand for `streamy.run_id`                            |

With nothing set the behaviour is unchanged from before: `stdouttrace`,
`stdoutmetric` and `stdoutlog`, with a three second metric interval for
debugging. The OTLP exporters keep the SDK's batching defaults, which the
standard `OTEL_BSP_*` and `OTEL_METRIC_EXPORT_INTERVAL` variables tune, so that
batch settings are set once, in the deployment, identically for both builds.

Deployments point every process at a collector this way, and Compose runs
one on 4317 and 4318 for the same purpose.

## Pipeline

```
module → OTLP/gRPC → collector → ┬→ traces  → Tempo
                                 ├→ metrics → Prometheus
                                 └→ logs    → Loki
```

`telemetry.Setup` exports over OTLP to the endpoint in
`OTEL_EXPORTER_OTLP_ENDPOINT`, with the stdout exporters retained as the
default when it is unset, for local debugging.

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

The other attributes come from `OTEL_RESOURCE_ATTRIBUTES`, which the Helm chart
sets for every process (`streamy.architecture` from `mode`,
`deployment.environment`, `service.instance.id` from the pod name, and
`streamy.run_id` when `telemetry.runId` is set). Without it each has a default:
the binary's own architecture, `local`, a random identifier per process, and
`STREAMY_RUN_ID` if set. `service.version` is the build's version or VCS
revision. `OTEL_SERVICE_NAME` never renames a module; it names only the
process's global providers.

### Per-module providers

`telemetry.Setup` builds one export pipeline per signal and hands out
providers over it: `sdk.Module(name)` returns a tracer, meter and logger
provider whose resource is the shared one with `service.name` set to the
module. The pipeline is shared, so the collector still sees one exporter per
signal from the monolith, batching as one process does:

| Signal  | Shared                            | Per module                           |
| ------- | --------------------------------- | ------------------------------------ |
| Traces  | `BatchSpanProcessor` and exporter | `TracerProvider`                     |
| Logs    | `BatchProcessor` and exporter     | `LoggerProvider`                     |
| Metrics | Exporter (calls serialised)       | `MeterProvider` and `PeriodicReader` |

A span or log record carries its provider's resource, and the exporters group
a batch by resource, so one export request holds several services. A metric
reader can belong to only one `MeterProvider`, so each module has its own
reader, exporting through the shared exporter. `sdk.Shutdown` stops every
provider — the readers' last collection — before closing the shared stages.
The global providers stay installed, as `streamy-monolith` (or the service, in
micro-services), for library code and for what no module owns.

Signals reach a module's providers as follows, identically in both builds:

| Source                         | Records through                                                                                        |
| ------------------------------ | ------------------------------------------------------------------------------------------------------ |
| Module code                    | `<module>.Tracer`, `.Meter`, `.Logger`, set by `InitTelemetry` from `platform.Deps.Telemetry` in `New` |
| `platform.Deps.Logger`         | A stderr and OTel logger on the module's logger provider                                               |
| Inbound HTTP                   | `otelhttp` on the providers of the module owning the matched route                                     |
| Bus consumer span, bus metrics | `bus.Scoped`: the subscribing (or publishing) module                                                   |
| Outbox relay metrics           | `RelayOptions.MeterProvider`: the module owning the outbox                                             |
| Port policy metrics            | `resilience.Options.MeterProvider`: the calling module                                                 |

The monolith resolves a request's owner by registering each module's routes
on a mux of its own as well as on the root mux: the module whose mux matches
the same pattern owns the request. Health checks and local blob serving belong
to no module and report as `streamy-monolith`.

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
