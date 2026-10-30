-- Schema owned by the playback module. See docs/design/playback.md.
create schema if not exists playback;

-- One viewing. Written in batches from the in-memory session state, never
-- per heartbeat.
create table playback.sessions (
    id uuid primary key,
    -- Bare UUIDs: video and users own those tables.
    video_id uuid not null,
    channel_id uuid,
    -- The signed-in viewer, or null when anonymous.
    viewer_id uuid,
    -- A client-generated identifier for an anonymous viewer: enough to count
    -- a view, and not enough to build a profile.
    client_id text,
    device text not null default 'other',
    started_at timestamptz not null,
    last_heartbeat_at timestamptz,
    ended_at timestamptz,
    position_seconds double precision not null default 0,
    -- Time actually spent playing, which is what crosses the view threshold.
    watched_seconds double precision not null default 0,
    buffering_seconds double precision not null default 0,
    view_threshold_seconds double precision not null,
    view_recorded boolean not null default false,
    updated_at timestamptz not null default now()
);

create index sessions_video on playback.sessions (video_id);
create index sessions_viewer on playback.sessions (viewer_id)
where viewer_id is not null;
-- What the sweep scans for sessions nobody ended.
create index sessions_open on playback.sessions (last_heartbeat_at)
where ended_at is null;

-- The last position per viewer per video.
create table playback.resume_positions (
    viewer_id uuid not null,
    video_id uuid not null,
    position_seconds double precision not null,
    -- When the position was sampled. An older write never replaces a newer
    -- one, so a session flush cannot undo an explicit PUT.
    updated_at timestamptz not null,
    primary key (viewer_id, video_id)
);

create index resume_positions_video on playback.resume_positions (video_id);

-- The last view counted per viewer per video, so repeated views within the
-- dedupe window collapse to one.
create table playback.recent_views (
    -- The viewer's UUID, or "client:" and the anonymous client identifier.
    viewer_key text not null,
    video_id uuid not null,
    recorded_at timestamptz not null,
    primary key (viewer_key, video_id)
);

create index recent_views_video on playback.recent_views (video_id);

-- The occurred_at of the last visibility change applied per video, so a
-- late message cannot end sessions of a video made public again.
create table playback.video_visibility (
    video_id uuid primary key,
    changed_at timestamptz not null
);

-- Events written in the same transaction as the change they describe, and
-- forwarded to the bus by the relay. See pkg/outbox.
create table playback.outbox (
    id uuid primary key,
    subject text not null,
    payload bytea not null,
    header jsonb not null default '{}',
    occurred_at timestamptz not null
);

-- Events this module has already handled, so a redelivery is dropped.
create table playback.processed_events (
    event_id uuid not null,
    consumer text not null,
    processed_at timestamptz not null default now(),
    primary key (event_id, consumer)
);
