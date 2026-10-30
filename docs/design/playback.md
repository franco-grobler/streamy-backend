---
Status: Draft
Version: 1.0.0
Owner: Franco Grobler
Last Updated: 2026-10-28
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

The heartbeat endpoint returns `202` and writes nothing to the database. It
applies the sample to the session's live state — one atomic script in Valkey,
shared by every replica (see [Live session state](#live-session-state)) — and
buffers the heartbeat for publishing. A heartbeat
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

### Live session state

Crediting watch time needs the previous sample: when it arrived, where the
player was, and whether it was playing. That state changes on every heartbeat,
and with more than one replica behind a plain Service consecutive heartbeats of
one session land on different replicas. Kept per process, each replica held its
own copy, credited time against its own last heartbeat, and the copies'
flushes overwrote each other; adopting a session from the database on each
replica also put a database read on the hot path. So the live state of every
open session is in one place every replica shares: Valkey.

`models.LiveSessions` is that store, with two implementations chosen by
`sessions.store`: `valkey` (`services.ValkeySessions`), and `memory`
(`services.MemorySessions`) for tests and a single process without Valkey.
Both pass one contract suite, and a test drives both with the same random
heartbeats and requires identical state, so the Lua below is exactly the Go
rule. With two or more replicas the store must be `valkey`.

Keys, under `playback:live:`:

| Key            | Type       | Holds                                                         |
| -------------- | ---------- | ------------------------------------------------------------- |
| `s:<session>`  | hash       | The record plus `last`, `playing`, `quality`, and what is owed |
| `dirty`        | sorted set | Sessions owed a write, scored by when they are due            |
| `active`       | sorted set | Open sessions, scored by their last heartbeat, for the sweep  |
| `v:<video>`    | sorted set | A video's sessions, for `video.visibility.changed` and delete |
| `u:<user>`     | sorted set | A viewer's sessions, for `users.profile.deleted`              |

A session's hash expires `sessions.timeout + sessions.sweepInterval + 30s`
after its last change: the sweep ends a silent session before then, and the
flush writes it. The indexes expire with their last member.

Every operation is one Lua script, run with `EVALSHA` (valkey-go caches the
hash and falls back to `EVAL` when the server has not seen the script), so it
is atomic and costs one round trip. Time comes from the caller — the script
takes `now` — so replicas never depend on Valkey's clock and tests use a fake
one; a replica whose clock is behind a session's last beat credits nothing
rather than winding it back.

- **Heartbeat** applies the crediting rule — playing at both ends, forward
  movement, `min(elapsed, moved / rate)` capped at twice the heartbeat
  interval, buffering credited the same way, quality switches — marks the
  session dirty and returns its video, viewer, whether it switched quality, and
  whether **this** beat crossed the view threshold. The crossing happens inside
  the script, so exactly one beat of a session, on whichever replica, crosses
  it; the view is recorded in the session's state (`vp`) for the flush to
  publish, so it does not depend on that replica surviving its buffer window.
- **Open** writes the session to Valkey, owed a write, so the next flush on
  any replica inserts it into Postgres; `session.started` is buffered by the
  replica that opened it.
- **Seed**: a heartbeat or end for a session Valkey does not hold (its TTL
  passed, or Valkey restarted) loads it from Postgres once and writes it only
  if the key is still absent, as `SET NX` would, so two replicas seeding at
  once agree on one state. What changed since the last flush is lost with the
  Valkey that held it; what was written is kept, and a view already recorded
  is not counted again. A forgotten session is left as a tombstone, so it
  cannot be seeded back from rows not yet deleted.
- **Claim**: each replica's flush claims up to `heartbeat.maxBatch` due
  sessions, removing them from `dirty` and clearing what it owes in the same
  script, so no two flushes write the same change. It writes them — sessions,
  resume positions, `view.recorded` — with its own buffered `session.started`
  and `heartbeat.recorded` in one Postgres transaction. If the transaction
  fails the claims are restored for any replica to retry. A resume position
  not yet due re-enters `dirty` scored for when it is, so a silent session's
  position is still written on `sessions.resumeInterval`.
- **End** (`DELETE`) marks the session ended and claims it in one script, and
  the replica writes the final state before responding. A flush elsewhere that
  claimed an earlier state may commit after it; the session upsert only moves a
  row forward (latest heartbeat and its position, greatest watch and buffering
  time, first end, view once), so the late write cannot lose the final state.
- **Sweep** ends sessions in `active` silent past `sessions.timeout`, on any
  replica; ending is atomic, so each session is ended, and counted out of
  `streamy.playback.sessions.active`, once.
- **End video / Forget** use the video and viewer indexes:
  `video.visibility.changed` to private ends a video's sessions;
  `video.deleted` and `users.profile.deleted` tombstone them before the rows
  are deleted, so no flush writes them back. A flush that claimed one of them
  just before, on another replica, can still commit after the delete; the
  window is one transaction long.

`heartbeat.recorded` stays buffered per replica: each heartbeat is a fact about
one request, consumers need no shared state to use it, and delivery is
unordered anyway. Only the session state needs one owner.

The heartbeat script names its index keys from the session hash, which a
Valkey Cluster would reject across slots; the deployment runs one Valkey node,
which is all this needs. Valkey holds nothing that cannot be rebuilt — the
database is the record, and a lost session is reseeded from it — so it runs
without persistence.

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
| `streamy.playback.live.duration`         | Latency of each live-state script, by op and store  |
| `streamy.playback.live.seeds`            | Sessions reseeded from the database, by outcome     |
| `streamy.playback.live.claims`           | Sessions one flush claimed                          |

`streamy.playback.startup.latency` is the platform's headline user-facing
number, and `streamy.playback.access.check.duration` is the part of it the
architecture is responsible for. Reporting them together is what turns "the
micro-services build is slower" into a statement about a specific, justified
call.

Each request that uses the live store also reports its time there as
`Server-Timing: live;dur=<ms>` (`services.LiveTiming`). With Valkey that is a
round trip both builds pay alike, so the load tests record it apart from the
rest of the request (`loadtest/README.md`): a heartbeat's latency is reported
as Valkey's share and the remainder, and only the remainder says anything
about the architecture.

`streamy.playback.sessions.active` is added to by the replica that opens a
session and subtracted from by the one that ends it, so its sum over replicas
is the platform's concurrent viewers.

Spans cover the manifest assembly, both port calls, and every live-state
script (`playback.live.<op>`). Heartbeats are sampled
rather than fully traced — at their volume, tracing every one would cost more
than serving them, and the aggregate is what matters.

Analytics events: the three published subjects are the entire input to the
creator's watch-time and retention figures. See [analytics](./analytics.md).
