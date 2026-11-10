---
Status: Draft
Version: 1.0.0
Owner: Franco Grobler
Last Updated: 2026-10-28
---

# Users

## Introduction

### Purpose

The users module owns who someone is, as opposed to how they prove it. `auth`
holds a credential and mints tokens; this module holds the profile behind that
credential, and the channel a profile publishes under. Every other module that
needs to show a name or an avatar gets it from here.

It also owns registration, because registration is the one flow that has to
create a credential and a profile together, and the module that ends up with the
durable record should be the one that orchestrates it.

### Scope

In scope: profiles, channels, handles, branding, and viewer preferences.

Out of scope: credentials and tokens, which belong to `auth`; subscriptions,
which are a relationship between a viewer and a channel and belong to
`engagement`; and subscriber counts, which are derived from those subscriptions
and are therefore `engagement`'s to report.

The channel-versus-user distinction is worth being explicit about. A user is an
account; a channel is a publishing identity. They are one-to-one today, and
modelled as separate tables anyway, because separating them later would mean
rewriting every foreign key in the platform and one-to-many is where such
systems always end up.

## Architectural Representation

A leaf module on the write path and a dependency of almost everything on the
read path. It calls `auth` during registration and to remove a deleted account's
credential, and consumes one event, `streamy.auth.account.deleted`. It is the
most-called port in the system, because every list of videos, comments or
search results needs channel names, which is why its contract is built around
batch reads.

## Use-Case View

### Architecturally-Significant Use Cases

| Use case          | Description                                                                   |
| ----------------- | ----------------------------------------------------------------------------- |
| Register          | Create a credential and a profile as one logical operation across two modules |
| Create a channel  | Claim a handle and start publishing                                           |
| View a channel    | Anyone resolves a handle to a public channel page                             |
| Hydrate a listing | Another module turns a set of channel identifiers into display data           |
| Delete an account | Confirm with the password in `auth`, then cascade the erasure everywhere      |

Registration and deletion are the significant ones: both span modules, both must
survive a partial failure, and both behave differently in the two architectures.

## Logical View

### API

| Endpoint                          | Method | Auth     | Description                                        |
| --------------------------------- | ------ | -------- | -------------------------------------------------- |
| `/users`                          | POST   | None     | Register: create a credential and a profile.       |
| `/users/me`                       | GET    | Required | The caller's own profile.                          |
| `/users/me`                       | PATCH  | Required | Update display name, description or country.       |
| `/users/me/preferences`           | GET    | Required | Viewer preferences.                                |
| `/users/me/preferences`           | PUT    | Required | Replace viewer preferences.                        |
| `/users/me/channel`               | GET    | Required | The caller's channel; `404` if they have none.     |
| `/users/{id}`                     | GET    | Optional | The public part of another user's profile.         |
| `/channels`                       | POST   | Required | Create a channel and claim a handle.               |
| `/channels/{id}`                  | GET    | Optional | A channel by identifier.                           |
| `/channels/{id}`                  | PATCH  | Owner    | Update title, description, keywords, links.        |
| `/channels/{id}/branding/uploads` | POST   | Owner    | A pre-signed URL to upload an avatar or banner to. |
| `/channels/{id}/branding`         | PUT    | Owner    | Replace the avatar, the banner or both.            |
| `/channels/{id}/about`            | GET    | Optional | Description, links, join date, country.            |
| `/handles/{handle}`               | GET    | Optional | Resolve a handle such as `@streamy`.               |
| `/handles/{handle}/available`     | GET    | Required | Check a handle before claiming it.                 |

Handles are resolved on their own path rather than overloading `/channels/{id}`,
so the specification can type the parameter as a UUID and let request validation
reject anything else before it reaches a handler, the same approach the rest of
the platform takes. That path is `/handles/{handle}` rather than
`/channels/by-handle/{handle}`: the latter and `/channels/{id}/about` both match
`/channels/by-handle/about`, and Go's `ServeMux` refuses to register two
patterns neither of which is more specific than the other.

Branding images never pass through this module.
`POST /channels/{id}/branding/uploads` takes the kind (`avatar` or `banner`), the
content type (`image/jpeg`, `image/png` or `image/webp`) and the size, and
returns the channel's own key (`blob.Keys.ChannelImage`), a `PUT` URL with the
content type signed into it, the headers to send, and when it expires
(`branding.uploadTTL`, 15 minutes). The client sends the image straight to
object storage and then passes its key to `PUT /channels/{id}/branding`. Either
key may be omitted, which keeps that image, so one image can be replaced without
uploading the other again; a body must give at least one, and neither may be
`null`, because an image can be replaced but not removed. An avatar may be at
most 6 MiB and a banner 10 MiB. A pre-signed `PUT` cannot enforce a size, so the
declared one is advisory: `PUT /channels/{id}/branding` checks each stored
object and rejects with `422` one that is not one of those image types or is
over its limit, deleting it. The key always ends in `.jpg`, because it is
derived from the channel rather than the file; the stored object's content type
is what it is served as. Uploading replaces the image at the key in place, and
the `?v=` version on the image URL busts caches once the branding is confirmed.
The avatar and banner share that version, so replacing one also gives the other
a new URL for the same image: a cache fetches it once more, and nothing is
served stale.

An account is not deleted here. Deleting one asks for its password, because a
signed-in session alone is held by anyone who picks up an unlocked device, and
only `auth` can check a password: its published contract deliberately cannot
compare one. So the endpoint is auth's `POST /auth/account/deletion`, and this
module erases the account on the event auth publishes; see
[account deletion, across a boundary](#account-deletion-across-a-boundary).

### Models

| Model             | Description                                                     |
| ----------------- | --------------------------------------------------------------- |
| Profile           | A person: display name, description, country, avatar.           |
| Channel           | A publishing identity: handle, title, branding, links.          |
| ChannelLink       | An external link shown on a channel's about page.               |
| ViewerPreferences | Language, region, restricted mode, autoplay, playback defaults. |
| HandleReservation | A claimed handle, including released ones held against reuse.   |

The `users` schema is declared in `internal/users/models/schema.sql`. Profiles
key on `auth_id`, the public UUID from `auth.users`, with no foreign key: the
constraint exists only in the monolith overlay, `cmd/monolith/schema.sql`.

> That overlay currently names the schema `user`, which is a PostgreSQL reserved
> word and will not parse unquoted. It has to become `users` when this module
> lands.

Released handles are retained rather than deleted, so that a channel with an
audience cannot have its handle taken the moment it is freed.

### Ports provided

| Operation              | Used by                                                                          |
| ---------------------- | -------------------------------------------------------------------------------- |
| `GetChannels`          | `video`, `comments`, `feed`, `search`, `notifications`, `analytics`, `playlists`, `engagement` |
| `GetChannelByHandle`   | `feed`, `search`                                                                 |
| `GetChannelForUser`    | `video`, `analytics`                                                             |
| `GetViewerPreferences` | `video`, `search`, `notifications`                                               |

`GetChannels` takes a slice of identifiers and returns a map. Every consumer
uses it to hydrate a list, and a per-item version would turn a thirty-item feed
page into thirty round trips in one architecture and thirty function calls in
the other: a difference of two orders of magnitude that says nothing about the
architectures and everything about the interface.

`GetViewerPreferences` answers the preferences another module applies on a
viewer's behalf. Today that is restricted mode alone; the rest of
`ViewerPreferences` stays inside the module until a consumer needs it. A viewer
who has never saved preferences is answered with the configured defaults, so
no consumer has to know them. It is batched like `GetChannels`: a request path
asks about its one viewer, and a fan-out over many viewers asks once.

A caller with no answer for a signed-in viewer, because `users` is unavailable
or holds no profile for them, applies restricted mode. The two ways of guessing
are not equally bad. Failing safe hides some videos, for as long as the outage
lasts, from viewers who did not ask for that; failing open shows a viewer who
turned restricted mode on (often for a child, or on a shared device) what they
asked not to see. It is the reasoning that makes a failed `video.IsVisibleTo`
drop a video rather than show it, and like that rule it degrades a page rather
than failing it. An anonymous viewer has no preferences, and nothing to ask.

The answer is not cached beyond the request that asked. A viewer who turns
restricted mode on expects the next page to reflect it, which is the argument
that makes `recommendations.SetSuppression` a call rather than an event, and
the read is one indexed query that can run alongside a page's first call
rather than adding a serial hop.

Restricted mode hides the videos a creator marked age-restricted. `video`
applies it in `IsVisibleTo`, which `feed`, `playback`, `playlists`,
`engagement` and `comments` already ask, and in its own listing and watch page;
see [video](./video.md). `search` applies it to its own index, and
`notifications` to a new upload's fan-out, which is the batched case: one call
per page of subscribers.

### Ports consumed

| Provider | Operations                             | Why                               |
| -------- | -------------------------------------- | --------------------------------- |
| `auth`   | `CreateCredential`, `DeleteCredential` | Registration and account deletion |

`DeleteCredential` serves both: compensating a failed registration, and removing
the credential of an account once this module has erased it.

### Events published

| Subject                         | When                                         |
| ------------------------------- | -------------------------------------------- |
| `streamy.users.profile.created` | Registration completes                       |
| `streamy.users.profile.deleted` | An account is deleted; every module cascades |
| `streamy.users.channel.created` | A channel is created                         |
| `streamy.users.channel.updated` | Title, handle or branding changes            |

`channel.updated` carries the fields that changed, because its main consumer is
`search`, which only needs to reindex when indexed fields move.

### Events consumed

| Subject                        | Reaction                                            |
| ------------------------------ | --------------------------------------------------- |
| `streamy.auth.account.deleted` | Erase the account, then remove its auth credential. |

This module is a source of identity, not a follower of it, with that one
exception. Deletion arrives as an event rather than a call because `users`
already calls `auth`, and a port the other way would make the port graph cyclic.

### Registration, across a boundary

`POST /users` has to create a credential in `auth` and a profile here, and there
is no transaction spanning both in either architecture.

1. Call `auth.CreateCredential`. If it fails, return the error; nothing was
   written.
2. Insert the profile, and the outbox row for `profile.created`, in one local
   transaction.
3. If step 2 fails, call `auth.DeleteCredential` to compensate. If the
   compensation also fails, record it and let a reconciliation sweep find the
   credential with no profile.

A credential with no profile is recoverable: the user retries registration and
is reconnected to it. A profile with no credential is not, because nobody can
ever log in to it. That asymmetry is why the credential is created first.

### Account deletion, across a boundary

`POST /auth/account/deletion` takes the account's password, and the erasure
spans every module.

1. `auth` checks the password, at the same rate-limited Argon2id cost as signing
   in. A wrong one is a `403`, and nothing changes.
2. In one transaction, `auth` disables the credential (`deleted_at`), so it can
   no longer sign in or refresh, and writes `streamy.auth.account.deleted` to
   its outbox. The request answers `202`.
3. This module consumes the event. In one transaction it erases the profile,
   its channels and preferences, releases the handles, records the account as
   erased (so the token still in the holder's hands cannot reconnect to a new
   profile), queues the credential for the sweep, writes `profile.deleted`, and
   records the event as processed.
4. It then calls `auth.DeleteCredential` to remove the disabled credential,
   drops the queued row, and deletes the branding images.
5. Every other module cascades on `profile.deleted`.

Between the `202` and step 3 the viewer can no longer sign in, but the profile
and channels are still visible; they go when the event is consumed, normally
within moments. An access token already issued stays valid until it expires, as
every token does.

Nothing here can stop part-way. Step 2 is one local transaction. The outbox
delivers the event at least once, and the event is recorded as processed in the
same transaction as the erasure, so a failed delivery leaves nothing behind and
is redelivered whole, and a repeated one does nothing. A crash after step 3
commits leaves the credential queued, and the sweep removes it. The credential
is removed after the profile, not before, which keeps the monolith overlay's
foreign key, under which a profile cannot outlive its credential, satisfied
throughout.

`DeleteCredential` itself publishes nothing: registration's compensation calls
it for a profile that never existed, and this module already knows when it
calls it after an erasure.

The `202`, not `204`, is because the erasure is a cascade across every module
driven by events, and claiming it complete when the request returns would be a
lie in one architecture and a race in the other.

## Telemetry

Spans for each endpoint and for the `auth` call during registration, so the
cross-module hop is visible as its own segment in both builds.

| Metric                                       | Purpose                                    |
| -------------------------------------------- | ------------------------------------------ |
| `streamy.users.registrations`                | By outcome, including compensated failures |
| `streamy.users.compensations`                | Rollbacks of a created credential          |
| `streamy.users.channel.hydration.batch_size` | Distribution of `GetChannels` batch sizes  |

The batch-size histogram is the guard on the design rule above. If it collapses
towards one, a consumer has started calling per item, and the micro-services
numbers will degrade for a reason that has nothing to do with micro-services.

Analytics events: `profile.created` and `channel.created` feed the platform
growth figures in `analytics`.
