---
Status: Draft
Version: 1.0.0
Owner: Franco Grobler
Last Updated: 2026-09-08
---

# Recommendations

## Introduction

### Purpose

The recommendations module decides what order things go in. It owns the model of
what a viewer appears to be interested in, the signals that make one video a
better candidate than another, and the scoring pass that turns a pool of
candidates into a ranked page. `feed` asks it what to show; `search` asks it how
to order the completions it offers.

It owns no content. Every row it holds is a signal derived from another module's
events, and everything it returns is identifiers and scores — never a video, a
channel or a title. Hydration is the caller's job and stays that way.

### Scope

In scope: the viewer preference model, per-item ranking features, co-visitation,
candidate generation, the scoring pass, trending computation, suppressions, and
the ranking of query suggestions.

Out of scope: hydration and the viewer-facing feed surface, which are `feed`'s;
the search index and query execution, which are `search`'s; and the interactions
the signals are derived from, which belong to the modules that own them. This
module reads no table it did not build.

The machine learning a production recommender would use stays out of scope. The
weights here are configuration and the model is a decayed affinity vector, which
is enough to produce a realistic _workload_ — several bounded candidate queries,
a merge, a scoring pass, and a page — without making retrieval quality a
variable in an experiment about architecture. A better model would change the
quality of the results without changing the shape of the work.

## Architectural Representation

The second compute-heavy module in the platform, and the first one on a read
path. Like `transcode` it consumes no ports: everything it needs arrives in an
event, which is what lets it be deployed and scaled independently of everything
else. Unlike `transcode`, its work is measured in milliseconds and sits directly
between a viewer and their home page.

It has two halves that behave differently under the two architectures. The
online half scores a few hundred candidates per request and has to be fast. The
offline half — trending, co-visitation, signal decay — is scheduled batch work
that in the monolith competes for CPU with every request the platform serves,
including the feed requests that depend on its output, and in micro-services
does not.

That split is the reason this is a module boundary and not a package inside
`feed`. It is also the reason the boundary costs something real: extracting it
buys independent scaling of the batch half and charges one network round trip on
the critical path of every feed page and every keystroke in the search box.
Whether that trade is worth making is precisely the kind of question this
project exists to answer with a number.

## Use-Case View

### Architecturally-Significant Use Cases

| Use case          | Description                                                       |
| ----------------- | ----------------------------------------------------------------- |
| Rank a feed       | A pool of candidates becomes an ordered page for one viewer       |
| Order suggestions | Prefix completions are reordered towards what this viewer watches |
| Relate            | Videos alongside the one being watched, from co-visitation        |
| Start cold        | A viewer with no history still gets a defensible order            |
| Recompute         | Trending and co-visitation are rebuilt on a schedule              |
| Forget            | A viewer resets their model and the very next page reflects it    |

Ranking a feed and ordering suggestions are the significant ones. The first puts
a port call on the critical path of the home page; the second puts one on the
critical path of a keystroke, and is the place in the platform where a network
hop is most likely to be visible to a person rather than to a dashboard.

## Logical View

### API

| Endpoint                           | Method | Auth     | Description                                       |
| ---------------------------------- | ------ | -------- | ------------------------------------------------- |
| `/recommendations/me/signals`      | GET    | Required | The caller's own preference model.                |
| `/recommendations/me/signals`      | DELETE | Required | Reset it, and every page after it.                |
| `/recommendations/trending`        | GET    | Operator | The current snapshot, by region and category.     |
| `/recommendations/profiles`        | GET    | Operator | The ranking profiles, and which one is active.    |
| `/recommendations/profiles/active` | PUT    | Operator | Switch the active profile.                        |
| `/recommendations/recompute`       | POST   | Operator | Force a trending or co-visitation rebuild.        |
| `/recommendations/explain`         | GET    | Operator | Why a video scores where it does, for one viewer. |

Feeds are not served here. `feed` owns the viewer-facing surface and reaches
this module through a port, for the same reason `transcode` keeps its
creator-facing status on `video`: a client should talk to one module about one
thing, and the extra hop is itself a measurement.

What is left is the transparency a viewer is owed about their own model, and the
controls an experiment needs. `GET /recommendations/me/signals` exists because a
preference model a viewer cannot see is one they cannot correct, and the
`DELETE` beside it is what makes looking at it worth anything.

`/recommendations/explain` is the counterpart to `search`'s
`/search/index/{id}`. When a page comes out ranked oddly the question is always
which signal did it, and reconstructing that from logs after the fact is
guesswork.

### Models

| Model              | Description                                                      |
| ------------------ | ---------------------------------------------------------------- |
| ViewerSignals      | Per viewer: category and channel affinities, with recency decay. |
| ItemFeatures       | Per video: velocity, popularity, freshness, category, duration.  |
| CoVisitation       | Video pairs, and how often one session held both.                |
| SubscriptionSource | The channels a viewer subscribes to, projected from events.      |
| TrendingSnapshot   | A precomputed ranking, by region and category.                   |
| Suppression        | A viewer's not-interested signal on a video or a channel.        |
| RankingProfile     | A named set of weights, and which one is active.                 |

The `recommendation` schema is declared in
`internal/recommendations/models/schema.sql`.

`ViewerSignals` is deliberately small — a bounded number of categories and
channels per viewer, weighted and decayed — because it is read on every feed
request. A model that grew with watch history would make the hot path scale with
how long someone has been on the platform. It is a summary of behaviour, not a
copy of it: `engagement` owns watch history, and duplicating it would mean two
modules disagreeing about what someone watched.

`CoVisitation` is the one table here that grows quadratically, so only the
strongest few co-watched videos per video are retained and the rest are dropped
at rebuild. An untruncated co-visitation matrix is the fastest way to turn a
recommender into a storage problem.

`RankingProfile` is what makes the weights configuration rather than code. An
experiment switches arms with a `PUT` rather than a rebuild, so the same binary
produces both arms and the comparison is not confounded by a deployment landing
between them.

### Ports provided

| Operation          | Used by         | Notes                                           |
| ------------------ | --------------- | ----------------------------------------------- |
| `Recommend`        | `feed`          | Ranked identifiers for a surface; page-bounded  |
| `RankSuggestions`  | `search`        | Reorders a bounded list of completions          |
| `GetViewerSignals` | `notifications` | Whether a publication earns a personalised bell |
| `SetSuppression`   | `feed`          | Records a not-interested signal                 |
| `ClearSuppression` | `feed`          | Undoes one                                      |

`Recommend` returns identifiers and scores, never content. That is what keeps
this module off the hydration path: a page of thirty items is thirty UUIDs, a
score and a source label, whatever the videos behind them turn out to be. A
version returning hydrated cards would have this module calling `video` and
`users` on every feed request, and the platform would hydrate the same page
twice.

`GetViewerSignals` is what `notifications` already assumed existed. Its document
says the `personalised` bell level "filters using the same viewer signals `feed`
maintains, read through a port rather than duplicated" — but `feed` provides no
ports, and never did. Moving the signals here is what makes that sentence true.

`SetSuppression` and `ClearSuppression` are the only writes, and they are port
calls rather than events because a viewer who presses "not interested" expects
the next page to reflect it. An event would make that a race they can see.

### Ports consumed

None. Everything this module needs arrives in an event, which is what allows it
to be deployed and scaled independently — the same property `transcode` has, and
for the same reason.

That is load-bearing rather than incidental. A scoring pass that called `video`
or `engagement` per candidate would turn a thirty-item page into a hundred round
trips in micro-services, and the module would be measuring an N+1 rather than an
architecture.

### Events published

None. A ranking is derived, and nothing downstream depends on it.

### Events consumed

| Subject                                   | Effect                                                 |
| ----------------------------------------- | ------------------------------------------------------ |
| `streamy.video.published`                 | Add to the candidate pool and seed item features       |
| `streamy.video.updated`                   | Refresh the features derived from metadata             |
| `streamy.video.visibility.changed`        | Add to or drop from the pool                           |
| `streamy.video.deleted`                   | Drop from the pool, features and co-visitation         |
| `streamy.playback.view.recorded`          | Update viewer signals, item velocity and co-visitation |
| `streamy.engagement.rating.changed`       | Update viewer signals and item velocity                |
| `streamy.engagement.subscription.created` | Add the channel to the viewer's sources                |
| `streamy.engagement.subscription.deleted` | Remove it                                              |
| `streamy.users.channel.updated`           | Refresh channel features                               |
| `streamy.users.profile.deleted`           | Erase the viewer's signals, sources and suppressions   |

Consuming these while calling no port requires `streamy.video.published` to
carry the fields a ranking needs: `channelId`, `categoryId`, `durationSeconds`
and `publishedAt`. That is more than an identifier and still far short of a fat
event — it is the minimum context a consumer needs to act, which is what the
payload rule in
[inter-module communication](./inter-module-communication.md) asks for.

Without it this module would call `video.GetVideos` on its ingest path, and an
ingest path that calls a port is the single worst decision available in a design
like this one. [analytics](./analytics.md) documents why at length, and the
reasoning transfers unchanged.

### Ranking

```
candidates → merge → dedupe → score → diversify → filter → page
```

Candidates are generated per source, each query bounded:

| Source          | Produces                                                     |
| --------------- | ------------------------------------------------------------ |
| `subscriptions` | Recent videos from the viewer's `SubscriptionSource`         |
| `trending`      | The current snapshot for the viewer's region                 |
| `covisitation`  | Videos co-watched with the seed, for related                 |
| `affinity`      | Recent videos in the viewer's strongest categories, channels |
| `fresh`         | Recent publications, so a thin pool still fills a page       |

Scoring is a weighted sum over recency, popularity, affinity to the viewer's
signals, and — for related — co-visitation strength, minus a diversity penalty
for each channel already represented on the page. The weights come from the
active `RankingProfile`.

Suppressions and already-watched videos are removed at the end rather than the
beginning, so that the filter cannot silently shrink a page below the requested
size. The candidate pool is over-generated against the page size for the same
reason.

### Cold start

A viewer with no signals — new, anonymous, or one who has just pressed
`DELETE` — is ranked on popularity, freshness and region alone. That produces
the anonymous ranking, which is the correct answer, and the module says so
rather than inventing an affinity out of nothing.

Cold start matters more than it looks in a study about architecture. It is the
case where the round trip to this module returns something the caller could have
derived from trending alone, and still costs a full round trip in
micro-services. `streamy.recommendations.coldstart.rate` reports how often the
platform pays it.

### Suggestions

`search` matches a prefix against its own query log, which is local, indexed and
cheap, and then calls `RankSuggestions` with the bounded list of terms it found.
This module reorders them towards the viewer's categories and channels and hands
them back. `search` keeps the corpus; this module supplies the order.

The call is skipped entirely for anonymous callers, and for everyone else it is
made on a deadline shorter than the endpoint's own budget. If it does not return
in time `search` serves its local order and increments
`streamy.recommendations.suggest.fallbacks`. Typeahead fires on a keystroke, and
an unavailable ranking has to degrade to a worse order rather than to a slower
one.

This is the sharpest latency contrast in the platform. In the monolith the
reorder is a function call over a list already in memory; in micro-services it
is a network round trip per keystroke. Whether that is affordable is worth
answering with a measurement rather than an opinion, and it is the reason the
fallback exists before the first number is taken rather than after.

### Offline work

Three scheduled jobs, all recomputations rather than increments:

| Job           | Rebuilds                                                            |
| ------------- | ------------------------------------------------------------------- |
| Trending      | The snapshot, per region and category                               |
| Co-visitation | The strongest co-watched set per video, from recent sessions        |
| Decay         | Viewer signals, so a year-old interest stops outranking last week's |

They take a lease with an expiry, the same mechanism `transcode` and
`notifications` use and for the same reason: a worker that dies holds a lease
that expires, where a worker that marked a row running would leave it running
forever. Reusing one implementation across a third workload is worth more to the
study than three tuned ones.

Recomputing rather than incrementing is the choice [analytics](./analytics.md)
makes, for the same reason: it makes at-least-once delivery a non-issue by
construction rather than by a dedupe table that has to be got right. A
redelivered `view.recorded` cannot inflate a ranking that is rebuilt from rows.

In the monolith these jobs share a process with every request the platform
serves, including the feed requests waiting on their output. That contention is
this module's headline architectural question, and it is the same question
`transcode` asks — asked here on a read path, where the answer is visible to a
viewer rather than to a creator.

## Telemetry

| Metric                                          | Purpose                                           |
| ----------------------------------------------- | ------------------------------------------------- |
| `streamy.recommendations.rank.duration`         | The online scoring pass — local work, both builds |
| `streamy.recommendations.candidates.duration`   | Candidate generation, the architecture-free half  |
| `streamy.recommendations.candidates.count`      | How many candidates a page actually scores        |
| `streamy.recommendations.suggest.duration`      | The typeahead path                                |
| `streamy.recommendations.suggest.fallbacks`     | Suggest calls that timed out and lost their order |
| `streamy.recommendations.coldstart.rate`        | Requests answered with no viewer signals          |
| `streamy.recommendations.signals.staleness`     | Oldest unapplied event per viewer model           |
| `streamy.recommendations.trending.duration`     | Cost of the scheduled recomputation               |
| `streamy.recommendations.covisitation.duration` | Cost of the co-visitation rebuild                 |
| `streamy.recommendations.workers.busy`          | Concurrency the offline half actually achieves    |

Splitting `rank.duration` from the caller's view of the same call is what makes
this module interpretable, and it is the same split `feed` uses on hydration.
The scoring pass is local database and CPU work and should be near-identical in
both builds; everything `feed` sees on top of it is the boundary. If the first
differs between builds, something other than the architecture is being measured.

The pairing worth reporting is `rank.duration` against
`streamy.feed.hydration.duration`. Extracting this module moved candidate
generation from inside `feed` — where [feed](./feed.md) used it as the
architecture-independent control — to the far side of a port. The control is not
lost, but it has moved: it is now local inside this module, and the hop that
replaced it is exactly the cost the extraction bought.

Spans cover candidate generation per source, the scoring pass, and each offline
job, so a slow page can be attributed to a source rather than to the module.

Analytics events: none. What a viewer is shown is platform behaviour; what they
then watch is `playback`'s to report, and the impression-to-click figures belong
in [analytics](./analytics.md).
