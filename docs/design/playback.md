---
Status: Draft
Version: 1.0.0
Owner: Franco Grobler
Last Updated: 2026-09-07
---

# Playback

## Introduction

### Purpose

The playback module answers one question as fast as it can: _how do I watch this
video_. It assembles the manifest a player needs, decides whether the caller is
allowed to have it, and then tracks the session while it plays.

It is the hottest read path in the platform and the source of its highest-volume
event, so its design is dominated by two concerns that pull against each other:
the manifest request must be cheap, and the heartbeat stream must never slow it
down.

### Scope

In scope: playback manifests, access decisions at play time, signed delivery
URLs, playback sessions and heartbeats, and resume positions.

Out of scope: encoding and the renditions themselves, which are `transcode`'s;
serving the actual media bytes, which object storage and the CDN do; view counts
and watch time, which are derived from this module's events by `engagement` and
`analytics`.

## Architectural Representation

A read-mostly module in front of two ports and one very loud publisher. It calls
`video` for visibility and `transcode` for renditions, caches the result, and
emits session events that `analytics` consumes as a firehose.

Its per-request work is small and its per-request fan-out is large, which makes
it the clearest illustration of what inter-module calls cost: in the monolith
those two calls are function invocations, and in micro-services they are two
network round trips on the critical path of every video anyone watches.

## Use-Case View

### Architecturally-Significant Use Cases

| Use case                  | Description                                                      |
| ------------------------- | ---------------------------------------------------------------- |
| Start playback            | A viewer opens a video and gets a manifest they can play         |
| Refuse playback           | A private or deleted video is refused, promptly and consistently |
| Report progress           | A player sends heartbeats that become views and watch time       |
| Resume                    | A viewer returns to a video and continues where they stopped     |
| Absorb the heartbeat load | Sustained high-frequency writes without degrading the read path  |

Refusing playback promptly is the significant one. It is the only place where
stale cross-module state is a privacy failure, and it is the case where the two
architectures genuinely differ.

## Logical View

### API

| Endpoint                            | Method | Auth     | Description                                   |
| ----------------------------------- | ------ | -------- | --------------------------------------------- |
| `/playback/{videoId}`               | GET    | Optional | Everything a player needs to start.           |
| `/playback/{videoId}/manifest.m3u8` | GET    | Optional | The HLS master manifest, signed.              |
| `/playback/{videoId}/manifest.mpd`  | GET    | Optional | The DASH manifest, signed.                    |
| `/playback/sessions`                | POST   | Optional | Open a session; returns a session identifier. |
| `/playback/sessions/{id}/heartbeat` | POST   | Optional | Report position, quality and buffering.       |
| `/playback/sessions/{id}`           | DELETE | Optional | End a session cleanly.                        |
| `/playback/{videoId}/position`      | GET    | Required | The caller's resume position.                 |
| `/playback/{videoId}/position`      | PUT    | Required | Set the resume position.                      |

Most of these are `Optional` auth: anonymous viewing is the common case on a
video platform, and `auth`'s `AnonymousUser` model already anticipates it.
Anonymous sessions are keyed on a client-generated identifier, which is enough
to count a view and not enough to build a profile.

The heartbeat endpoint returns `202` and writes nothing synchronously. It
appends to the session's in-memory state and publishes an event. A heartbeat
that blocked on a database write would make the platform's most frequent request
also one of its most expensive, and would put `analytics` on the critical path
of watching a video.

`GET /playback/{videoId}` returns the rendition set, caption tracks, duration,
the signed manifest URL and the caller's resume position in one response, so a
player starts from a single round trip.

### Models

| Model           | Description                                                          |
| --------------- | -------------------------------------------------------------------- |
| PlaybackSession | One viewing: video, viewer or client, device, start, last heartbeat. |
| Heartbeat       | Position, playback rate, selected quality, buffering, at a moment.   |
| ResumePosition  | The last position per viewer per video.                              |
| ManifestCache   | A materialised manifest, keyed by video and rendition-set version.   |

The `playback` schema is declared in `internal/playback/models/schema.sql`.

Sessions and heartbeats are written in batches from a buffer, not per request.
Resume positions are upserted on session end and on a coarse interval, not on
every heartbeat, because they are the only part of this data a viewer would
notice being a few seconds stale.

`ManifestCache` is the module's main optimisation. Assembling a manifest needs
`video.IsVisibleTo` and `transcode.GetRenditions`; the second answer only
changes when the renditions do, so it is cached and invalidated by
`transcode.job.completed` and `video.deleted`.

The first answer is **not** cached, and this is the module's single most
important design decision. Visibility is an authorisation question, and a cached
`true` for a video that has since been made private is a privacy failure that
persists for the life of the cache entry. So the rendition set is cached and the
access decision is asked every time.

That has an architectural consequence worth stating: in micro-services, every
playback start carries one unavoidable network call to `video`, no matter how
warm anything is. That is a genuine, permanent cost of the boundary, and the
right response is to measure it rather than to cache it away.

### Ports provided

None. Nothing else in the platform needs to ask this module a synchronous
question; what it produces, it publishes.

### Ports consumed

| Provider    | Operations      | Cached | Why                                    |
| ----------- | --------------- | ------ | -------------------------------------- |
| `video`     | `IsVisibleTo`   | No     | Authorisation, per the reasoning above |
| `transcode` | `GetRenditions` | Yes    | Changes only when encoding completes   |
| `video`     | `GetVideos`     | Yes    | Title and duration for the player      |

### Events published

| Subject                               | Volume    | Consumers                                    |
| ------------------------------------- | --------- | -------------------------------------------- |
| `streamy.playback.session.started`    | Moderate  | `analytics`                                  |
| `streamy.playback.heartbeat.recorded` | Very high | `analytics`                                  |
| `streamy.playback.view.recorded`      | Moderate  | `engagement`, `recommendations`, `analytics` |

`heartbeat.recorded` is the firehose. One message per viewer every few seconds,
which at any interesting concurrency is the highest-rate subject in the system
by a wide margin. It is batched before publishing — several heartbeats per
message — because per-heartbeat messages would spend more effort on framing and
tracing than on the payload.

`view.recorded` is published once per session, when the session first crosses
the view threshold. Deciding what counts as a view **here** rather than in
`analytics` means every downstream consumer agrees on the number, and the
platform never has two different view counts to reconcile.

### Events consumed

| Subject                            | Effect                                           |
| ---------------------------------- | ------------------------------------------------ |
| `streamy.transcode.job.completed`  | Invalidate and rebuild the cached manifest       |
| `streamy.video.updated`            | Invalidate cached video metadata                 |
| `streamy.video.visibility.changed` | Invalidate; end sessions for a now-private video |
| `streamy.video.deleted`            | Invalidate and refuse further playback           |

### Counting a view

A session counts as a view once, when it has been playing for at least the
threshold — thirty seconds, or the whole video if shorter — with heartbeats
consistent with actual playback rather than a paused or buffering player.
Repeated views from the same viewer within a short window collapse to one.

The rules live here, in one place, and the resulting `view.recorded` event is
what everyone else counts. The alternative — every consumer applying its own
threshold — guarantees the number on the video page and the number in the
creator's studio eventually disagree.

## Telemetry

| Metric                                   | Purpose                                             |
| ---------------------------------------- | --------------------------------------------------- |
| `streamy.playback.startup.latency`       | Request to playable manifest — the user-visible one |
| `streamy.playback.manifest.cache.hits`   | Cache effectiveness                                 |
| `streamy.playback.access.check.duration` | Cost of the uncacheable `IsVisibleTo` call          |
| `streamy.playback.heartbeats`            | Rate, by session type                               |
| `streamy.playback.heartbeat.batch_size`  | How well batching is working                        |
| `streamy.playback.sessions.active`       | Concurrent viewers                                  |
| `streamy.playback.rebuffer.ratio`        | Reported by players, quality of experience          |
| `streamy.playback.quality.switches`      | Adaptation behaviour                                |

`streamy.playback.startup.latency` is the platform's headline user-facing
number, and `streamy.playback.access.check.duration` is the part of it the
architecture is responsible for. Reporting them together is what turns "the
micro-services build is slower" into a statement about a specific, justified
call.

Spans cover the manifest assembly and both port calls. Heartbeats are sampled
rather than fully traced — at their volume, tracing every one would cost more
than serving them, and the aggregate is what matters.

Analytics events: the three published subjects are the entire input to the
creator's watch-time and retention figures. See [analytics](./analytics.md).
