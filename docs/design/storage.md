---
Status: Draft
Version: 1.0.0
Owner: Franco Grobler
Last Updated: 2026-10-28
---

# Object Storage

<!--toc:start-->

- [Object Storage](#object-storage)
  - [Introduction](#introduction)
  - [Why not `pkg/fs`](#why-not-pkgfs)
  - [The `pkg/blob` interface](#the-pkgblob-interface)
  - [Implementations](#implementations)
  - [Buckets and layout](#buckets-and-layout)
  - [Access](#access)
  - [Lifecycle](#lifecycle)
  - [Consistency with the database](#consistency-with-the-database)
  - [Telemetry](#telemetry)
  <!--toc:end-->

## Introduction

### Purpose

Three modules move bytes that do not belong in PostgreSQL: `video` receives
uploads, `transcode` writes renditions, and `playback` serves them. This
document defines the one abstraction all three use, so that none of them knows
whether it is talking to a local directory or an object store.

### Scope

In scope: the storage interface, its implementations, the object layout, how
access is granted, and lifecycle rules.

Out of scope: the CDN in front of the store, which is a deployment concern and
identical in both architectures.

## Why not `pkg/fs`

`pkg/fs` exists and wraps `afero`, but it is a filesystem abstraction: `Exists`,
`ReadDir`, `Remove`, `WriteFile`. It was built for the key replacer reading
signing keys off disk, and it is right for that.

It is the wrong shape for media. Video needs multipart uploads of objects too
large to hold in memory, pre-signed URLs so that bytes never transit the
application, ranged reads for segment delivery, and per-object metadata. Those
are not filesystem operations, and bolting them onto `afero.Fs` would produce an
interface where most methods are unimplementable on one backend or the other.

`pkg/fs` therefore stays as it is, for configuration and key material.
`pkg/blob` is new, and is for content.

## The `pkg/blob` interface

```go
type Store interface {
    Put(ctx context.Context, key string, r io.Reader, opts PutOptions) (Object, error)
    Get(ctx context.Context, key string) (io.ReadCloser, Object, error)
    GetRange(ctx context.Context, key string, offset, length int64) (io.ReadCloser, error)
    Stat(ctx context.Context, key string) (Object, error)
    Delete(ctx context.Context, key string) error
    List(ctx context.Context, prefix string) iter.Seq2[Object, error]

    // Presign issues a URL a client may use directly, so that bytes do not
    // pass through the application.
    Presign(ctx context.Context, key string, op Operation, ttl time.Duration) (string, error)
    // PresignPut issues a single-object PUT URL with contentType signed into it.
    PresignPut(ctx context.Context, key, contentType string, ttl time.Duration) (string, error)

    // Multipart backs resumable upload. The identifier is persisted by the
    // caller so a session survives a restart of the process that began it.
    CreateMultipart(ctx context.Context, key string, opts PutOptions) (UploadID, error)
    PutPart(ctx context.Context, key string, id UploadID, part int, r io.Reader) (Part, error)
    CompleteMultipart(ctx context.Context, key string, id UploadID, parts []Part) (Object, error)
    AbortMultipart(ctx context.Context, key string, id UploadID) error
}
```

`Presign` is the operation that shapes everything else. Without it, every
uploaded byte and every served segment passes through a Go process, and the
measurement becomes a measurement of Go's I/O rather than of the architecture.
With it, the application handles metadata and the store handles content — which
is also how the real system would be built.

## Implementations

| Implementation | Used by                            | Presign                                      |
| -------------- | ---------------------------------- | -------------------------------------------- |
| `blob/s3`      | Compose and deployment             | Native, via the S3 SDK                       |
| `blob/local`   | Unit tests and single-machine runs | Signed URLs served by a small static handler |

`blob/local` writes under a directory and implements multipart by staging parts
as separate files and concatenating on complete. It exists so that tests do not
need a container, and so that the whole platform can be run without an S3 store. It is
not intended to be fast, and the load experiments do not use it.

The store is selected by configuration, following the existing convention:
`STREAMY_<MODULE>_STORAGE_BACKEND=s3|local`.

## Buckets and layout

Four logical buckets. In micro-services mode each is a real bucket with
credentials scoped per module; in the monolith they are prefixes, because there
is only one process and the separation buys nothing. One prefix does need its
own bucket: `images` is public, and Garage, the store the deployment runs, can
make a whole bucket public but not part of one. So the monolith keeps two real
buckets, a private one for `source`, `renditions` and `captions`, and a public
one for `images`, served unsigned by Garage's website endpoint. `blob/s3`
chooses the bucket from the key, so callers still see one store.

| Bucket       | Written by           | Read by                     | Contents                               |
| ------------ | -------------------- | --------------------------- | -------------------------------------- |
| `source`     | `video`              | `transcode`                 | The original uploaded file             |
| `renditions` | `transcode`          | `playback`                  | Encoded variants, segments, manifests  |
| `images`     | `video`, `transcode` | `video`, `playback`, `feed` | Thumbnails, sprite sheets, channel art |
| `captions`   | `video`              | `playback`                  | Subtitle tracks                        |

Keys are derived from identifiers already held in the database, never from
user-supplied names:

```
source/{videoID}/original
renditions/{videoID}/{profile}/manifest.m3u8
renditions/{videoID}/{profile}/{segment}.ts
renditions/{videoID}/master.m3u8
images/videos/{videoID}/thumbnails/{n}.jpg
images/videos/{videoID}/storyboard.jpg
images/channels/{channelID}/{avatar|banner}.jpg
captions/{videoID}/{lang}.vtt
```

Because `videoID` is a UUIDv7, keys sort by creation time, which makes prefix
listing and lifecycle rules over a time range straightforward.

No module writes under another module's prefix. `transcode` writing into
`images/videos/` is the one exception, and it is why `images` is listed with two
writers — generated thumbnails come from the encoder, uploaded ones from the
creator. They are distinguished by filename, not by prefix, so `video` can
present both as one set.

## Access

Clients never receive long-lived credentials, and never a URL they can guess.

- **Upload**: `video` creates the multipart session and pre-signs each part URL
  for the duration of the upload session. The client `PUT`s parts directly to
  the store.
- **Small uploads**: custom thumbnails and caption tracks (`video`) and channel
  avatars and banners (`users`) are one object each, uploaded with a single
  `PUT` to a URL from `PresignPut`, valid for a short, configurable time (15
  minutes by default). The owning module derives the key and returns it with
  the URL; the client confirms the upload by passing the key back, and the
  module only ever accepts the key it derived.
- **Playback**: `playback` pre-signs the manifest and segment URLs, with a TTL
  slightly longer than a segment's duration, and embeds them in the manifest it
  returns. A URL that leaks expires before it is worth much.
- **Images**: public, cacheable, and served without signing. Thumbnails appear
  in feeds and search results, and signing them would defeat caching for no
  benefit.

A pre-signed `PUT` can constrain only what is signed into it. `PresignPut`
signs the `Content-Type`: S3 lists it among the signed headers, and
`blob/local` signs it into its HMAC and refuses a request whose header
differs, so an upload URL for an image cannot store a page of HTML. The size
cannot be signed into a plain `PUT` in either. It is therefore advisory when
the URL is requested, and enforced when the upload is confirmed: the confirming
endpoint `Stat`s the object and rejects one over the limit, or of the wrong
type, deleting it. Until it is confirmed an oversized object is an orphan,
which the consistency rules below already allow for.

## Lifecycle

| Prefix                      | Rule                                                                         |
| --------------------------- | ---------------------------------------------------------------------------- |
| `source`                    | Retained while the video exists; a candidate for cold storage after encoding |
| `renditions`                | Deleted when the video is deleted, or when a rendition is superseded         |
| `images`                    | Deleted with the video or channel                                            |
| `captions`                  | Deleted with the video                                                       |
| Abandoned multipart uploads | Aborted after 24 hours, by a scheduled sweep in `video`                      |

The abandoned-upload sweep is not optional. A resumable upload that is never
completed holds its parts indefinitely, and an upload endpoint is exactly the
thing a load test abandons thousands of times.

## Consistency with the database

Object storage is not transactional with PostgreSQL, so the two can disagree.
The rule is that the **database is authoritative and the store may hold
orphans**, never the reverse:

- An object is written before the row that references it is committed.
- A row is deleted before the objects it references are deleted.
- A reaper sweeps objects with no referencing row, on a delay long enough that
  it cannot race an in-flight write.

The opposite ordering — commit the row, then write the object — produces a video
that exists and cannot be played, which is visible to users. An orphaned object
costs storage and nothing else.

## Telemetry

Every `Store` method is instrumented as a client span following the
OpenTelemetry semantic conventions, with metrics for operation duration, bytes
transferred, and error rate by operation. Multipart uploads additionally record
part count and total session duration.

This matters beyond ordinary observability: storage latency is shared by both
architectures and must be subtracted out when the two are compared, or a slow
object store will look like an architectural difference. See
[telemetry](./telemetry.md).
