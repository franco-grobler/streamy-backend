---
Status: Draft
Version: 1.0.0
Owner: Franco Grobler
Last Updated: 2026-09-07
---

# Search

## Introduction

### Purpose

The search module answers queries over everything the platform publishes:
videos, channels and playlists. It owns an index built entirely from other
modules' events, and owns no authoritative data of its own.

### Scope

In scope: the search index, query and ranking, filters, suggestions, and index
maintenance.

Out of scope: recommendations, which are `feed`'s; a query is a stated intent
and a feed is an inferred one, and conflating them produces a module that is
good at neither.

## Architectural Representation

The purest read model in the platform: a projection maintained from events, with
one query endpoint in front of it. It consumes almost every module's events and
publishes none. Nothing depends on it except `feed`.

This makes it the cleanest illustration of an event-driven read model in the
study. Its correctness depends entirely on the bus, and its staleness is
directly measurable as the lag between a video being published and being
findable.

## Use-Case View

### Architecturally-Significant Use Cases

| Use case           | Description                                                        |
| ------------------ | ------------------------------------------------------------------ |
| Search             | A query returns ranked, filtered results across three entity types |
| Suggest            | Prefix completion as the user types                                |
| Stay current       | A newly published video becomes findable promptly                  |
| Respect visibility | A private or deleted video never appears, promptly                 |
| Rebuild            | The index is reconstructed from scratch after a schema change      |

Respecting visibility and rebuilding are the significant ones: the first because
a stale index is a privacy failure, the second because a projection that cannot
be rebuilt is a projection that can never be changed.

## Logical View

### API

| Endpoint             | Method | Auth     | Description                                    |
| -------------------- | ------ | -------- | ---------------------------------------------- |
| `/search`            | GET    | Optional | Query across videos, channels and playlists.   |
| `/search/suggest`    | GET    | Optional | Prefix suggestions.                            |
| `/search/reindex`    | POST   | Operator | Rebuild all or part of the index.              |
| `/search/index/{id}` | GET    | Operator | Inspect one document, for debugging staleness. |

`/search` takes `q`, `type`, and filters for upload date, duration, sort order,
and features such as captions or resolution: enough to exercise the ranking and
filtering path realistically without reproducing every facet YouTube offers.

`/search/suggest` matches the prefix locally and then, for authenticated
callers only, asks `recommendations` to reorder what it found. See
[suggestions](#suggestions).

Results are hydrated before they are returned: the index holds identifiers and
ranking signals, and titles, thumbnails and counts come from the owning modules
through batched port calls.

### Restricted mode

A video's document carries whether its creator marked it age-restricted,
indexed from `GetVideos` like its other values and refreshed when
`video.updated` lists `VIDEO_FIELD_AGE_RESTRICTED`. A signed-in viewer whose
restricted mode is on gets no age-restricted video in `/search`, except those
on their own channel. The filter is part of the index query, not a pass over
the hydrated page, so pages stay full and the cursor stays correct.

Results are the same for everyone otherwise, so the viewer's preference is
asked for (`users.GetViewerPreferences`) only when a page holds an
age-restricted video; the page is then read again with the filter, after one
`users.GetChannelForUser` to find the viewer's own channel. When `users` cannot
answer, restricted mode applies and the viewer's own channel is not exempt:
see [users](./users.md). Anonymous searches, and the `Query` port, which names
no viewer, are not filtered.

Suggestions are not filtered either, and this is a known gap, out of scope
here. `/search/suggest` completes from `search.query_log`, the queries people
typed, which carry no link to any video, so another viewer's query (an
age-restricted video's title, say) can still be suggested to a viewer whose
restricted mode is on. Closing it would mean matching logged queries against
age-restricted documents.

### Models

| Model            | Description                                                      |
| ---------------- | ---------------------------------------------------------------- |
| VideoDocument    | Indexed text and ranking signals for a video.                    |
| ChannelDocument  | Indexed text and ranking signals for a channel.                  |
| PlaylistDocument | Indexed text for a playlist.                                     |
| IndexState       | Per document: last event applied and when, for staleness checks. |
| QueryLog         | Queries and result counts, for suggestions and analysis.         |

The `search` schema is declared in `internal/search/models/schema.sql`.

The index is PostgreSQL full-text search (`tsvector` columns with GIN indexes),
not a separate engine. Elasticsearch would rank better and would also introduce
a second datastore into the comparison, with its own consistency model and
operational profile, in only one of the two builds. The point of this module in
the study is the projection, not the retrieval quality, and a second datastore
would confound the very thing being measured.

`IndexState` records the `occurred_at` of the last event applied to each
document. Events arrive unordered, so an update carrying an older timestamp than
what is stored is discarded rather than applied; otherwise a redelivered
`video.updated` from before a title change would silently revert it.

### Ports provided

| Operation | Used by | Purpose                                               |
| --------- | ------- | ----------------------------------------------------- |
| `Query`   | none    | Text-similar candidates, for a caller that needs them |

Nothing consumes it today. `feed` did, for related-video candidates, until
ranking moved to [recommendations](./recommendations.md), which builds those
candidates from co-visitation instead, because `search` calls
`recommendations` on the suggest path and a port cycle between two modules on
each other's hot path is not something to design in deliberately. The port is
kept rather than deleted, on the same footing as
`notifications.GetUnreadCount`.

### Ports consumed

| Provider          | Operations                                  | Why                                  |
| ----------------- | ------------------------------------------- | ------------------------------------ |
| `video`           | `GetVideos`                                 | Hydrate results                      |
| `users`           | `GetChannels`                               | Hydrate results                      |
| `users`           | `GetViewerPreferences`, `GetChannelForUser` | Apply a viewer's restricted mode     |
| `playlists`       | `GetPlaylists`                              | Hydrate results                      |
| `engagement`      | `GetVideoStats`                             | View and like counts on results      |
| `recommendations` | `RankSuggestions`                           | Personalise the order of completions |

Four batched calls per result page, regardless of how many results it holds.
That fixed fan-out is the module's architectural signature: cheap in the
monolith, four round trips in micro-services, and constant in both.

`RankSuggestions` is not one of the four. It is on the suggest path, not the
query path, and it is the only optional call this module makes (see
[suggestions](#suggestions) below).

### Events published

None.

### Events consumed

| Subject                              | Effect                                  |
| ------------------------------------ | --------------------------------------- |
| `streamy.video.published`            | Index the video                         |
| `streamy.video.updated`              | Reindex changed fields                  |
| `streamy.video.visibility.changed`   | Index or remove, depending on direction |
| `streamy.video.deleted`              | Remove                                  |
| `streamy.users.channel.created`      | Index the channel                       |
| `streamy.users.channel.updated`      | Reindex                                 |
| `streamy.users.profile.deleted`      | Remove the channel and its videos       |
| `streamy.playlists.playlist.changed` | Index, reindex or remove                |

### Suggestions

Prefix matching happens here, over this module's own `QueryLog`: it is local,
indexed and cheap, and the corpus of what people actually search for is this
module's to keep. Ordering the matches is
[recommendations](./recommendations.md)' job, through `RankSuggestions`, which
takes the bounded list of terms found and returns it reordered towards the
viewer's categories and channels.

The call is skipped entirely for anonymous callers, and for everyone else it is
made on a deadline shorter than the endpoint's own budget. If it does not return
in time the local order is served and
`streamy.recommendations.suggest.fallbacks` is incremented. Typeahead fires on a
keystroke, and an unavailable ranking has to degrade to a worse order rather
than to a slower one.

This is the one place in the platform where a cross-module call sits behind a
keystroke, which makes it the most likely boundary cost a person would actually
notice. Designing the fallback before taking the first measurement is
deliberate: a result showing that the micro-services build is slower here is
only interesting if the slower path was one a real deployment would have
shipped.

### Visibility is a removal, not a filter

When a video becomes private, its document is deleted from the index rather than
flagged. Filtering at query time would mean a private video's text still lives
in the index, and one bug in the filter exposes it.

The removal is still eventual, and the window between the event and the deletion
is exactly the exposure. It is measured as
`streamy.search.visibility.propagation.lag`, and comparing that number across
the two architectures is one of the more pointed results the project can
produce: the monolith closes the window in milliseconds, and the micro-services
build's answer is whatever JetStream and a consumer can manage under load.

Query-time filtering is retained as a second layer, precisely because the index
may be stale, but it is a backstop, not the mechanism.

### Rebuilding

`POST /search/reindex` rebuilds by walking the owning modules' ports rather than
by replaying the bus, because retention on the bus is finite and the modules are
authoritative. It builds into a new table and swaps, so search keeps working
throughout, and it is rate-limited so a rebuild cannot saturate the modules it
reads from.

A projection that cannot be rebuilt cheaply is one whose schema can never
change, which over the life of a system is worse than any query it fails to
answer.

## Telemetry

| Metric                                      | Purpose                                     |
| ------------------------------------------- | ------------------------------------------- |
| `streamy.search.query.duration`             | By result count and entity type             |
| `streamy.search.results`                    | Result-count distribution, including zeroes |
| `streamy.search.hydration.duration`         | The port-call half of a query               |
| `streamy.search.suggest.duration`           | Typeahead, including the ranking hop        |
| `streamy.search.index.lag`                  | Published to findable                       |
| `streamy.search.visibility.propagation.lag` | Hidden to unfindable: the exposure window   |
| `streamy.search.index.staleness`            | Oldest unapplied event                      |
| `streamy.search.reindex.duration`           | Full rebuild cost                           |

Splitting query duration from hydration duration is what makes the results
interpretable: the first is the same in both builds, and the second is entirely
architectural.

Analytics events: query volume and zero-result rate feed the platform figures in
[analytics](./analytics.md). Individual queries are not attributed to a viewer.
