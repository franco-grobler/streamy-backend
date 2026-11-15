---
Status: Draft
Version: 2.0.0
Owner: Franco Grobler
Last Updated: 2026-09-07
---

# System Design

<!--toc:start-->

- [System Design](#system-design)
  - [Purpose](#purpose)
  - [Build modes](#build-modes)
  - [Modules](#modules)
    - [Module catalogue](#module-catalogue)
    - [Ownership rules](#ownership-rules)
  - [Cross-cutting design](#cross-cutting-design)
  - [Inter-module communication](#inter-module-communication)
  - [The edge](#the-edge)
  - [Scope](#scope)
  - [Conventions a new module inherits](#conventions-a-new-module-inherits)
  <!--toc:end-->

## Purpose

Streamy is a video platform built twice from one body of code: once as a modular
monolith, once as a set of independently deployed services. The point of the
exercise is to measure what the architecture costs, so the comparison is only
meaningful if the two builds run the _same_ module code. Everything below exists
to keep that true.

That gives the design one hard constraint, from which most of the rest follows:

> A module may not reach into another module's package or database schema. Every
> cross-module interaction goes through an interface whose implementation is
> chosen when the binary is wired, not by the module itself.

## Build modes

| Mode           | Entrypoint     | Inter-module calls | Events         | Databases         |
| -------------- | -------------- | ------------------ | -------------- | ----------------- |
| Monolith       | `cmd/monolith` | In-process         | In-memory bus  | One, many schemas |
| Micro-services | `cmd/<module>` | gRPC               | NATS JetStream | One per module    |

The module is unaware of which it is in. `cmd/monolith` constructs local
adapters and hands them to every module; `cmd/<module>` constructs gRPC clients
and a NATS bus and hands those to one. See
[inter-module communication](./inter-module-communication.md).

## Modules

### Module catalogue

Thirteen modules. Each owns exactly one database schema, one `cmd/` entrypoint,
one `internal/<module>` tree and one `migrations/<module>` directory, following
the layout `auth` already establishes.

| #   | Module                                  | Schema           | Owns                                                               |
| --- | --------------------------------------- | ---------------- | ------------------------------------------------------------------ |
| 1   | [auth](./auth.md)                       | `auth`           | Credentials, token pairs, the published key set                    |
| 2   | [users](./users.md)                     | `users`          | Profiles, channels, handles, branding, viewer preferences          |
| 3   | [video](./video.md)                     | `video`          | Video metadata, upload sessions, visibility, captions, categories  |
| 4   | [transcode](./transcode.md)             | `transcode`      | Encode jobs, the rendition ladder, packaging artefacts, thumbnails |
| 5   | [playback](./playback.md)               | `playback`       | Playback manifests, signed delivery, sessions, resume positions    |
| 6   | [engagement](./engagement.md)           | `engagement`     | Ratings, subscriptions, watch history, aggregate counters          |
| 7   | [comments](./comments.md)               | `comments`       | Comment threads, replies, comment ratings, the moderation queue    |
| 8   | [playlists](./playlists.md)             | `playlist`       | User playlists, playlist items, the system playlists               |
| 9   | [search](./search.md)                   | `search`         | Search documents, index state, suggestions                         |
| 10  | [feed](./feed.md)                       | `feed`           | Home, subscription and trending feeds, related videos              |
| 11  | [notifications](./notifications.md)     | `notification`   | Bell subscriptions, the inbox, delivery preferences, devices       |
| 12  | [analytics](./analytics.md)             | `analytics`      | Raw analytics events, rollups, creator reporting                   |
| 13  | [recommendations](./recommendations.md) | `recommendation` | Viewer signals, item features, ranking, trending, suppressions     |

All thirteen are implemented, and run in both builds: every module in one
process (`cmd/monolith`), or each in its own (`cmd/<module>`, see
[the micro-services build](./microservices.md)).

### Ownership rules

A module owns its schema outright. No other module reads or writes its tables,
in either build mode, and no module may assume the two schemas share a database:
in micro-services mode they do not.

Foreign keys are therefore only legal _within_ one module's schema. A reference
across a boundary is a bare UUID with no constraint behind it, reconciled by
events rather than by the database.

The monolith is allowed to do better, and does. `cmd/monolith/schema.sql` adds
constraints that only exist when every schema shares one database: currently a
foreign key from `auth.users` to the profile table. This is the **monolith
overlay**: integrity the monolith can afford and the micro-services build
cannot. It is deliberately confined to that one file so the difference stays
visible and measurable, rather than leaking into the module schemas.

> The overlay file presently references a `user` schema. `user` is a reserved
> word in PostgreSQL and `create schema user` does not parse unquoted, which is
> why the catalogue above names the module and its schema `users`. The overlay
> needs updating when that module lands.

## Cross-cutting design

| Document                                                      | Concern                                                       |
| ------------------------------------------------------------- | ------------------------------------------------------------- |
| [Inter-module communication](./inter-module-communication.md) | Ports, adapters, the event catalogue, trace propagation       |
| [Storage](./storage.md)                                       | Object storage for source media, renditions, images, captions |
| [Telemetry](./telemetry.md)                                   | OpenTelemetry conventions and the measurement plan            |
| [The micro-services build](./microservices.md)                | Entrypoints, adapters, the gateway and deployment of services |

## Inter-module communication

### Monolithic architecture

In-process calls. The shared call stack and heap are used directly, and the
in-memory bus delivers events to subscribers in the same process. Foreign keys
in the monolith overlay give referential integrity that the other build has to
achieve by other means.

### Micro-services

Request/response over **gRPC**, domain events over **NATS JetStream** with
protobuf payloads. Both are reached through the same Go interfaces the monolith
satisfies in-process, so the module's own code does not change between builds.

The full contract (where interfaces live, how adapters are selected, when an
interaction is a call and when it is an event, and the subject catalogue) is in
[inter-module communication](./inter-module-communication.md).

## The edge

In the monolith a single `http.ServeMux` mounts every module's generated
handler, and one process terminates every request. In micro-services a gateway
routes each request to the owning service. Routes are globally unique across
modules (the monolith's mux would refuse two modules registering one pattern),
which is why the endpoint tables in the module documents can be read as one API
surface. Path _prefixes_ are not: `/users/*`, `/channels/*` and `/videos/*` are
each split across several modules, so the gateway routes on the same patterns
the monolith's mux holds rather than on prefixes. See
[the gateway](./microservices.md#the-gateway).

Authentication is identical in both: a caller presents a token, and the module
verifies it offline against the key set published by `auth`. No module calls
`auth` on the request path. This is the one interaction that is deliberately
_not_ an inter-module call, and it is what keeps `auth` off the critical path in
both architectures.

## Scope

In scope: everything a viewer does, and everything a creator needs to publish
and understand their videos: upload, transcode, playback, engagement, comments,
playlists, search, feeds, notifications, and creator analytics.

Out of scope, and not designed for: live streaming, monetisation, memberships,
advertising, Shorts, and community posts. These are excluded because they add
architecture without adding contrast: the monolith-versus-services question is
already answered by the modules above, and each of these would add an ingest or
billing path that has to be built twice for no extra measurement.

## Conventions a new module inherits

Every module follows the shape `auth` established, so that adding one is
mechanical:

| Path                            | Holds                                                        |
| ------------------------------- | ------------------------------------------------------------ |
| `cmd/<module>/main.go`          | The standalone service entrypoint                            |
| `cmd/<module>/api.yaml`         | The OpenAPI root, referencing the module's path documents    |
| `cmd/<module>/migrator/main.go` | Applies the module's embedded migrations                     |
| `internal/<module>/config.go`   | Config struct loaded through `pkg/config`                    |
| `internal/<module>/api/`        | Generated server, handlers, and the OpenAPI fragments        |
| `internal/<module>/models/`     | Domain types, the module's internal interfaces, `schema.sql` |
| `internal/<module>/services/`   | Implementations of those interfaces                          |
| `migrations/<module>/`          | Embedded SQL migrations                                      |
| `pkg/contracts/<module>/`       | The interface other modules call, and its event payloads     |
| `config/<module>.yaml`          | Defaults, overridden by `STREAMY_<MODULE>_*`                 |

Requests are validated against the OpenAPI specification before reaching a
handler, so handlers may assume required fields are present and within their
documented bounds. Errors are rendered through the shared `Error` schema.

[Implementing a module](./module-implementation.md) gives the details: the
`platform.Module` shape, the outbox, ports, and how modules are tested.

Two repository-level lists need extending as modules land: the `--scopes`
argument in `.pre-commit-config.yaml`, and `STREAMY_DATABASES` in
`docker-compose.yaml`.
