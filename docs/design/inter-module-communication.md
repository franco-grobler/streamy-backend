---
Status: Draft
Version: 1.0.0
Owner: Franco Grobler
Last Updated: 2026-09-07
---

# Inter-module Communication

<!--toc:start-->

- [Inter-module Communication](#inter-module-communication)
  - [Introduction](#introduction)
  - [Where a contract lives](#where-a-contract-lives)
  - [Adapters](#adapters)
  - [Choosing between a call and an event](#choosing-between-a-call-and-an-event)
  - [Ports](#ports)
  - [Events](#events)
  - [Delivery guarantees](#delivery-guarantees)
  - [Trace propagation](#trace-propagation)
  - [Failure and recovery](#failure-and-recovery)
  - [Versioning](#versioning)
  <!--toc:end-->

## Introduction

### Purpose

This document defines the only sanctioned way one module may reach another. It
exists because the thesis compares two builds of the same modules, and that
comparison is only valid if the module code is identical in both. Anything a
module knows about how it is deployed is a confound.

### Scope

In scope: where cross-module interfaces live, the three adapters that implement
them, the rule for choosing a call over an event, the port and event catalogues,
delivery guarantees, trace propagation, and failure handling.

Out of scope: the shape of any individual module's own API, which is in that
module's document.

## Where a contract lives

Each module's cross-module surface lives in `pkg/contracts/<module>/`: the
interface, its request and response types, and its event payloads. Consumers
import `pkg/contracts/...` and nothing else.

This is a deliberate departure from the convention `auth` uses internally, where
`models.UserService`, the interface the module's own handlers depend on, sits in
`internal/auth/models`. That interface stays where it is. The distinction is:

| Location                    | Interface for                                    |
| --------------------------- | ------------------------------------------------ |
| `internal/<module>/models/` | The module's own handlers, over its own data     |
| `pkg/contracts/<module>/`   | Other modules, over a narrower published surface |

The two are not the same interface and should not be made the same. The internal
one is shaped for the module's needs and changes freely; the published one is a
commitment to other modules and changes under the rules below.
`models.UserService` exposes `UpdatePassword` and `ComparePassword`; the
published `auth` contract must not.

Keeping the published contract in `pkg/` makes the boundary checkable rather
than aspirational: a `depguard` rule in `.golangci.yaml` can forbid any import
of `internal/<other>` from `internal/<module>`, and the compiler enforces the
rest. Without that rule the monolith build will happily link across a boundary
that the micro-services build cannot, and the drift will not be noticed until
the services are split.

## Adapters

Every contract has three implementations. The module never selects one.

| Adapter                               | Build mode     | Behaviour                                     |
| ------------------------------------- | -------------- | --------------------------------------------- |
| `internal/<module>/module` (`Port()`) | Monolith       | Direct call onto the module's real service    |
| `pkg/contracts/<module>/grpc.gen.go`  | Micro-services | Generated client and server for the interface |
| `pkg/bus` (`bus.NATS`)                | Micro-services | JetStream publish and subscribe for events    |

Selection happens at wiring time, and the binary is the selection.
`cmd/monolith/wire.go` constructs every module, wraps each port in its local
adapter, and passes the adapters to the modules that consume them.
`cmd/<module>/main.go` constructs gRPC clients for the ports it consumes, a gRPC
server for the port it provides, and a NATS connection for the bus. No
configuration key chooses a transport: a module cannot be given a local adapter
in a process that does not hold the module it would call, so there is nothing to
choose. See [the micro-services build](./microservices.md).

### The bus

`pkg/bus` declares the asynchronous half:

```go
type Publisher interface {
    Publish(ctx context.Context, subject string, payload proto.Message) error
}

type Subscriber interface {
    Subscribe(subject string, group string, handler Handler) error
}
```

Two implementations: in-memory for the monolith, NATS JetStream for
micro-services.

The in-memory implementation is **still asynchronous and still at-least-once**.
It would be simpler to make it a direct function call, and that would be a
mistake: a subscriber that is accidentally relied upon to have run before the
publisher's handler returns would work in one build and fail in the other, and
the bug would surface as an unexplained behavioural difference in the results
rather than as a defect. The in-memory bus delivers on a worker pool, redelivers
on handler error, and may deliver twice: the same contract the broker offers.

### The outbox

Publishing an event and committing the state change it describes must be atomic,
or a crash between the two loses the event. Each module therefore writes events
to an `<schema>.outbox` table inside the same transaction as the state change,
and a relay goroutine drains the table onto the bus.

This is uniform across both builds, which is the point: the monolith could get
away with a shared transaction across modules, and taking that shortcut would
make its consistency behaviour incomparable to the other build's.

## Choosing between a call and an event

One rule, applied per interaction, and recorded in the module documents:

- The caller needs an answer **now**, and cannot proceed without it → a port
  call.
- The caller is announcing that something **happened**, and does not care who
  reacts → an event.

Never both for the same interaction. A module that publishes an event and then
calls a port to confirm the reaction has reintroduced the coupling the event was
meant to remove.

Two consequences worth stating explicitly:

**Reads that hydrate a list are batched.** A feed page holding thirty videos
must not make thirty calls to fetch channel names. In the monolith that is a
cheap loop; across a network it is the single largest cost the architecture
imposes, and it would show up in the results as a property of micro-services
rather than of the code. Every hydration port therefore takes a slice and
returns a map, in both builds.

**Writes that another module must observe are events, not calls.** When a video
is published, `video` does not call search, feed and notifications. It publishes
one event and stops caring. This is what lets a module be deployed and scaled
without its downstream consumers.

## Ports

Synchronous interfaces, over gRPC in micro-services mode. Each is the narrowest
surface that satisfies its consumers.

| Provider          | Port operations                                                                          | Consumed by                                                                                    |
| ----------------- | ---------------------------------------------------------------------------------------- | ---------------------------------------------------------------------------------------------- |
| `auth`            | `CreateCredential`, `DeleteCredential`                                                   | `users`                                                                                        |
| `users`           | `GetChannels`, `GetChannelByHandle`, `GetChannelForUser`, `GetViewerPreferences`         | `video`, `comments`, `feed`, `search`, `notifications`, `analytics`, `playlists`, `engagement` |
| `video`           | `GetVideos`, `IsVisibleTo`                                                               | `playback`, `playlists`, `feed`, `search`, `engagement`, `comments`, `analytics`               |
| `transcode`       | `GetJobStatus`, `GetRenditions`                                                          | `video`, `playback`                                                                            |
| `engagement`      | `GetVideoStats`, `GetViewerState`, `GetSubscriberIDs`                                    | `feed`, `playback`, `comments`, `notifications`                                                |
| `comments`        | `GetCommentCounts`                                                                       | `feed`                                                                                         |
| `playlists`       | `GetPlaylists`                                                                           | `feed`, `search`                                                                               |
| `search`          | `Query`                                                                                  | none                                                                                           |
| `playback`        | none                                                                                     | none                                                                                           |
| `feed`            | none                                                                                     | none                                                                                           |
| `notifications`   | `GetUnreadCount`                                                                         | none                                                                                           |
| `analytics`       | `GetRealtimeViews`                                                                       | none                                                                                           |
| `recommendations` | `Recommend`, `RankSuggestions`, `GetViewerSignals`, `SetSuppression`, `ClearSuppression` | `feed`, `search`, `notifications`                                                              |

`auth` provides a port but consumes none, and is called only by `users`: during
registration, and to remove the credential of an account it has erased. It is
never called on the request path, where tokens are verified offline against the
published key set instead.

Account deletion shows why the rules above hold together. It asks for the
account's password, which only `auth` can check, since its contract must not
compare passwords; so the endpoint is `auth`'s. `users` owns what is erased, and
already calls `auth`, so a port from `auth` to `users` would close a cycle.
Deletion therefore reaches `users` as an event, `streamy.auth.account.deleted`:
`auth` announces that the holder deleted the account and does not wait for the
reaction. `users` erases the profile, publishes `streamy.users.profile.deleted`
for everyone else, and only then removes the credential through
`DeleteCredential`, so a profile never outlives its credential. See
[users](./users.md#account-deletion-across-a-boundary).

`GetSubscriberIDs` is paginated and exists for notification fan-out. It is the
one port whose result set is unbounded, and the only one where the monolith's
ability to stream a cursor and the broker's inability to do so cheaply is
expected to show a real difference.

`recommendations` provides five ports and consumes none, which is the same shape
`auth` has and the same shape `transcode` has: everything it needs arrives in an
event. It is the only provider on a hot read path, and the only one whose ports
carry a write: `SetSuppression` and `ClearSuppression` are calls rather than
events because a viewer who presses "not interested" expects the next page to
reflect it, and an event would make that a race they can see.

`video` consumes none of `engagement`, `comments` or `analytics`, although all
three consume `video`. Its API carries no counters (a video page composes them
from the modules that own them), and an earlier draft of this table listing
`video` as their consumer described three cycles.

**The port graph is acyclic, and keeping it that way is a constraint rather than
an accident.** `search` calls `recommendations` to order its completions, so
`recommendations` must not call `search`. Its related-video candidates therefore
come from co-visitation over its own projections rather than from `search.Query`
on the current video's terms. That leaves `search.Query` provided and
unconsumed, documented rather than deleted, on the same footing as
`notifications.GetUnreadCount`, because the cheapest moment to define a port is
before something needs it.

A cycle here would not merely be untidy. In micro-services it is a mutual
runtime dependency between two services on each other's hot path, and a
deployment ordering problem on top of it; in the monolith it is neither, and the
difference would show up in the results as an artefact of the wiring rather than
of the architecture.

## Events

Subjects follow `streamy.<module>.<entity>.<verb>`, past tense, because an event
records something that already happened. The entity is elided where it would
simply repeat the module (`streamy.video.published`, not
`streamy.video.video.published`), so a module's principal entity reads as three
parts and its secondary ones as four.

| Subject                                   | Publisher       | Consumers                                                                                                                         |
| ----------------------------------------- | --------------- | --------------------------------------------------------------------------------------------------------------------------------- |
| `streamy.auth.account.deleted`            | `auth`          | `users`                                                                                                                           |
| `streamy.users.profile.created`           | `users`         | `analytics`                                                                                                                       |
| `streamy.users.profile.deleted`           | `users`         | every module holding user-scoped rows                                                                                             |
| `streamy.users.channel.created`           | `users`         | `search`, `analytics`                                                                                                             |
| `streamy.users.channel.updated`           | `users`         | `search`, `feed`, `recommendations`                                                                                               |
| `streamy.video.upload.completed`          | `video`         | `transcode`                                                                                                                       |
| `streamy.video.published`                 | `video`         | `search`, `notifications`, `recommendations`, `analytics`                                                                         |
| `streamy.video.updated`                   | `video`         | `search`, `playback`, `recommendations`                                                                                           |
| `streamy.video.visibility.changed`        | `video`         | `search`, `feed`, `playback`, `playlists`, `recommendations`, `comments`                                                          |
| `streamy.video.deleted`                   | `video`         | `search`, `feed`, `playlists`, `engagement`, `comments`, `playback`, `recommendations`, `transcode`, `notifications`, `analytics` |
| `streamy.transcode.job.started`           | `transcode`     | `video`                                                                                                                           |
| `streamy.transcode.job.progressed`        | `transcode`     | `video`                                                                                                                           |
| `streamy.transcode.job.completed`         | `transcode`     | `video`, `playback`                                                                                                               |
| `streamy.transcode.job.failed`            | `transcode`     | `video`, `notifications`                                                                                                          |
| `streamy.playback.session.started`        | `playback`      | `analytics`                                                                                                                       |
| `streamy.playback.heartbeat.recorded`     | `playback`      | `analytics`                                                                                                                       |
| `streamy.playback.view.recorded`          | `playback`      | `engagement`, `recommendations`, `analytics`                                                                                      |
| `streamy.engagement.rating.changed`       | `engagement`    | `recommendations`, `playlists`, `analytics`                                                                                       |
| `streamy.engagement.subscription.created` | `engagement`    | `notifications`, `recommendations`, `analytics`                                                                                   |
| `streamy.engagement.subscription.deleted` | `engagement`    | `notifications`, `recommendations`, `analytics`                                                                                   |
| `streamy.comments.comment.created`        | `comments`      | `notifications`, `analytics`                                                                                                      |
| `streamy.comments.comment.deleted`        | `comments`      | `analytics`                                                                                                                       |
| `streamy.comments.comment.flagged`        | `comments`      | `notifications`                                                                                                                   |
| `streamy.playlists.playlist.changed`      | `playlists`     | `search`                                                                                                                          |
| `streamy.notifications.notification.sent` | `notifications` | `analytics`                                                                                                                       |

`streamy.playback.heartbeat.recorded` is the firehose: one message per viewer
every few seconds, and by a wide margin the highest-volume subject in the
system. It is the reason the bus abstraction has to be asynchronous in both
builds, and the most interesting thing in the whole design to measure: it is
where the monolith's in-memory channel and JetStream will diverge most sharply.

Payloads carry identifiers and the minimum context a consumer needs to act, not
whole entities. A consumer that needs more calls the owning port. Fat events
would remove that call, but they also duplicate the owner's schema into every
consumer, and the copy goes stale.

## Delivery guarantees

At-least-once, unordered, in both builds. Consumers must be idempotent.

Every event carries an `event_id` (a UUIDv7, so it is also a timestamp) and an
`occurred_at`. Consumers that cannot naturally absorb a repeat record processed
`event_id`s in their own schema and drop duplicates.

Ordering is not promised. Where a consumer's correctness depends on sequence (a
video updated twice in quick succession, say), it compares `occurred_at` against
what it has stored and ignores the older message, rather than assuming arrival
order.

## Trace propagation

Both transports must propagate context, or the two architectures cannot be
compared: traces would be whole in the monolith and severed at every boundary in
micro-services, and the difference would be an artefact of the instrumentation
rather than of the architecture.

`pkg/telemetry` already installs a composite `TraceContext` + `Baggage`
propagator. On top of that:

- The gRPC adapters use the standard interceptors, so a call continues the
  caller's trace.
- The NATS adapter injects `traceparent` into message headers on publish, using
  `otel.GetTextMapPropagator()`, and extracts it on receive. The consumer's span
  **links** to the producer rather than nesting under it, because the consumer
  outlives the request that caused it.
- The in-memory bus carries the `context.Context` through to the handler and
  creates the same linked span, so the span graph has the same shape in both
  builds.

Messaging spans follow the OpenTelemetry messaging semantic conventions, so that
publish-to-consume lag is derivable in both builds from the same attributes. See
[telemetry](./telemetry.md).

## Failure and recovery

This is the part the thesis measures under fault injection, so it is specified
rather than left to each module.

| Concern         | Behaviour                                                                       |
| --------------- | ------------------------------------------------------------------------------- |
| Port timeouts   | Every call has a deadline from the caller's context; no unbounded waits         |
| Retries         | Idempotent reads retry with jittered exponential backoff, capped; writes do not |
| Circuit breaker | Wraps each remote port; open state is a metric, not just a log line             |
| Degradation     | A failed hydration call renders the page without that data, it does not 500     |
| Event retries   | Redelivery with backoff, bounded attempts                                       |
| Dead letters    | Exhausted messages move to `<subject>.dlq`; depth is a metric and an alert      |

The degradation rule is worth stating plainly: if `users` is unavailable, a feed
page renders with video titles and no channel names. The monolith has no
equivalent failure (the call cannot fail independently), and that asymmetry is a
finding, not a bug to be papered over.

The local adapters implement the same timeout, retry and breaker wrappers, so
the code paths exist in both builds. In process they rarely trip: only when a
call outlasts its caller's deadline, as a slow database can make it, or fails
transiently. A call is judged by its deadline the same way in both builds.

## Versioning

Payloads and port messages are protobuf, and evolve additively: new fields are
optional, existing field numbers and semantics are never reused, and a removed
field is reserved.

A change that cannot be made additively gets a new subject or a new method,
suffixed `.v2`, and both run until every consumer has moved. Subjects carry no
version until they need one, which keeps the common case readable.

Contracts in `pkg/contracts/` are the versioned artefact. A module may reshape
its internal interfaces and schema whenever it likes; the published contract is
the thing other modules are entitled to rely on.
