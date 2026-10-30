-- Schema owned by the recommendations module. See
-- docs/design/recommendations.md. Every row is a signal derived from another
-- module's events; nothing here is content.
create schema if not exists recommendation;

-- ItemFeatures: one row per video this module has heard of. A video enters
-- the candidate pool when it is published and public, and leaves it when it
-- is hidden or deleted.
create table recommendation.items (
    video_id uuid primary key,
    -- Bare UUIDs: video and users own those tables.
    channel_id uuid,
    category_id uuid,
    duration_seconds integer not null default 0,
    -- Null until streamy.video.published arrives.
    published_at timestamptz,
    visibility text not null default 'public',
    in_pool boolean generated always as (
        published_at is not null and visibility = 'public'
    ) stored,
    -- Lifetime engagement. Each event is applied once (processed_events),
    -- and a rating applies the difference between its previous and current
    -- value, so the totals do not depend on arrival order.
    views bigint not null default 0,
    likes bigint not null default 0,
    dislikes bigint not null default 0,
    -- Time-decayed interactions per hour, written by the trending rebuild.
    velocity real not null default 0,
    -- The occurred_at of the newest metadata and visibility events applied,
    -- so an older event arriving late is ignored.
    metadata_at timestamptz,
    visibility_at timestamptz,
    updated_at timestamptz not null default now()
);

-- The fresh, affinity and subscriptions sources read recent pool members.
create index items_pool_recent on recommendation.items (published_at desc, video_id desc)
where in_pool;
create index items_pool_channel on recommendation.items (channel_id, published_at desc)
where in_pool;
create index items_pool_category on recommendation.items (category_id, published_at desc)
where in_pool;

-- Videos deleted, so a late published or updated event cannot bring one
-- back.
create table recommendation.deleted_videos (
    video_id uuid primary key,
    deleted_at timestamptz not null
);

-- Per viewer: the region, and when the model was last reset. Events older
-- than the reset are not applied to the new model.
create table recommendation.viewers (
    viewer_id uuid primary key,
    region text,
    reset_at timestamptz,
    updated_at timestamptz not null default now()
);

-- ViewerSignals: a bounded, decayed affinity per category and channel.
-- weight is the value at ref_at; reading decays it to now. Applying an
-- event at t adds its contribution decayed between t and ref_at, which makes
-- the result independent of arrival order.
create table recommendation.affinities (
    viewer_id uuid not null,
    -- 'category' or 'channel'.
    kind text not null,
    target_id uuid not null,
    weight double precision not null,
    ref_at timestamptz not null,
    last_seen_at timestamptz not null,
    primary key (viewer_id, kind, target_id),
    constraint affinities_kind check (kind in ('category', 'channel'))
);

-- SubscriptionSource: the channels a viewer follows. A deletion keeps the
-- row as a tombstone so a late creation cannot resurrect it.
create table recommendation.subscriptions (
    viewer_id uuid not null,
    channel_id uuid not null,
    active boolean not null,
    changed_at timestamptz not null,
    primary key (viewer_id, channel_id)
);

create index subscriptions_channel on recommendation.subscriptions (channel_id);

-- Views, kept for ViewRetention: the already-watched filter, trending
-- velocity and the co-visitation rebuild read them. viewer_key is the
-- viewer's UUID, or "client:" and an anonymous client identifier.
create table recommendation.views (
    event_id uuid primary key,
    viewer_key text not null,
    viewer_id uuid,
    video_id uuid not null,
    viewed_at timestamptz not null
);

create index views_viewer on recommendation.views (viewer_key, viewed_at);
create index views_video on recommendation.views (video_id, viewed_at);
create index views_recent on recommendation.views (viewed_at);

-- The latest rating per viewer and video, for trending velocity.
create table recommendation.ratings (
    viewer_id uuid not null,
    video_id uuid not null,
    rating text not null,
    rated_at timestamptz not null,
    primary key (viewer_id, video_id)
);

create index ratings_recent on recommendation.ratings (rated_at)
where rating = 'like';
create index ratings_video on recommendation.ratings (video_id);

-- Suppression: a not-interested signal on a video or a channel. Written
-- synchronously through the port, so the next page reflects it.
create table recommendation.suppressions (
    viewer_id uuid not null,
    -- 'video' or 'channel'.
    kind text not null,
    target_id uuid not null,
    created_at timestamptz not null default now(),
    primary key (viewer_id, kind, target_id),
    constraint suppressions_kind check (kind in ('video', 'channel'))
);

create index suppressions_target on recommendation.suppressions (target_id);

-- CoVisitation: the strongest co-watched videos per video, rebuilt from
-- views. Only the top few per video are kept.
create table recommendation.covisitation (
    video_id uuid not null,
    related_id uuid not null,
    strength double precision not null,
    primary key (video_id, related_id)
);

create index covisitation_related on recommendation.covisitation (related_id);

-- TrendingSnapshot: a precomputed ranking per region and category. The
-- all-category snapshot uses the nil UUID, so the key has no nulls.
create table recommendation.trending_snapshots (
    region text not null,
    category_id uuid not null,
    computed_at timestamptz not null,
    primary key (region, category_id)
);

create table recommendation.trending (
    region text not null,
    category_id uuid not null,
    rank integer not null,
    video_id uuid not null,
    score double precision not null,
    velocity double precision not null,
    primary key (region, category_id, rank),
    foreign key (region, category_id)
    references recommendation.trending_snapshots (region, category_id)
    on delete cascade
);

create index trending_video on recommendation.trending (video_id);

-- RankingProfile: the named weight sets, synchronised from configuration,
-- and which one is active.
create table recommendation.profiles (
    name text primary key,
    description text not null default '',
    recency double precision not null,
    popularity double precision not null,
    affinity double precision not null,
    covisitation double precision not null,
    diversity_penalty double precision not null,
    candidate_pool_size integer not null,
    active boolean not null default false,
    created_at timestamptz not null default now(),
    updated_at timestamptz not null default now()
);

-- At most one profile is active.
create unique index profiles_one_active on recommendation.profiles (active)
where active;

-- The offline rebuilds. A worker takes a lease with an expiry, as
-- transcode's workers do: one that dies holds a lease that expires rather
-- than leaving the job running forever.
create table recommendation.jobs (
    id uuid primary key,
    -- 'trending', 'covisitation' or 'decay'.
    job text not null,
    -- Restricts a trending rebuild to one region.
    region text,
    -- queued, leased, running, completed or failed.
    state text not null default 'queued',
    worker_id text,
    lease_expires_at timestamptz,
    rows_written bigint,
    failure_reason text,
    queued_at timestamptz not null default now(),
    started_at timestamptz,
    completed_at timestamptz,
    constraint jobs_job check (job in ('trending', 'covisitation', 'decay')),
    constraint jobs_state check (
        state in ('queued', 'leased', 'running', 'completed', 'failed')
    )
);

-- Only one instance of a given rebuild is pending or running at a time.
create unique index jobs_one_active on recommendation.jobs (job, coalesce(region, ''))
where state in ('queued', 'leased', 'running');
create index jobs_queued on recommendation.jobs (queued_at)
where state = 'queued';

-- Events written in the same transaction as the change they describe, and
-- forwarded to the bus by the relay. See pkg/outbox. recommendations
-- publishes nothing, so the table stays empty; it is declared because every
-- module's schema carries it.
create table recommendation.outbox (
    id uuid primary key,
    subject text not null,
    payload bytea not null,
    header jsonb not null default '{}',
    occurred_at timestamptz not null
);

-- Events this module has already handled, so a redelivery is dropped.
create table recommendation.processed_events (
    event_id uuid not null,
    consumer text not null,
    processed_at timestamptz not null default now(),
    primary key (event_id, consumer)
);
