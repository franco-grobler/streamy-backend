---
Status: Draft
Version: 1.0.0
Owner: Franco Grobler
Last Updated: 2026-09-07
---

# Transcode

## Introduction

### Purpose

The transcode module turns one uploaded file into the set of renditions a player
can adapt between. It is the only module in the platform whose work is measured
in minutes rather than milliseconds, and the only one that is primarily a worker
rather than a server.

That makes it the most interesting module in the study. Everything else compares
two ways of answering a request; this one compares two ways of running a queue.

### Scope

In scope: encode jobs and their lifecycle, the rendition ladder, packaging into
HLS and DASH, thumbnail and storyboard generation, and media probing.

Out of scope: the encoder itself, which is FFmpeg and is not something this
design has an opinion about; the video record, which is `video`'s; and manifest
delivery, which is `playback`'s.

## Architectural Representation

Event-driven at both ends. It consumes `streamy.video.upload.completed`, does
long-running work, and publishes progress and completion. Its HTTP surface
exists for status and operator intervention, not for doing the work.

In the monolith it is a worker pool inside the one process, competing for CPU
with every request the platform serves. In micro-services it is a separately
deployed and separately scaled service. This is the sharpest contrast the
architecture offers, and the reason the module exists as its own boundary rather
than being folded into `video`.

## Use-Case View

### Architecturally-Significant Use Cases

| Use case                | Description                                                              |
| ----------------------- | ------------------------------------------------------------------------ |
| Encode an upload        | A completed upload becomes a full ladder of renditions                   |
| Report progress         | A creator watches a long job advance                                     |
| Survive a worker loss   | A job whose worker dies is picked up by another without duplicating work |
| Fail a job              | An unencodable file fails cleanly and the creator is told why            |
| Re-encode               | An operator reruns a job after fixing a profile or a bug                 |
| Serve the rendition set | `playback` learns what variants exist for a video                        |

Surviving a worker loss is the significant one. It is the case where the two
architectures differ most, and the primary fault injected during the recovery
experiments.

## Logical View

### API

| Endpoint                      | Method | Auth     | Description                                     |
| ----------------------------- | ------ | -------- | ----------------------------------------------- |
| `/transcode/jobs/{id}`        | GET    | Owner    | One job: state, progress, per-rendition detail. |
| `/transcode/jobs`             | POST   | Operator | Enqueue or re-run a job for a video.            |
| `/transcode/jobs/{id}/cancel` | POST   | Operator | Cancel a queued or running job.                 |
| `/transcode/queue`            | GET    | Operator | Queue depth and in-flight jobs.                 |

Creators reach this module through `/videos/{id}/transcode` on `video`, not
directly. Keeping the creator-facing surface on `video` means the studio talks
to one module about a video, and the extra hop is itself a measurement: it is a
port call in one build and a function call in the other, for a piece of
information the creator polls repeatedly.

### Models

| Model      | Description                                                              |
| ---------- | ------------------------------------------------------------------------ |
| Job        | One video's encoding work: state, attempts, worker lease, timings.       |
| Task       | One rendition within a job: the unit that is retried.                    |
| Rendition  | A finished variant: resolution, bitrate, codec, object key, duration.    |
| Profile    | A ladder rung: target resolution, bitrate, codec, container.             |
| MediaProbe | What the source turned out to be: duration, resolution, codecs, streams. |

The `transcode` schema is declared in `internal/transcode/models/schema.sql`.

A job is decomposed into one task per profile because a failure is almost always
specific to one rung: a 4K rendition running out of memory on a source that
encoded fine at 720p. Retrying the whole job would redo work that succeeded, and
on a long encode that is the difference between a minute and an hour.

The first attempt encodes every rung, the thumbnails and the storyboard in one
FFmpeg pass: the source is decoded once and split to each output, rather than
decoded again by a process per output. On short sources a process's start and
decode cost as much as the encode itself. A failed pass cannot say which rung
failed it, so a retry encodes a rung per pass: a rung that keeps failing then
fails alone, the others complete, and a task completed on an earlier attempt is
not encoded again.

### The ladder

Profiles are configuration, not code, so the ladder can be changed for an
experiment without a rebuild:

| Profile | Resolution | Video     | Audio     |
| ------- | ---------- | --------- | --------- |
| 144p    | 256×144    | H.264     | AAC 64k   |
| 240p    | 426×240    | H.264     | AAC 64k   |
| 360p    | 640×360    | H.264     | AAC 128k  |
| 480p    | 854×480    | H.264     | AAC 128k  |
| 720p    | 1280×720   | H.264     | AAC 128k  |
| 1080p   | 1920×1080  | H.264     | AAC 192k  |
| 1440p   | 2560×1440  | H.264/VP9 | Opus 192k |
| 2160p   | 3840×2160  | H.264/VP9 | Opus 192k |

A source is never upscaled: the ladder is truncated at the source resolution.
Output is segmented and packaged as both HLS and DASH, with a master manifest
per video.

### Job lifecycle

```
queued → leased → probing → encoding → packaging → completed
             ↓                  ↓           ↓
          expired            failed      failed
             ↓
          queued (re-leased, attempt + 1)
```

Workers take a **lease** with an expiry rather than simply marking a row as
running. A worker that dies holds a lease that expires, and the job returns to
the queue; a worker marking a row running leaves it running forever. Leases are
renewed while the job progresses, so a slow job is not mistaken for a dead one.

Attempts are bounded. A job exhausting them is `failed`, not requeued, so a file
that crashes the encoder cannot consume the queue indefinitely.

### Ports provided

| Operation       | Used by    | Purpose                                 |
| --------------- | ---------- | --------------------------------------- |
| `GetJobStatus`  | `video`    | Status for the creator's studio         |
| `GetRenditions` | `playback` | What variants exist, and where they are |

### Ports consumed

None. Everything it needs arrives in an event or in object storage, which is
what allows it to be scaled and deployed independently of everything else.

### Events published

| Subject                            | When                              |
| ---------------------------------- | --------------------------------- |
| `streamy.transcode.job.started`    | A worker leases a job             |
| `streamy.transcode.job.progressed` | Throttled progress updates        |
| `streamy.transcode.job.completed`  | Every task has succeeded          |
| `streamy.transcode.job.failed`     | Attempts exhausted, with a reason |

`job.progressed` is throttled to at most one message per job per few seconds,
regardless of how often FFmpeg reports. An unthrottled encoder emits progress
per frame, and a busy queue would flood the bus with data nobody reads at that
resolution.

### Events consumed

| Subject                          | Effect                                   |
| -------------------------------- | ---------------------------------------- |
| `streamy.video.upload.completed` | Probe the source and enqueue a job       |
| `streamy.video.deleted`          | Cancel any job and delete the renditions |

The upload consumer is idempotent on video identifier: a redelivered message
finds an existing job and does nothing. Without that, at-least-once delivery
would occasionally encode a video twice, which on this module's timescale is
expensive enough to distort a whole run.

## Telemetry

| Metric                                | Purpose                                                    |
| ------------------------------------- | ---------------------------------------------------------- |
| `streamy.transcode.queue.depth`       | Backlog waiting, by profile                                |
| `streamy.transcode.queue.wait`        | Enqueue to lease: the number that reveals starvation       |
| `streamy.transcode.job.duration`      | By profile and source resolution                           |
| `streamy.transcode.job.failures`      | By cause                                                   |
| `streamy.transcode.lease.expirations` | Workers that died holding work                             |
| `streamy.transcode.attempts`          | Distribution of attempts per completed job                 |
| `streamy.transcode.realtime.factor`   | Encode duration over media duration, the efficiency figure |
| `streamy.transcode.workers.busy`      | Concurrency actually achieved                              |

`streamy.transcode.queue.wait` is the module's headline metric. In the monolith,
encoding shares a process with request handling, and a queue of encodes should
show up as latency on unrelated endpoints: the classic argument for extracting a
worker. Whether it actually does, and at what load, is one of the more concrete
questions this project can answer.

Spans cover leasing, probing, each task, and packaging, continuing the trace
from the upload that caused them via the event's `traceparent`. A creator's
upload and the encode it triggers are therefore one trace, minutes long, in both
builds.

Analytics events: none. Encoding is platform behaviour, not audience behaviour,
and belongs in [telemetry](./telemetry.md) rather than the creator's studio,
beyond the processing status `video` already shows.
