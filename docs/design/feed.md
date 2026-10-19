---
Status: Draft
Version: 1.0.0
Owner: Franco Grobler
Last Updated: 2026-09-07
---

# Feed

## Introduction

### Purpose

The feed module decides what a viewer sees when they have not asked for anything
in particular: the home page, the subscriptions page, trending, and the videos
alongside the one they are watching. Where `search` answers a stated intent,
this module infers one.

### Scope

In scope: the home feed, the subscription feed, trending, related videos, the
not-interested endpoints, cursor paging, and the hydration that turns a ranked
list of identifiers into a page.

Out of scope: search; the underlying content and counters, which are hydrated
from their owners; and the ranking itself — candidate generation, scoring,
viewer signals, trending computation and the suppression rows behind the
not-interested endpoints — which belongs to
[recommendations](./recommendations.md).

That last exclusion is the module's defining one and it is worth being plain
about. This module used to own its own ranking. Extracting it leaves `feed` as
what it always mostly was: the widest hydration fan-out in the platform, in
front of a page cache. Ranking is now one more provider it calls, and the
architectural question this module answers is unchanged — what does it cost to
assemble a page out of six other modules.

## Architectural Representation

The widest fan-out on any read path in the platform. Building one home page
touches `recommendations` for the order and then `video`, `users`, `engagement`
and `comments` to hydrate it — five modules, five batched calls, before a single
row is rendered.

That makes it the module where the architectural difference is largest and least
ambiguous. Everything about its design is aimed at keeping that fan-out constant
and measurable rather than letting it grow with the page.

## Use-Case View

### Architecturally-Significant Use Cases

| Use case           | Description                                                     |
| ------------------ | --------------------------------------------------------------- |
| Build a home feed  | A ranked list of identifiers is hydrated into a page            |
| Subscription feed  | Recent videos from channels the viewer follows                  |
| Trending           | A platform-wide ranking, computed elsewhere and rendered here   |
| Related videos     | Videos alongside the one being watched                          |
| Degrade gracefully | A page still renders when a hydration dependency is unavailable |

Degrading gracefully is the significant one. This is the module where a
dependency failure is most likely and where the two architectures differ most:
in the monolith the calls cannot fail independently, and in micro-services five
of them can.

## Logical View

### API

| Endpoint               | Method | Auth     | Description                                    |
| ---------------------- | ------ | -------- | ---------------------------------------------- |
| `/feed/home`           | GET    | Optional | Personalised if authenticated, popular if not. |
| `/feed/subscriptions`  | GET    | Required | Recent videos from subscribed channels.        |
| `/feed/trending`       | GET    | Optional | Trending, by region and optionally category.   |
| `/videos/{id}/related` | GET    | Optional | Videos to watch next.                          |
| `/feed/not-interested` | POST   | Required | Suppress a video or channel from future feeds. |
| `/feed/not-interested` | DELETE | Required | Undo a suppression.                            |

All feeds are cursor-paginated, never offset-paginated. Feeds change while they
are being read, and offsets silently repeat and skip items as they do.

### Models

| Model     | Description                                               |
| --------- | --------------------------------------------------------- |
| FeedCache | A materialised page, briefly, keyed by viewer and cursor. |

The `feed` schema is declared in `internal/feed/models/schema.sql`.

One table. This module holds no durable state of its own — every page it serves
is assembled from a ranking it did not compute and content it does not own, and
the cache is the only thing it has a reason to write down.

That is a real result rather than an embarrassment. A module whose entire
persistent footprint is a cache is one that can be scaled horizontally without
coordination and restarted without consequence, and it is the clearest
statement in this design of what a hydration layer actually is.

### Ranking

Not here. Candidate generation, scoring, viewer signals and trending computation
belong to [recommendations](./recommendations.md), and this module reaches them
through `Recommend`, which returns identifiers and scores rather than content.

The split is what keeps hydration measurable. Ranking is CPU and local database
work whose cost tracks the candidate pool; hydration is cross-module calls whose
cost tracks the page. Holding both in one module meant one duration covering
two very different things, and no way to attribute a slow page to either.

### Ports provided

None.

### Ports consumed

| Provider          | Operations                           | Why                                         |
| ----------------- | ------------------------------------ | ------------------------------------------- |
| `recommendations` | `Recommend`                          | The ranked identifiers a page is built from |
| `video`           | `GetVideos`, `IsVisibleTo`           | Hydrate, and exclude unwatchable videos     |
| `users`           | `GetChannels`                        | Channel names and avatars                   |
| `engagement`      | `GetVideoStats`, `GetViewerState`    | Counts, and what the viewer already did     |
| `comments`        | `GetCommentCounts`                   | Comment counts on cards                     |
| `recommendations` | `SetSuppression`, `ClearSuppression` | Serve the not-interested endpoints          |

Six providers, and **exactly one call to each per page**. That invariant is the
module's core design rule, and `streamy.feed.hydration.calls` exists to enforce
it. Without it, a thirty-video page in micro-services becomes over a hundred
round trips, and the resulting numbers would describe an N+1 bug rather than an
architecture.

`recommendations.Recommend` is the one call that must happen before the others,
because its result is what the rest hydrate. That makes it the only serial hop
on the page: the five hydration calls fan out in parallel behind it, and the
page's floor is therefore one ranking round trip plus the slowest hydration,
not six round trips in sequence.

### Events published

None. A feed is derived, and nothing downstream depends on it.

### Events consumed

| Subject                            | Effect                                    |
| ---------------------------------- | ----------------------------------------- |
| `streamy.video.visibility.changed` | Invalidate cached pages holding the video |
| `streamy.video.deleted`            | Invalidate cached pages holding the video |
| `streamy.users.channel.updated`    | Refresh cached channel display data       |
| `streamy.users.profile.deleted`    | Drop the viewer's cached pages            |

Everything this module consumes now exists to keep `FeedCache` honest. The
signals that used to be built from these events moved with the ranking, and the
four that remain are cache invalidations — two of which are privacy
invalidations rather than cosmetic ones, on the same footing as `playback`'s.

### Degradation

If a hydration call fails, the page is still returned, without the data that
call would have provided: no comment count, no channel avatar, a card without a
view count. It never returns a 500 for a partial failure, and it never blocks on
a retry long enough to be worse than the missing data.

The exception is `video.IsVisibleTo`. If visibility cannot be established, the
candidate is dropped rather than shown, because the failure mode of guessing
wrong is exposing a private video.

`recommendations.Recommend` is a second exception, and a harder one. It is the
only serial call on the page, and a partial answer is not a thing it can give:
without an order there is nothing to hydrate. So a ranking failure falls back to
the cached page for that viewer and cursor if one is still held, and returns
`503` if not. It does not invent an order.

This is a genuine cost of extracting the ranking, and it should be recorded as
one rather than smoothed over. Before the split, a home page could always be
built from local tables and could only ever be degraded; after it, this module
has a hard read-path dependency that can fail outright, and in the monolith
that dependency cannot fail at all. `streamy.feed.degraded.responses` with
`recommendations` as the provider is therefore the number to watch: it is zero
in one build by construction, and whatever the network gives in the other.

Each dependency sits behind its own circuit breaker, so a slow provider stops
being called rather than consuming the page's entire latency budget. Every
degraded response increments `streamy.degraded.responses` with the provider that
failed.

In the monolith none of this can trigger. Reporting that as zero — from
instrumentation that is present and identical — is a stronger result than not
having measured it, and it is the number the recovery experiments compare
against.

## Telemetry

| Metric                            | Purpose                                         |
| --------------------------------- | ----------------------------------------------- |
| `streamy.feed.build.duration`     | Total, by feed type — the headline figure       |
| `streamy.feed.ranking.duration`   | The `Recommend` call, as this module sees it    |
| `streamy.feed.hydration.duration` | The five hydration calls, in parallel behind it |
| `streamy.feed.hydration.calls`    | Calls per page — must stay constant             |
| `streamy.feed.degraded.responses` | By failed provider                              |
| `streamy.feed.cache.hits`         | Page cache effectiveness                        |

`build.duration` now decomposes into two hops rather than a local half and a
remote one: the serial ranking call, and the parallel hydration fan-out behind
it. Both are architectural, which is a change from how this module used to be
measured and worth stating plainly.

The control that made the old split interpretable did not disappear, it moved.
`streamy.recommendations.rank.duration` is the local, architecture-independent
work that `streamy.feed.candidates.duration` used to cover, and the difference
between it and `streamy.feed.ranking.duration` is precisely what extracting
[recommendations](./recommendations.md) cost. Reporting that difference is the
point of having extracted it.

`streamy.feed.trending.compute.duration` moved with the computation and is now
`streamy.recommendations.trending.duration`.

Analytics events: none published. Feed impressions are reported by clients to
`analytics` directly, which is where impression-to-click figures belong.
