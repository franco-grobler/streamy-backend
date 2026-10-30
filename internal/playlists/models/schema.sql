-- Schema owned by the playlists module: user playlists, their items and
-- ordering, the system playlists, and the projections that keep them in step
-- with video and engagement.
create schema if not exists playlist;

-- A playlist. System playlists (Watch Later, Liked Videos) are ordinary rows
-- with a kind other than 'user', so every list in the product is one shape.
-- owner_id and channel_id are bare UUIDs: users owns both.
create table playlist.playlists (
  id uuid primary key,
  owner_id uuid not null,
  -- The channel a public playlist is attributed to, when the owner has one.
  channel_id uuid,
  kind text not null check (kind in ('user', 'watch-later', 'liked')),
  title varchar(150) not null,
  description text not null default '',
  visibility text not null default 'private' check (
    visibility in ('public', 'unlisted', 'private')
  ),
  -- Maintained with the items, under the playlist's row lock.
  item_count bigint not null default 0 check (item_count >= 0),
  created_at timestamptz not null default now(),
  updated_at timestamptz not null default now()
);

-- The caller's own playlists, newest first.
create index playlists_owner_idx on playlist.playlists (owner_id, id);
-- A channel's public playlists.
create index playlists_channel_idx on playlist.playlists (channel_id, id)
where visibility = 'public';
-- At most one of each system playlist per user, so get-or-create is safe
-- under concurrency.
create unique index playlists_system_idx on playlist.playlists (owner_id, kind)
where kind <> 'user';

-- A video's membership of a playlist. position is a sparse rational: a move
-- assigns a value between the item's new neighbours, so it is one row update
-- however long the list is.
create table playlist.items (
  id uuid primary key,
  playlist_id uuid not null references playlist.playlists (id) on delete cascade,
  video_id uuid not null,
  position numeric not null,
  added_at timestamptz not null default now(),
  created_at timestamptz not null default now(),
  updated_at timestamptz not null default now(),
  -- A video is in a playlist at most once.
  unique (playlist_id, video_id)
);

-- Pages of a playlist, in order.
create index items_order_idx on playlist.items (playlist_id, position, id);
-- Every playlist holding a video.
create index items_video_idx on playlist.items (video_id);

-- What this module knows of each video's availability, from video's events.
-- Items are retained and marked rather than deleted, so a private video that
-- becomes public again returns to its position. One row per video, so hiding a
-- video in a thousand playlists is one write.
create table playlist.video_states (
  video_id uuid primary key,
  state text not null check (state in ('available', 'private', 'deleted')),
  -- occurred_at of the newest event applied; older ones are discarded.
  event_at timestamptz not null
);

-- The newest rating applied per viewer and video, so that a like and an
-- unlike arriving out of order leave Liked Videos as the later one says.
create table playlist.ratings (
  viewer_id uuid not null,
  video_id uuid not null,
  liked boolean not null,
  event_at timestamptz not null,
  primary key (viewer_id, video_id)
);

-- Events written in the same transaction as the change they describe, and
-- forwarded to the bus by the relay. See pkg/outbox.
create table playlist.outbox (
  id uuid primary key,
  subject text not null,
  payload bytea not null,
  header jsonb not null default '{}',
  occurred_at timestamptz not null
);

-- Events this module has already handled, so a redelivery is dropped.
create table playlist.processed_events (
  event_id uuid not null,
  consumer text not null,
  processed_at timestamptz not null default now(),
  primary key (event_id, consumer)
);
