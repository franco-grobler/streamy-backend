---
Status: Draft
Version: 1.0.0
Owner: Franco Grobler
Last Updated: 2026-10-28
---

# Video

## Introduction

### Purpose

The video module owns the record of a video: what it is called, who made it, who
may see it, and where its source file went. It is the entry point of the whole
creator pipeline — a video exists here before a byte has been uploaded, and
everything downstream reacts to what happens to it.

It also owns upload, because an upload session and the draft it produces are the
same thing at different moments, and splitting them would mean two modules
holding half a video each.

### Scope

In scope: video metadata, resumable upload sessions, visibility and scheduling,
captions, creator-supplied thumbnails, and categories.

Out of scope: encoding, which is `transcode`'s; delivery, which is `playback`'s;
and every counter shown on a video page — views, likes, comments — which belong
to the modules that own the underlying interactions. This module knows nothing
about how popular a video is.

## Architectural Representation

The busiest publisher in the system. It consumes ports from `users` and
`transcode`, and publishes the events that drive `search`, `feed`,
`notifications`, `playback` and `analytics`. Almost every read path in the
platform eventually calls its `GetVideos` port to hydrate a listing.

## Use-Case View

### Architecturally-Significant Use Cases

| Use case               | Description                                                              |
| ---------------------- | ------------------------------------------------------------------------ |
| Upload a video         | A creator uploads a large file in resumable parts and it becomes a draft |
| Publish a video        | A draft becomes visible, and the rest of the platform learns about it    |
| Schedule a publication | A video becomes visible at a future time with no request to trigger it   |
| Change visibility      | A published video is hidden, and every module that cached it reacts      |
| Hydrate a listing      | Another module turns a set of video identifiers into display data        |
| Delete a video         | The record and every derived artefact are removed across the platform    |

Upload is significant because it is the one flow where the application must
avoid touching the payload; publication because it is the widest fan-out in the
system; visibility because it is the case where stale data in another module is
a privacy failure rather than a cosmetic one.

## Logical View

### API

#### Videos

| Endpoint                  | Method | Auth     | Description                                           |
| ------------------------- | ------ | -------- | ----------------------------------------------------- |
| `/videos`                 | POST   | Required | Create a draft and open an upload session.            |
| `/videos`                 | GET    | Optional | List videos, filtered by channel, status or category. |
| `/videos/{id}`            | GET    | Optional | A single video, subject to visibility.                |
| `/videos/{id}`            | PATCH  | Owner    | Update title, description, tags, category.            |
| `/videos/{id}`            | DELETE | Owner    | Delete the video and everything derived from it.      |
| `/videos/{id}/publish`    | POST   | Owner    | Publish now, or schedule for a future time.           |
| `/videos/{id}/visibility` | PUT    | Owner    | Set public, unlisted or private.                      |
| `/videos/{id}/transcode`  | GET    | Owner    | Processing status, proxied from `transcode`.          |
| `/categories`             | GET    | None     | The category list.                                    |

#### Uploads

| Endpoint                 | Method | Auth     | Description                                              |
| ------------------------ | ------ | -------- | -------------------------------------------------------- |
| `/uploads`               | POST   | Required | Begin a resumable session; returns pre-signed part URLs. |
| `/uploads/{id}`          | GET    | Owner    | Session state and which parts have landed.               |
| `/uploads/{id}/parts`    | POST   | Owner    | Request more pre-signed part URLs.                       |
| `/uploads/{id}/complete` | POST   | Owner    | Finalise the object and hand off to encoding.            |
| `/uploads/{id}`          | DELETE | Owner    | Abandon the session and abort the multipart upload.      |

Bytes never pass through this module. `POST /uploads` returns pre-signed URLs
and the client sends parts straight to object storage, as described in
[storage](./storage.md). Proxying them would make every upload experiment a
measurement of Go's I/O rather than of the architecture, and would put the same
constant cost into both builds.

#### Thumbnails and captions

| Endpoint                          | Method | Auth     | Description                                       |
| --------------------------------- | ------ | -------- | ------------------------------------------------- |
| `/videos/{id}/thumbnails`         | GET    | Optional | Generated and uploaded thumbnails.                |
| `/videos/{id}/thumbnails/uploads` | POST   | Owner    | A pre-signed URL to upload a custom thumbnail to. |
| `/videos/{id}/thumbnail`          | PUT    | Owner    | Select a thumbnail, such as an uploaded one.      |
| `/videos/{id}/thumbnail`          | DELETE | Owner    | Revert to a generated thumbnail.                  |
| `/videos/{id}/captions`           | GET    | Optional | Available caption tracks.                         |
| `/videos/{id}/captions/uploads`   | POST   | Owner    | A pre-signed URL to upload a caption track to.    |
| `/videos/{id}/captions`           | POST   | Owner    | Add a track for a language.                       |
| `/videos/{id}/captions/{lang}`    | PUT    | Owner    | Replace a track.                                  |
| `/videos/{id}/captions/{lang}`    | DELETE | Owner    | Remove a track.                                   |

Thumbnails and caption tracks are uploaded the way sources are: straight to
object storage, through a URL this module pre-signs. The two `uploads`
endpoints take the content type and size the client will send and return the
key, a `PUT` URL with the content type signed into it, the headers to send,
and when it expires (`media.uploadTTL`, 15 minutes). The client then passes
the key to the endpoint that records it.

| File      | Key                                               | Type         | Largest |
| --------- | ------------------------------------------------- | ------------ | ------- |
| Thumbnail | `images/videos/{id}/thumbnails/custom-<uuid>.jpg` | `image/jpeg` | 2 MiB   |
| Caption   | `captions/{id}/{lang}.vtt`                        | `text/vtt`   | 1 MiB   |

A thumbnail upload gets a fresh UUIDv7 key each time, so it never overwrites
another candidate; the `custom-` prefix is what marks it as uploaded rather
than generated. A caption's key is derived from the language, so uploading a
track replaces its file in place, and `PUT /videos/{id}/captions/{lang}`
confirms the replacement. A pre-signed `PUT` cannot enforce a size, so the
declared one is advisory: the confirming endpoint checks the stored object and
rejects with `422` one of the wrong type or over the limit, deleting it.
Generated thumbnails are `transcode`'s and are not checked. A deleted video's
row is gone, so both `uploads` endpoints answer it, like every other owner
endpoint, with `404`.

### Models

| Model         | Description                                                            |
| ------------- | ---------------------------------------------------------------------- |
| Video         | Title, description, channel, duration, status, visibility, timestamps. |
| UploadSession | Multipart identifier, part manifest, expiry, resulting object key.     |
| Caption       | A track: language, whether it is automatic, object key.                |
| Thumbnail     | A candidate image: generated or uploaded, which is selected.           |
| Tag           | A free-text tag on a video.                                            |
| Category      | The fixed category list.                                               |

The `video` schema is declared in `internal/video/models/schema.sql`. Channel
identifiers are bare UUIDs with no foreign key: `users` owns that table, and in
micro-services mode it is in a different database.

A video's lifecycle is a state column, and the transitions are the module's core
invariant:

```
draft → uploading → uploaded → processing → ready → published
                        ↓           ↓
                     failed      failed
                                              published → deleted
```

`ready` and `published` are separate states, and the separation is what makes
scheduling possible: a video can be fully encoded and still invisible.
Collapsing them would mean either publishing on encode or re-running the encode
at publication.

### Ports provided

| Operation     | Used by                                                                          |
| ------------- | -------------------------------------------------------------------------------- |
| `GetVideos`   | `playback`, `playlists`, `feed`, `search`, `engagement`, `comments`, `analytics` |
| `IsVisibleTo` | `playback`, `playlists`, `feed`                                                  |

`GetVideos` is batched for the same reason `users.GetChannels` is, and the same
histogram guards it.

`IsVisibleTo` is separate from `GetVideos` deliberately. Visibility is an
authorisation question asked on the playback path, where the caller wants a yes
or no and not a payload, and where the answer must never be served from a cache
another module keeps.

### Ports consumed

| Provider    | Operations          | Why                                         |
| ----------- | ------------------- | ------------------------------------------- |
| `users`     | `GetChannelForUser` | Attribute an upload to the caller's channel |
| `transcode` | `GetJobStatus`      | Serve `/videos/{id}/transcode`              |

### Events published

| Subject                            | When                                 | Notable consumer          |
| ---------------------------------- | ------------------------------------ | ------------------------- |
| `streamy.video.upload.completed`   | The source object is finalised       | `transcode` starts a job  |
| `streamy.video.published`          | A video becomes visible              | `notifications` fans out  |
| `streamy.video.updated`            | Indexed metadata changes             | `search` reindexes        |
| `streamy.video.visibility.changed` | Visibility moves in either direction | Everything that cached it |
| `streamy.video.deleted`            | A video is removed                   | Every module holding rows |

`visibility.changed` is published even when a video is being hidden — especially
then. A video made private that stays in a feed or a search index is a privacy
failure, and it is precisely the case where the monolith's shared database and
the micro-services build's eventual consistency behave differently. The window
between publishing that event and the last consumer acting on it is a number
worth reporting.

### Events consumed

| Subject                            | Effect                                                       |
| ---------------------------------- | ------------------------------------------------------------ |
| `streamy.transcode.job.started`    | `uploaded` → `processing`                                    |
| `streamy.transcode.job.progressed` | Update the progress the creator sees                         |
| `streamy.transcode.job.completed`  | `processing` → `ready`, and publish if scheduled or awaiting |
| `streamy.transcode.job.failed`     | `processing` → `failed`, with a reason                       |
| `streamy.users.profile.deleted`    | Delete the channel's videos                                  |

### Scheduling

A scheduled publication has no request to trigger it. A sweep in this module
publishes videos whose scheduled time has passed and whose state is `ready`,
running on every instance and taking a row lock so that only one acts.

The lock matters more in micro-services, where several replicas of the video
service run the same sweep concurrently. The monolith has one. Using the same
mechanism in both keeps the code identical, and the lock contention is itself
something the experiment records.

## Telemetry

| Metric                               | Purpose                                    |
| ------------------------------------ | ------------------------------------------ |
| `streamy.upload.duration`            | Session start to complete                  |
| `streamy.upload.bytes`               | Source size distribution                   |
| `streamy.upload.parts`               | Parts per session                          |
| `streamy.upload.abandoned`           | Sessions swept without completing          |
| `streamy.video.state.transitions`    | By from-state and to-state                 |
| `streamy.video.publish.fanout.lag`   | Publication to last consumer acknowledging |
| `streamy.video.hydration.batch_size` | Distribution of `GetVideos` batch sizes    |

`streamy.video.publish.fanout.lag` is the module's headline architectural
metric: the time from a creator pressing publish to the video being searchable,
in a feed, and notified. In the monolith it is bounded by an in-memory bus; in
micro-services by JetStream and four independent consumers. Same measurement,
two answers.

Analytics events: `video.published` and `video.deleted` feed the creator's
catalogue figures in `analytics`.
