---
Status: Draft
Version: 1.0.0
Owner: Franco Grobler
Last Updated: 2026-09-07
---

# Comments

## Introduction

### Purpose

The comments module owns the conversation underneath a video: top-level
comments, their replies, the ratings on them, and the moderation apparatus a
creator needs to keep that conversation usable.

### Scope

In scope: comment threads and replies, comment ratings, creator controls
(pinning, hearting, holding for review, blocked words), reporting, and the
moderation queue.

Out of scope: video ratings and subscriptions, which are `engagement`'s; and
notifying anyone that a comment was written, which is `notifications`' job in
response to this module's events.

Comment ratings live here rather than in `engagement` even though they are the
same shape as video ratings. The alternative is a module that owns a comment's
text but not its score, and every read of a comment list becoming a cross-module
join. The duplication is small; the coupling it avoids is not.

## Architectural Representation

A self-contained module with a moderate read path and a write path that fans out
to notifications. It consumes `users` and `video` to hydrate and authorise, and
publishes events that drive notifications and analytics. Nothing reads its data
except through its port.

## Use-Case View

### Architecturally-Significant Use Cases

| Use case            | Description                                                   |
| ------------------- | ------------------------------------------------------------- |
| Comment on a video  | A viewer writes, subject to the creator's settings            |
| Read a thread       | A deep, paginated tree is rendered without unbounded queries  |
| Hold for review     | A comment is written but not shown until the creator approves |
| Moderate            | A creator works a queue of held and reported comments         |
| Notify participants | The creator and the parent author learn about a reply         |

Reading a thread is the significant one. Comment trees are the classic
unbounded-recursion problem, and the shape chosen here is what keeps the read
path predictable in both architectures.

## Logical View

### API

#### Reading and writing

| Endpoint                 | Method | Auth              | Description                                  |
| ------------------------ | ------ | ----------------- | -------------------------------------------- |
| `/videos/{id}/comments`  | GET    | Optional          | Top-level comments, by relevance or recency. |
| `/videos/{id}/comments`  | POST   | Required          | Add a top-level comment.                     |
| `/comments/{id}`         | GET    | Optional          | One comment.                                 |
| `/comments/{id}`         | PATCH  | Author            | Edit, marking the comment as edited.         |
| `/comments/{id}`         | DELETE | Author or creator | Remove.                                      |
| `/comments/{id}/replies` | GET    | Optional          | Replies, paginated.                          |
| `/comments/{id}/replies` | POST   | Required          | Reply.                                       |
| `/comments/{id}/rating`  | PUT    | Required          | Like or dislike a comment.                   |
| `/comments/{id}/rating`  | DELETE | Required          | Remove the caller's rating.                  |
| `/comments/{id}/report`  | POST   | Required          | Report to the creator and the platform.      |

#### Creator controls

| Endpoint                             | Method | Auth    | Description                                 |
| ------------------------------------ | ------ | ------- | ------------------------------------------- |
| `/comments/{id}/pin`                 | PUT    | Creator | Pin to the top of the thread.               |
| `/comments/{id}/pin`                 | DELETE | Creator | Unpin.                                      |
| `/comments/{id}/heart`               | PUT    | Creator | Heart a comment.                            |
| `/comments/{id}/heart`               | DELETE | Creator | Remove the heart.                           |
| `/channels/{id}/comment-settings`    | GET    | Creator | Current policy.                             |
| `/channels/{id}/comment-settings`    | PUT    | Creator | Set policy, held-for-review, blocked words. |
| `/channels/{id}/moderation/comments` | GET    | Creator | The queue: held and reported.               |
| `/moderation/comments/{id}/approve`  | POST   | Creator | Publish a held comment.                     |
| `/moderation/comments/{id}/reject`   | POST   | Creator | Reject, and optionally block the author.    |

### Models

| Model           | Description                                                         |
| --------------- | ------------------------------------------------------------------- |
| Comment         | Text, author, video, parent, state, counters, timestamps.           |
| CommentRating   | A viewer's like or dislike on a comment.                            |
| CommentSettings | Per channel: policy, held-for-review, blocked words, blocked users. |
| ModerationItem  | A held or reported comment awaiting a decision.                     |
| Report          | A viewer's report, with a reason.                                   |

The `comments` schema is declared in `internal/comments/models/schema.sql`.

**The tree is two levels, not arbitrarily deep.** A comment is either top-level
or a reply to a top-level comment; a reply to a reply attaches to the same
parent and mentions its target. This is what YouTube does, and it is not a
simplification of the model so much as the thing that makes the read path
bounded: a thread is one indexed query for parents and one for their replies,
never a recursive walk of unknown depth. An arbitrarily deep tree would make
this module's cost per page unpredictable, which would in turn make it useless
as a comparison point.

Deletion is a state, not a row removal, because a deleted comment with visible
replies would orphan them.

### Ports provided

| Operation          | Used by         | Notes                               |
| ------------------ | --------------- | ----------------------------------- |
| `GetCommentCounts` | `video`, `feed` | Batched; counts for a set of videos |

### Ports consumed

| Provider     | Operations                 | Why                                                          |
| ------------ | -------------------------- | ------------------------------------------------------------ |
| `users`      | `GetChannels`              | Author names and avatars on a thread                         |
| `video`      | `GetVideos`, `IsVisibleTo` | Reject comments on invisible videos; find the owning channel |
| `engagement` | `GetViewerState`           | Show the caller their own comment ratings                    |

`GetChannels` on a thread page is the module's dominant cost. A page of twenty
comments touches up to twenty distinct authors, which is one batched call in
both builds and one round trip in micro-services — a good, ordinary measurement
of hydration cost without any of playback's special constraints.

### Events published

| Subject                            | When                   | Consumers                    |
| ---------------------------------- | ---------------------- | ---------------------------- |
| `streamy.comments.comment.created` | A comment is published | `notifications`, `analytics` |
| `streamy.comments.comment.deleted` | A comment is removed   | `analytics`                  |
| `streamy.comments.comment.flagged` | Held or reported       | `notifications`              |

`comment.created` fires on publication, not on writing. A comment held for
review has not happened as far as the rest of the platform is concerned, and
notifying a creator of a comment nobody can see would be noise.

`comment.flagged` reaches `notifications` and stops there. Moderation volume is
platform behaviour rather than audience behaviour, so it belongs in
[telemetry](./telemetry.md) — where this module already reports it as
`streamy.comments.moderation.queue.depth` and `streamy.comments.reports` — and
not in the creator's studio. This is the same line [transcode](./transcode.md)
draws about encoding.

### Events consumed

| Subject                            | Effect                                       |
| ---------------------------------- | -------------------------------------------- |
| `streamy.video.deleted`            | Delete the video's comments                  |
| `streamy.video.visibility.changed` | Hide comments on a video that became private |
| `streamy.users.profile.deleted`    | Remove the author's comments and ratings     |

### Moderation

A comment is `published`, `held`, `rejected` or `deleted`. It arrives `held` if
the channel's policy holds everything, if it matches a blocked word, or if its
author is blocked; otherwise it arrives `published`.

The checks are local: blocked words and blocked users are rows in this module's
schema, replicated from creator settings rather than fetched per comment. A
moderation decision that required a cross-module call would put another module
on the write path of every comment on the platform, and would make the policy's
enforcement depend on that module being available.

## Telemetry

| Metric                                    | Purpose                                    |
| ----------------------------------------- | ------------------------------------------ |
| `streamy.comments.created`                | Rate, by outcome — published or held       |
| `streamy.comments.thread.duration`        | Cost of rendering a thread page            |
| `streamy.comments.thread.hydration.calls` | Port calls per page — should be a constant |
| `streamy.comments.moderation.queue.depth` | Backlog awaiting a creator                 |
| `streamy.comments.moderation.latency`     | Held to decided                            |
| `streamy.comments.reports`                | Rate, by reason                            |

`streamy.comments.thread.hydration.calls` should be a small constant regardless
of page size. If it tracks the number of comments, hydration has regressed to
per-item calls, and the micro-services results for this module will be
meaningless.

Analytics events: comment creation and deletion feed the creator's engagement
figures in [analytics](./analytics.md).
