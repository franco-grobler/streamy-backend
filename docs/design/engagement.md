---
Status: Draft
Version: 1.0.0
Owner: Franco Grobler
Last Updated: 2026-09-07
---

# Engagement

## Introduction

### Purpose

The engagement module owns the relationships between a viewer and the platform's
content: what they liked, who they subscribe to, and what they have watched. It
also owns the counters those relationships produce, because a like count is
nothing but an aggregate of likes and splitting the two would put the same fact
in two schemas.

### Scope

In scope: ratings on videos, channel subscriptions, watch history, and the
aggregate counters derived from all three.

Out of scope: comments and comment ratings, which are `comments`'; playlists,
including Liked Videos as a viewable list, which are `playlists`'; the view
threshold, which is decided by `playback` so the platform has one definition of
a view; and the notification level of a subscription, which is
`notifications`'.

That last one is the mirror of what `notifications` says about this module, and
the pair is worth reading together. A subscription and a bell level look like
one fact and are two: the subscription is a relationship this module owns and
writes at viewer scale, and the level is a delivery preference that only means
anything to the module doing the delivering. Splitting them keeps each module
holding all of its own data, which is the rule everywhere else in the platform
and has no reason to bend here.

The cost is that a client rendering a subscriptions list with bell icons asks
two modules for it. That is a real cost, it is paid at the edge rather than
inside a module, and it is exactly the kind of composition this study is
supposed to be measuring rather than designing around.

Subscriptions live here rather than in `users` for a reason worth stating: a
subscription is not a property of a channel, it is a relationship created by a
viewer, and it is written at viewer scale rather than channel scale. Putting it
in `users` would make the identity module the busiest write path in the system.

## Architectural Representation

A high-write module that everything else reads through a batched port. It
consumes events to maintain counters and publishes events that drive
notifications and feeds. It holds no authoritative content of its own: every
row references a video or a channel owned elsewhere by bare UUID.

## Use-Case View

### Architecturally-Significant Use Cases

| Use case                    | Description                                                        |
| --------------------------- | ------------------------------------------------------------------ |
| Rate a video                | A viewer likes or dislikes, and the count moves                    |
| Subscribe to a channel      | A relationship is created and a notification path opens            |
| Show viewer state on a page | A listing shows what the caller has already liked or subscribed to |
| Maintain counters           | Aggregates stay correct under concurrent writes and redelivery     |
| Fan out to subscribers      | Notifications enumerate a channel's subscribers at scale           |

Counter maintenance is the significant one: it is where at-least-once delivery,
concurrency and the two architectures' consistency models all meet.

## Logical View

### API

| Endpoint                      | Method | Auth     | Description                                    |
| ----------------------------- | ------ | -------- | ---------------------------------------------- |
| `/videos/{id}/rating`         | PUT    | Required | Like or dislike.                               |
| `/videos/{id}/rating`         | DELETE | Required | Remove the caller's rating.                    |
| `/videos/{id}/stats`          | GET    | Optional | Counts, plus the caller's own rating.          |
| `/channels/{id}/subscription` | GET    | Required | The caller's subscription, or 404 if none.     |
| `/channels/{id}/subscription` | PUT    | Required | Subscribe.                                     |
| `/channels/{id}/subscription` | DELETE | Required | Unsubscribe.                                   |
| `/channels/{id}/subscribers`  | GET    | Optional | Subscriber count, and the list if made public. |
| `/users/me/subscriptions`     | GET    | Required | Channels the caller subscribes to.             |
| `/users/me/history`           | GET    | Required | Watch history, most recent first.              |
| `/users/me/history/{videoId}` | DELETE | Required | Remove one entry.                              |
| `/users/me/history`           | DELETE | Required | Clear history.                                 |
| `/users/me/history/pause`     | GET    | Required | Whether history is being recorded.             |
| `/users/me/history/pause`     | PUT    | Required | Stop recording history.                        |

`PUT` rather than `POST` for ratings and subscriptions, because both are
idempotent statements of a desired state rather than actions. A double-tapped
like on a flaky connection must not toggle.

### Models

| Model           | Description                             |
| --------------- | --------------------------------------- |
| Rating          | A viewer's like or dislike on a video.  |
| Subscription    | A viewer's subscription to a channel.   |
| HistoryEntry    | A video a viewer watched, and when.     |
| VideoCounters   | Views, likes, dislikes for a video.     |
| ChannelCounters | Subscribers, total views for a channel. |
| HistorySettings | Whether history is being recorded.      |

The `engagement` schema is declared in `internal/engagement/models/schema.sql`.

Counters are separate tables, not columns on a hypothetical video row, because
this module does not own videos. They are updated by `UPDATE ... SET n = n + 1`
under the row lock rather than read-modify-write, which is correct under
concurrency without the module holding a transaction open across a read.

Watch history is retained on a rolling window and pruned by a sweep. It is the
fastest-growing table in the platform and the one with the least long-term
value.

### Ports provided

| Operation          | Used by                                 | Notes                                 |
| ------------------ | --------------------------------------- | ------------------------------------- |
| `GetVideoStats`    | `video`, `feed`, `playback`, `comments` | Batched; counts for a set of videos   |
| `GetViewerState`   | `feed`, `video`, `comments`             | Batched; what this viewer already did |
| `GetSubscriberIDs` | `notifications`                         | Paginated; unbounded result set       |

`GetViewerState` is the reason a feed page is not two dozen calls. It answers
"of these thirty videos, which has this viewer liked, and of these channels,
which do they subscribe to" in one round trip.

`GetSubscriberIDs` is the one port in the platform with an unbounded result. A
channel with a million subscribers cannot be enumerated in a response, so it is
cursor-paginated, and `notifications` walks it in pages. In the monolith this is
a cursor over a local table; in micro-services it is a sequence of round trips,
and the difference is one of the more honest illustrations of what the boundary
costs.

### Ports consumed

| Provider | Operations    | Why                                                      |
| -------- | ------------- | -------------------------------------------------------- |
| `video`  | `GetVideos`   | Hydrate history and reject writes against deleted videos |
| `video`  | `IsVisibleTo` | Do not record history for something unwatchable          |
| `users`  | `GetChannels` | Hydrate the channels a listing shows                     |

### Events published

| Subject                                   | When                       | Consumers                                       |
| ----------------------------------------- | -------------------------- | ----------------------------------------------- |
| `streamy.engagement.rating.changed`       | A rating is set or cleared | `recommendations`, `playlists`, `analytics`     |
| `streamy.engagement.subscription.created` | A viewer subscribes        | `notifications`, `recommendations`, `analytics` |
| `streamy.engagement.subscription.deleted` | A viewer unsubscribes      | `notifications`, `recommendations`, `analytics` |

### Events consumed

| Subject                          | Effect                                             |
| -------------------------------- | -------------------------------------------------- |
| `streamy.playback.view.recorded` | Increment view counters; append to history         |
| `streamy.video.deleted`          | Delete ratings, history and counters for the video |
| `streamy.users.profile.deleted`  | Delete everything belonging to that viewer         |

### Counters under at-least-once delivery

Incrementing a counter is not idempotent, and every event may be delivered
twice. A redelivered `view.recorded` that increments again produces a view count
that drifts upward forever.

Each counter-affecting consumer therefore records the `event_id` it processed in
a dedupe table within the same transaction as the increment, and a duplicate is
dropped on the primary key. The dedupe table is pruned on the same window as the
events it guards.

This is the module's most important correctness property, and the one place
where the in-memory bus being genuinely at-least-once earns its keep: a monolith
bus that happened to deliver exactly once would leave the bug latent until the
services were split, and it would surface as counts that are correct in one
build and wrong in the other.

A periodic reconciliation recomputes counters from their source rows and reports
drift as a metric. It corrects nothing automatically: a counter that silently
repairs itself hides the delivery bug that caused it.

## Telemetry

| Metric                                        | Purpose                                      |
| --------------------------------------------- | -------------------------------------------- |
| `streamy.engagement.ratings`                  | Rate, by kind and outcome                    |
| `streamy.engagement.subscriptions`            | Created and deleted                          |
| `streamy.engagement.counter.drift`            | Reconciliation disagreement (should be zero) |
| `streamy.engagement.duplicate_events`         | Redeliveries caught by the dedupe table      |
| `streamy.engagement.history.write.duration`   | The heaviest write path                      |
| `streamy.engagement.subscriber_page.duration` | Cost of a fan-out page                       |

`streamy.engagement.counter.drift` is the correctness canary for the whole
event-driven design. If it is non-zero in one architecture and zero in the
other, the two builds are not equivalent and no performance comparison between
them means anything.

Analytics events: ratings and subscription changes feed the creator's engagement
and subscriber figures in [analytics](./analytics.md).
