---
Status: Draft
Version: 1.0.0
Owner: Franco Grobler
Last Updated: 2026-09-07
---

# Notifications

## Introduction

### Purpose

The notifications module tells people that something happened: a channel they
follow published a video, someone replied to their comment, their upload
finished encoding. It owns the inbox those notifications land in, the
preferences that decide who gets what, and the fan-out that produces them.

### Scope

In scope: bell subscriptions and notification levels, the inbox, delivery
preferences, registered devices, and fan-out.

Out of scope: the subscription relationship itself, which is `engagement`'s
(this module holds the _notification level_ of a subscription, not its
existence); and the actual push transport, which is a delivery adapter rather
than a design concern.

## Architectural Representation

Purely event-driven on the way in, and the largest write amplification in the
platform on the way out: one event about one video becomes a row per subscriber.
A channel with a hundred thousand subscribers turns a single publication into a
hundred thousand writes.

That amplification is what makes this module worth its own boundary. In the
monolith the fan-out competes with request handling in one process; in
micro-services it is isolated and separately scalable. It is the second sharpest
architectural contrast after `transcode`.

## Use-Case View

### Architecturally-Significant Use Cases

| Use case              | Description                                                  |
| --------------------- | ------------------------------------------------------------ |
| Fan out a publication | One event becomes one notification per interested subscriber |
| Set a bell level      | A subscriber chooses all, personalised or none               |
| Read the inbox        | A viewer sees and marks notifications                        |
| Notify a creator      | Encoding results and moderation reach the creator            |
| Resume a fan-out      | A fan-out interrupted part way completes without duplicating |

Fan-out and its resumption are the significant ones. A fan-out is long-running,
must not duplicate under at-least-once delivery, and must survive the process
running it disappearing halfway through.

## Logical View

### API

| Endpoint                                   | Method | Auth     | Description                       |
| ------------------------------------------ | ------ | -------- | --------------------------------- |
| `/notifications`                           | GET    | Required | The inbox, most recent first.     |
| `/notifications/unread-count`              | GET    | Required | Badge count.                      |
| `/notifications/{id}/read`                 | POST   | Required | Mark one as read.                 |
| `/notifications/read-all`                  | POST   | Required | Mark everything as read.          |
| `/notifications/{id}`                      | DELETE | Required | Dismiss one.                      |
| `/users/me/notification-preferences`       | GET    | Required | Global preferences.               |
| `/users/me/notification-preferences`       | PUT    | Required | Replace them.                     |
| `/channels/{id}/notification-subscription` | GET    | Required | The bell level for a channel.     |
| `/channels/{id}/notification-subscription` | PUT    | Required | Set the bell level for a channel. |
| `/channels/{id}/notification-subscription` | DELETE | Required | Reset to the default.             |
| `/users/me/devices`                        | POST   | Required | Register a device for push.       |
| `/users/me/devices/{id}`                   | DELETE | Required | Deregister.                       |

`/notifications/unread-count` is separate from `/notifications` because clients
poll the badge far more often than they open the inbox, and it is served from a
counter rather than a count over the inbox table.

`GET /channels/{id}/notification-subscription` answers 404 for a channel with no
level of its own: one the viewer never set, or `DELETE` reset, follows their
default level.

A notification's kind is one of an open set. The specification lists today's
kinds in `x-extensible-enum` rather than `enum`, and a new one ships without a
version change, so a client built before it shows the entry plainly instead of
failing the inbox page that holds it.

### Models

| Model                    | Description                                                   |
| ------------------------ | ------------------------------------------------------------- |
| Notification             | One inbox entry: recipient, kind, subject, state, timestamps. |
| NotificationSubscription | A viewer's bell level for a channel: all, personalised, none. |
| Preferences              | Global settings: channels, kinds, quiet hours.                |
| Device                   | A registered push endpoint.                                   |
| FanoutJob                | A publication being fanned out, with a resumable cursor.      |
| DeliveryAttempt          | A push attempt and its outcome.                               |

The `notification` schema is declared in
`internal/notifications/models/schema.sql`.

The inbox is partitioned by recipient and pruned on a rolling window. It is the
largest table in the platform by row count (larger than watch history) because
of the amplification, and the only one where retention is a capacity decision
rather than a product one.

`FanoutJob` is the module's central object. A fan-out is not a loop inside an
event handler; it is a job with a persisted cursor over `GetSubscriberIDs`,
processed in pages. A handler looping over a hundred thousand subscribers holds
a message in flight for minutes, and whatever kills it loses the whole fan-out.

### Ports provided

| Operation        | Used by | Purpose                                         |
| ---------------- | ------- | ----------------------------------------------- |
| `GetUnreadCount` | none    | Badge counts, if another module ever needs them |

Nothing consumes it today. It is documented as provided because the inbox is the
one piece of state here another module might reasonably ask about, and defining
it now costs nothing.

### Ports consumed

| Provider          | Operations             | Why                                          |
| ----------------- | ---------------------- | -------------------------------------------- |
| `engagement`      | `GetSubscriberIDs`     | Enumerate a channel's subscribers, paginated |
| `users`           | `GetChannels`          | Channel name and avatar in the notification  |
| `users`           | `GetViewerPreferences` | Drop restricted subscribers for an age flag  |
| `video`           | `GetVideos`            | Video title and thumbnail, and its age flag  |
| `recommendations` | `GetViewerSignals`     | Filter a fan-out page by `personalised`      |

`GetSubscriberIDs` is the only unbounded port call in the platform, and this is
its only consumer. In the monolith it is a cursor over a local table; in
micro-services it is one round trip per page, so a hundred thousand subscribers
at a thousand per page is a hundred round trips for one publication. That number
is measured directly and is one of the more concrete costs the boundary imposes.

### Events published

| Subject                                   | When                      | Consumers   |
| ----------------------------------------- | ------------------------- | ----------- |
| `streamy.notifications.notification.sent` | A notification is created | `analytics` |

Published in batches, one message per fan-out page rather than per recipient.
Per-recipient messages would multiply the platform's largest write amplification
onto the bus as well.

### Events consumed

| Subject                                   | Produces                                         |
| ----------------------------------------- | ------------------------------------------------ |
| `streamy.video.published`                 | Fan-out to the channel's subscribers             |
| `streamy.comments.comment.created`        | Notify the video's creator and the parent author |
| `streamy.comments.comment.flagged`        | Notify the creator that moderation is waiting    |
| `streamy.transcode.job.failed`            | Notify the creator that encoding failed          |
| `streamy.engagement.subscription.created` | Notify the creator of a new subscriber           |
| `streamy.engagement.subscription.deleted` | Drop that viewer's bell level for the channel    |
| `streamy.video.deleted`                   | Remove notifications about the video             |
| `streamy.users.profile.deleted`           | Delete the recipient's inbox                     |

### Fan-out

1. `video.published` creates a `FanoutJob`, idempotent on video identifier, so
   redelivery finds the existing job and stops.
2. A worker leases the job and walks `GetSubscriberIDs` a page at a time.
3. For each page, filter by bell level and preferences, insert notifications in
   one batch, advance the cursor, and publish one `notification.sent`.
4. Push delivery is queued separately, so a failing push provider cannot stall
   the inbox.

Steps 3's insert and cursor advance are one transaction. A worker that dies
mid-fan-out loses its lease, another picks the job up at the recorded cursor,
and the pages already written are not written again. This is the same lease
mechanism `transcode` uses, for the same reason, and reusing it means one
implementation is measured under two very different workloads.

Notifications are unique on recipient, kind and subject, so even a lost cursor
cannot produce a duplicate in the inbox.

### Restricted mode

A new upload its creator marked age-restricted is not announced to a
subscriber whose restricted mode is on: they would not be shown the video, so
neither the inbox nor a push should show it to them. The flag is read from
`video.GetVideos` once per claim of the job, not taken from `video.published`,
so marking a video between publication and fan-out is honoured. For an
age-restricted video, each page's remaining recipients are checked in one
`users.GetViewerPreferences` call, and the restricted ones are counted in
`streamy.notifications.filtered` with the reason `restricted_mode`.

Restricted mode fails safe (see [users](./users.md)), and here that means the
page fails: when `video` or `users` cannot answer, the job is released for a
later attempt at the same cursor, as an `engagement` failure releases it,
rather than notifying a restricted subscriber or dropping everyone on the
page. A notification already delivered is not withdrawn when the creator marks
the video later, or when the subscriber turns restricted mode on later; opening
it is refused like any other way of opening the video.

### Levels

| Level          | Receives                                                |
| -------------- | ------------------------------------------------------- |
| `all`          | Every publication from the channel                      |
| `personalised` | Publications the viewer is likely to want (the default) |
| `none`         | Nothing, while remaining subscribed                     |

A bell level outlives nothing. When a viewer unsubscribes, the level row this
module holds for that channel is orphaned (`engagement` owns the relationship
it hung off, and that relationship is gone), so it is dropped rather than kept.
Resubscribing therefore starts from the default, which is what a viewer expects
and what stops an unbounded set of levels for channels nobody follows any more.
The handler is idempotent on the pair, so a redelivered unsubscribe is a no-op.

`personalised` filters using the same viewer signals that rank a feed, read
from [recommendations](./recommendations.md) through `GetViewerSignals` rather
than duplicated. Until that module existed this document claimed to read them
from `feed`, which provides no ports and never did; the signals living in one
place is what makes the claim true.

The call is batched per fan-out page rather than per recipient, for the same
reason every other hydration in the platform is: a page of a thousand
subscribers is one call, not a thousand. A subscriber with `none` is filtered out
before the notification is written, not after: the amplification is large
enough that writing rows nobody will see is a real cost.

## Telemetry

| Metric                                      | Purpose                                    |
| ------------------------------------------- | ------------------------------------------ |
| `streamy.notifications.fanout.duration`     | Event to last recipient written            |
| `streamy.notifications.fanout.size`         | Recipients per fan-out                     |
| `streamy.notifications.fanout.pages`        | Port calls per fan-out: the boundary cost  |
| `streamy.notifications.fanout.resumptions`  | Jobs picked up after a worker died         |
| `streamy.notifications.written`             | Rate, by kind                              |
| `streamy.notifications.filtered`            | Suppressed by level or preferences         |
| `streamy.notifications.delivery.failures`   | Push failures, by cause                    |
| `streamy.notifications.inbox.read.duration` | The read path                              |

`streamy.notifications.fanout.duration` against `fanout.size` is the module's
headline result: how long it takes a publication to reach every subscriber, as a
function of how many there are, in each architecture. It is the clearest
statement the project can make about write amplification across a service
boundary.

Analytics events: `notification.sent` feeds notification reach and click-through
in [analytics](./analytics.md).
