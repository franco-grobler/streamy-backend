-- Schema owned by the analytics module: the raw event store, the rollups
-- reporting reads, the realtime window and the rollup bookkeeping. See
-- docs/design/analytics.md.
create schema if not exists analytics;

-- Every ingested event, append-only and partitioned by day so that it is
-- dropped by partition rather than by DELETE. The default partition is
-- created by a hand-written migration, because Atlas does not model
-- PARTITION OF; daily partitions are created ahead of time by the module.
--
-- One wide row per event keeps ingest to one multi-row insert whatever the
-- subject: the columns an event does not use are null. The primary key
-- includes the partition key, as Postgres requires, and makes a redelivered
-- event a conflict rather than a second row, so rollups recomputed over the
-- raw rows count each event once.
create table analytics.raw_events (
  event_id uuid not null,
  -- The position within a batched message: a heartbeat message carries
  -- many samples. Zero for everything else.
  seq int not null,
  kind text not null,
  -- When it happened: the payload's own time, or the sample time of a
  -- heartbeat.
  occurred_at timestamptz not null,
  received_at timestamptz not null,
  video_id uuid,
  channel_id uuid,
  -- The viewer, subscriber, rater or account the event is about.
  user_id uuid,
  session_id uuid,
  -- The anonymous client identifier of a session, view or beacon.
  client_id text,
  -- A per-kind label: the country of a session or profile, the surface of a
  -- beacon, the kind of a notification batch.
  label text,
  device text,
  position_seconds double precision,
  -- A heartbeat that was neither paused nor buffering.
  playing boolean,
  likes smallint,
  dislikes smallint,
  -- A count the event carries, such as a notification batch's recipients.
  amount int,
  primary key (event_id, seq, occurred_at)
) partition by range (occurred_at);

-- Rollups recompute a window by time and kind.
create index raw_events_window_idx on analytics.raw_events (
  occurred_at, kind
);

-- A deleted profile's events are erased by user. Heartbeats carry no user
-- and are not indexed.
create index raw_events_user_idx on analytics.raw_events (user_id)
where user_id is not null;

-- Views find their session's start, for geography and device.
create index raw_events_session_idx on analytics.raw_events (session_id)
where kind = 'session';

-- The video catalogue, from video.published and video.deleted: what a
-- rollup needs to attribute a video to its channel and to bucket retention
-- by duration, without a port call on any path but reporting.
create table analytics.videos (
  video_id uuid primary key,
  channel_id uuid not null,
  duration_seconds int not null default 0,
  published_at timestamptz,
  deleted_at timestamptz,
  -- The newest event applied, so an older one arriving late is ignored.
  event_at timestamptz not null
);

create index videos_channel_idx on analytics.videos (channel_id);

-- Per video per hour, for recent data at fine granularity. Pruned after the
-- hourly retention window; the daily rollup keeps the history.
create table analytics.video_hourly (
  video_id uuid not null,
  hour timestamptz not null,
  channel_id uuid,
  views bigint not null default 0,
  watch_seconds double precision not null default 0,
  likes bigint not null default 0,
  dislikes bigint not null default 0,
  comments bigint not null default 0,
  impressions bigint not null default 0,
  clicks bigint not null default 0,
  shares bigint not null default 0,
  primary key (video_id, hour)
);

create index video_hourly_channel_idx on analytics.video_hourly (
  channel_id, hour
);

-- Per video per day, retained indefinitely. sessions is the distinct
-- sessions that played, the denominator of retention.
create table analytics.video_daily (
  video_id uuid not null,
  day date not null,
  channel_id uuid,
  views bigint not null default 0,
  watch_seconds double precision not null default 0,
  likes bigint not null default 0,
  dislikes bigint not null default 0,
  comments bigint not null default 0,
  impressions bigint not null default 0,
  clicks bigint not null default 0,
  shares bigint not null default 0,
  sessions bigint not null default 0,
  primary key (video_id, day)
);

create index video_daily_channel_idx on analytics.video_daily (channel_id, day);

-- Subscriber gains and losses per channel per hour and per day.
create table analytics.channel_hourly (
  channel_id uuid not null,
  hour timestamptz not null,
  subscribers_gained bigint not null default 0,
  subscribers_lost bigint not null default 0,
  primary key (channel_id, hour)
);

create table analytics.channel_daily (
  channel_id uuid not null,
  day date not null,
  subscribers_gained bigint not null default 0,
  subscribers_lost bigint not null default 0,
  primary key (channel_id, day)
);

-- Sessions still playing at each position bucket, per video per day. A
-- fixed number of buckets, so a ten-hour video and a ten-second one cost
-- the same.
create table analytics.retention_daily (
  video_id uuid not null,
  day date not null,
  bucket smallint not null,
  sessions bigint not null,
  primary key (video_id, day, bucket)
);

-- Views per video per day per traffic source.
create table analytics.traffic_daily (
  video_id uuid not null,
  day date not null,
  source text not null,
  views bigint not null,
  primary key (video_id, day, source)
);

-- Views per video per day per demographic dimension and value.
create table analytics.demographic_daily (
  video_id uuid not null,
  day date not null,
  dimension text not null,
  value text not null,
  views bigint not null,
  primary key (video_id, day, dimension, value)
);

-- The realtime window: a coarse aggregate maintained on ingest over the
-- last 48 hours, served by /realtime and GetRealtimeViews, and pruned once
-- the daily rollup covers the period. Approximate by design.
create table analytics.realtime_views (
  video_id uuid not null,
  bucket timestamptz not null,
  channel_id uuid,
  views bigint not null default 0,
  watch_seconds bigint not null default 0,
  updated_at timestamptz not null,
  primary key (video_id, bucket)
);

create index realtime_views_channel_idx on analytics.realtime_views (
  channel_id, bucket
);

-- One row per rollup window. Ingest bumps version for every window it
-- writes into; a rollup claims a window whose version is ahead of what it
-- last rolled, with a lease and SKIP LOCKED, and recomputes it whole.
create table analytics.rollup_windows (
  kind text not null check (kind in ('hour', 'day')),
  window_start timestamptz not null,
  version bigint not null default 0,
  rolled_version bigint not null default 0,
  -- When the window last went from clean to dirty, for rollup lag.
  dirtied_at timestamptz,
  lease_until timestamptz,
  rolled_at timestamptz,
  primary key (kind, window_start)
);

create index rollup_windows_dirty_idx on analytics.rollup_windows (
  window_start
) where version > rolled_version;

-- Events written in the same transaction as the change they describe, and
-- forwarded to the bus by the relay. See pkg/outbox.
create table analytics.outbox (
  id uuid primary key,
  subject text not null,
  payload bytea not null,
  header jsonb not null default '{}',
  occurred_at timestamptz not null
);

-- Events this module has already handled, so a redelivery is dropped.
create table analytics.processed_events (
  event_id uuid not null,
  consumer text not null,
  processed_at timestamptz not null default now(),
  primary key (event_id, consumer)
);
