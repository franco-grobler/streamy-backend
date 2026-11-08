---
Status: Draft
Version: 1.0.0
Owner: Franco Grobler
Last Updated: 2026-09-07
---

# Analytics

## Introduction

### Purpose

The analytics module is the creator's studio: how many people watched, for how
long, where they came from, and where they stopped watching. It ingests the
platform's highest-volume event stream, reduces it to rollups, and answers
questions over those rollups.

### Scope

In scope: the analytics event store, the rollup pipeline, and the reporting
endpoints a creator uses.

Out of scope: platform observability (traces, latency, error rates, the
measurement of the architectures themselves), which is
[telemetry](./telemetry.md).

The two are easy to confuse and are deliberately separate systems. Telemetry
answers _how did the system behave_ and is read by the author of the thesis;
analytics answers _how did the audience behave_ and is read by a creator. They
have different retention, different consumers, and different definitions of
correct: a dropped span is acceptable, a dropped view is not.

## Architectural Representation

The terminal consumer of almost every event in the platform, and the only module
whose ingest volume is measured in messages per second rather than requests per
second. It consumes ports from `users` and `video` to label its output, and
publishes nothing.

Its read and write paths are almost entirely disjoint: writes are a firehose
into an append-only table, and reads are aggregate queries over precomputed
rollups. That is why they are described separately below.

## Use-Case View

### Architecturally-Significant Use Cases

| Use case                 | Description                                                      |
| ------------------------ | ---------------------------------------------------------------- |
| Absorb the firehose      | Sustained heartbeat ingest without loss or backpressure upstream |
| Roll up                  | Raw events are reduced to queryable aggregates on a schedule     |
| Report to a creator      | Aggregate questions answered in interactive time                 |
| Show a retention curve   | Per-second engagement across a video, from heartbeats            |
| Report in near real time | The first hours of a publication, before rollups have run        |

Absorbing the firehose is the significant one. It is the highest-throughput path
in the platform, and the place where the in-memory bus and JetStream are most
likely to behave differently under load.

## Logical View

### API

| Endpoint                                 | Method | Auth     | Description                                    |
| ---------------------------------------- | ------ | -------- | ---------------------------------------------- |
| `/analytics/events`                      | POST   | Optional | Client-side beacons: impressions, clicks.      |
| `/analytics/channels/{id}/overview`      | GET    | Creator  | Views, watch time, subscribers, over a period. |
| `/analytics/channels/{id}/videos`        | GET    | Creator  | Per-video performance, sortable.               |
| `/analytics/channels/{id}/subscribers`   | GET    | Creator  | Gains and losses over time.                    |
| `/analytics/channels/{id}/realtime`      | GET    | Creator  | The last 48 hours, at fine granularity.        |
| `/analytics/videos/{id}/overview`        | GET    | Creator  | One video's headline figures.                  |
| `/analytics/videos/{id}/retention`       | GET    | Creator  | The audience retention curve.                  |
| `/analytics/videos/{id}/traffic-sources` | GET    | Creator  | Where views came from.                         |
| `/analytics/videos/{id}/demographics`    | GET    | Creator  | Geography, device, language.                   |
| `/analytics/videos/{id}/engagement`      | GET    | Creator  | Likes, comments, shares over time.             |

Every reporting endpoint takes a period and a granularity, and is authorised
against the owning channel: a creator sees their own figures and nobody else's.

A traffic source is one of an open set. The specification lists today's sources
in `x-extensible-enum` rather than `enum`, and a new one ships without a version
change, so a client built before it shows the new source under its name instead
of failing the whole report.

`POST /analytics/events` is the only public write, and exists for things the
server cannot observe: a feed impression, a thumbnail click. It is rate-limited
per client, validated against a small closed set of event kinds, and never
trusted for anything a server-side event already covers. In particular it cannot
report a view; views come from `playback`, where the threshold is enforced.

### Models

| Model              | Description                                                  |
| ------------------ | ------------------------------------------------------------ |
| RawEvent           | An ingested event, partitioned by day.                       |
| VideoDailyRollup   | Per video per day: views, watch time, engagement.            |
| VideoHourlyRollup  | The same, hourly, for recent data.                           |
| RetentionBucket    | Per video: engagement per position bucket.                   |
| TrafficSource      | Per video per day per source: views.                         |
| Demographic        | Per video per day per dimension value: views.                |
| ChannelDailyRollup | Per channel per day, including subscriber deltas.            |
| RealtimeWindow     | A short in-memory-then-flushed window for the last 48 hours. |

The `analytics` schema is declared in `internal/analytics/models/schema.sql`.

`RawEvent` is append-only, partitioned by day, and dropped by partition rather
than by `DELETE`. It is by far the largest table in the platform. Rollups are
retained indefinitely; raw events for months, because raw retention is what lets
a definition be changed and history recomputed, and that is worth paying for
once.

### The pipeline

```
events → ingest buffer → raw_events (batched insert)
                              ↓
                    hourly rollup (scheduled)
                              ↓
                    daily rollup (scheduled)
                              ↓
                        reporting queries
```

Ingest never writes one row per event. Events accumulate in a buffer and are
inserted in batches on a size or time trigger, because per-event inserts at
heartbeat volume would make the database the platform's bottleneck in both
architectures and mask everything the study is trying to see.

Rollups are idempotent and recompute a whole window rather than incrementing.
Late events (and there are always late events, especially in the micro-services
build) are absorbed by the next recomputation instead of producing a correction
that has to be applied exactly once.

Reporting reads rollups only, never raw events. A creator's query is bounded by
the number of days in their period, not by the number of heartbeats their
audience generated.

### Near-real-time

Rollups run on a schedule, so the first hours of a publication would otherwise
be empty: exactly the window a creator watches most closely. `RealtimeWindow`
covers it: a coarse aggregate maintained on ingest, over the last 48 hours,
served by `/realtime` and discarded once the daily rollup covers the same
period.

It is explicitly labelled as approximate in the API. Two numbers for the same
period will disagree slightly, and saying so is better than quietly serving
whichever is to hand.

### Metrics defined

| Metric                    | Definition                                                             |
| ------------------------- | ---------------------------------------------------------------------- |
| Views                     | Count of `playback.view.recorded`. The threshold is `playback`'s.      |
| Watch time                | Sum of played seconds from heartbeats, excluding paused and buffering. |
| Average view duration     | Watch time over views.                                                 |
| Average percentage viewed | Average view duration over video duration.                             |
| Audience retention        | Share of views still playing at each position bucket.                  |
| Impressions               | Feed and search cards rendered, from client beacons.                   |
| Click-through rate        | Views over impressions.                                                |
| Subscribers gained/lost   | From `engagement`'s subscription events.                               |
| Engagement rate           | Likes plus comments over views.                                        |
| Traffic source            | Feed, search, related, playlist, channel page, external.               |

Views are counted from `playback`'s event rather than recomputed here. Two
modules applying their own threshold is the reliable way to end up with a video
page and a studio page that disagree, and no amount of care in either
implementation prevents it.

Retention is bucketed rather than per-second: a fixed number of buckets across
the video's duration, so a ten-hour video and a ten-second one cost the same to
store and to render.

### Ports provided

| Operation          | Used by | Purpose                         |
| ------------------ | ------- | ------------------------------- |
| `GetRealtimeViews` | `video` | Live view count on a video page |

### Ports consumed

| Provider | Operations                         | Why                               |
| -------- | ---------------------------------- | --------------------------------- |
| `users`  | `GetChannels`, `GetChannelForUser` | Authorise a creator; label output |
| `video`  | `GetVideos`                        | Titles and durations in reports   |

Both are called on the reporting path only. **Nothing on the ingest path calls a
port**, which is what allows ingest to keep up: a per-event cross-module call at
heartbeat volume would be the single worst decision available in this design.

### Events published

None.

### Events consumed

| Subject                                   | Contributes                          |
| ----------------------------------------- | ------------------------------------ |
| `streamy.playback.session.started`        | Sessions, devices, geography         |
| `streamy.playback.heartbeat.recorded`     | Watch time and retention             |
| `streamy.playback.view.recorded`          | Views                                |
| `streamy.engagement.rating.changed`       | Likes and dislikes                   |
| `streamy.engagement.subscription.created` | Subscriber gains                     |
| `streamy.engagement.subscription.deleted` | Subscriber losses                    |
| `streamy.comments.comment.created`        | Comment counts                       |
| `streamy.comments.comment.deleted`        | Comment counts                       |
| `streamy.video.published`                 | Catalogue, and the start of a series |
| `streamy.video.deleted`                   | Retire a video's series              |
| `streamy.notifications.notification.sent` | Notification reach                   |
| `streamy.users.profile.created`           | Platform growth: new accounts        |
| `streamy.users.channel.created`           | Platform growth: new channels        |
| `streamy.users.profile.deleted`           | Erase the user's raw events          |

Rollups are recomputed rather than incremented, so duplicate delivery does not
inflate a figure: the second copy lands in the same raw partition and is
deduplicated on `event_id` at rollup time. This is why the pipeline recomputes
windows rather than applying deltas: it makes at-least-once delivery a non-issue
by construction rather than by a dedupe table that has to be got right.

## Telemetry

| Metric                                | Purpose                                        |
| ------------------------------------- | ---------------------------------------------- |
| `streamy.analytics.ingest.rate`       | Events absorbed per second, by subject         |
| `streamy.analytics.ingest.lag`        | Occurrence to persistence: the firehose figure |
| `streamy.analytics.ingest.batch_size` | How well batching is holding up                |
| `streamy.analytics.ingest.dropped`    | Events lost to backpressure (must be zero)     |
| `streamy.analytics.rollup.duration`   | Cost of each rollup stage                      |
| `streamy.analytics.rollup.lag`        | How stale the newest rollup is                 |
| `streamy.analytics.late_events`       | Events arriving after their window rolled up   |
| `streamy.analytics.query.duration`    | Reporting latency, by endpoint and period      |

`streamy.analytics.ingest.lag` and `streamy.analytics.late_events` are the pair
that decide whether the event-driven design holds under load. Both should be
near zero in the monolith (the in-memory bus has no network in it), and whatever
JetStream and a consumer can achieve in micro-services. That difference is the
most direct measurement in the whole project of what asynchronous messaging
costs, on the one path where the volume is high enough for it to matter.

`streamy.analytics.ingest.dropped` must be zero in both builds. If it is not,
the module is losing creator-facing data, and no comparison of the two
architectures is worth reporting until it does.
