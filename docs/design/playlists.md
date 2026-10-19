---
Status: Draft
Version: 1.0.0
Owner: Franco Grobler
Last Updated: 2026-09-07
---

# Playlists

## Introduction

### Purpose

The playlists module owns ordered collections of videos: the ones a user builds
deliberately, and the ones the platform maintains on their behalf — Watch Later
and Liked Videos.

### Scope

In scope: playlists, their items and ordering, visibility, and the system
playlists.

Out of scope: the ratings that populate Liked Videos, which are `engagement`'s;
watch history, which is a log rather than a collection and is also
`engagement`'s; and the videos themselves.

Modelling Liked Videos as a playlist rather than as a view over `engagement`'s
ratings is a deliberate duplication. The alternative is that every request for a
list of videos has two possible shapes depending on which list it is, and that
reordering, visibility and pagination need implementing twice. Instead this
module keeps a projection, maintained from `engagement`'s events, and every list
in the product is the same thing.

## Architectural Representation

A small module with an ordinary read and write path, notable mainly for the
projection it maintains from another module's events, and for being the clearest
case in the platform of eventual consistency the user can actually perceive.

## Use-Case View

### Architecturally-Significant Use Cases

| Use case            | Description                                             |
| ------------------- | ------------------------------------------------------- |
| Build a playlist    | A user collects videos and orders them                  |
| Reorder             | An item moves without rewriting the whole list          |
| Watch Later         | A one-tap save into a system list                       |
| Liked Videos        | A list maintained from another module's events          |
| Hide removed videos | Deleted or now-private videos disappear from every list |

The Liked Videos projection is the significant one: a user likes a video and
immediately opens the list, which is exactly the window in which an event-driven
projection has not caught up.

## Logical View

### API

| Endpoint                          | Method | Auth     | Description                                         |
| --------------------------------- | ------ | -------- | --------------------------------------------------- |
| `/playlists`                      | GET    | Optional | The caller's playlists, or a channel's public ones. |
| `/playlists`                      | POST   | Required | Create a playlist.                                  |
| `/playlists/{id}`                 | GET    | Optional | A playlist and its first page of items.             |
| `/playlists/{id}`                 | PATCH  | Owner    | Title, description, visibility.                     |
| `/playlists/{id}`                 | DELETE | Owner    | Delete a playlist.                                  |
| `/playlists/{id}/items`           | GET    | Optional | Items, paginated, in order.                         |
| `/playlists/{id}/items`           | POST   | Owner    | Append a video.                                     |
| `/playlists/{id}/items/{itemId}`  | PATCH  | Owner    | Move an item to a position.                         |
| `/playlists/{id}/items/{itemId}`  | DELETE | Owner    | Remove an item.                                     |
| `/users/me/watch-later`           | GET    | Required | The Watch Later system playlist.                    |
| `/users/me/watch-later/{videoId}` | PUT    | Required | Save a video for later.                             |
| `/users/me/watch-later/{videoId}` | DELETE | Required | Remove it.                                          |
| `/users/me/liked`                 | GET    | Required | The Liked Videos system playlist.                   |

System playlists are reachable both through their own paths and through
`/playlists/{id}`, because they are ordinary rows with a `kind` column. The
dedicated paths exist so a client does not have to discover an identifier before
it can save something.

There is no `PUT /users/me/liked/{videoId}`. Liking a video is a write to
`engagement`, and offering a second way to do it here would create two sources
of truth for the same fact.

### Models

| Model        | Description                                              |
| ------------ | -------------------------------------------------------- |
| Playlist     | Title, description, owner, visibility, kind, item count. |
| PlaylistItem | A video's membership and position in a playlist.         |

The `playlist` schema is declared in `internal/playlists/models/schema.sql`.

Position is a sparse rational ordering rather than a dense integer sequence.
Moving an item is then a single row update that assigns a value between its new
neighbours, instead of renumbering everything after it. On a list of a few
thousand videos, the dense scheme turns one move into thousands of writes, and
in micro-services those writes are the same thousands — this is a case where the
right data structure removes an architectural difference rather than exposing
one. A rebalance runs when the gaps become too small to subdivide.

### Ports provided

| Operation      | Used by          | Notes                       |
| -------------- | ---------------- | --------------------------- |
| `GetPlaylists` | `feed`, `search` | Batched; playlist summaries |

### Ports consumed

| Provider | Operations                 | Why                                           |
| -------- | -------------------------- | --------------------------------------------- |
| `video`  | `GetVideos`, `IsVisibleTo` | Hydrate items and filter out unwatchable ones |
| `users`  | `GetChannels`              | Attribute a public playlist to a channel      |

### Events published

| Subject                              | When                                | Consumers |
| ------------------------------------ | ----------------------------------- | --------- |
| `streamy.playlists.playlist.changed` | Created, retitled, visibility moved | `search`  |

Item additions and removals are not published. They happen constantly, nothing
downstream reacts to them, and publishing them would add volume to the bus for
no consumer.

### Events consumed

| Subject                             | Effect                                  |
| ----------------------------------- | --------------------------------------- |
| `streamy.engagement.rating.changed` | Add to or remove from Liked Videos      |
| `streamy.video.deleted`             | Remove the video from every playlist    |
| `streamy.video.visibility.changed`  | Mark items unavailable, or restore them |
| `streamy.users.profile.deleted`     | Delete the user's playlists             |

### The Liked Videos window

A user likes a video and opens Liked Videos. Between the two, the rating has
been written in `engagement` and the projection here may not yet reflect it.

In the monolith the in-memory bus closes that window in a few milliseconds. In
micro-services it is JetStream delivery plus a database write, and it is the
most likely place in the whole platform for a user to notice eventual
consistency at all. The gap is measured, not hidden:
`streamy.playlists.projection.lag` reports it directly, and the comparison of
that one number across the two builds is a more concrete statement about
eventual consistency than any amount of argument about it.

Unavailable items are retained and marked, not deleted. A private video that
becomes public again returns to its position, and a user who finds an item
silently missing has no way to tell whether they removed it themselves.

## Telemetry

| Metric                                   | Purpose                                          |
| ---------------------------------------- | ------------------------------------------------ |
| `streamy.playlists.items.added`          | Rate, by playlist kind                           |
| `streamy.playlists.reorder.duration`     | Cost of a move — should not scale with list size |
| `streamy.playlists.rebalances`           | How often the sparse ordering runs out of room   |
| `streamy.playlists.projection.lag`       | Rating written to Liked Videos updated           |
| `streamy.playlists.page.hydration.calls` | Port calls per page — should be a constant       |

Analytics events: none. Playlists do appear in a creator's traffic-source
figures, but that attribution comes from the surface a view started on, which
[playback](./playback.md) reports and [analytics](./analytics.md) rolls up. A
playlist being created or retitled says nothing about where a view came from,
and `analytics` holds no playlist-shaped model for it to land in.
