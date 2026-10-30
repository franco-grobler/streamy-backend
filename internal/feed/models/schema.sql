-- Schema owned by the feed module. See docs/design/feed.md. The module holds
-- no durable state of its own: every page is assembled from a ranking it did
-- not compute and content it does not own, and this cache is the only thing
-- it has a reason to write down.
create schema if not exists feed;

-- FeedCache: a materialised page, briefly, keyed by viewer and cursor.
create table feed.pages (
    -- A digest of the surface, viewer, parameters and cursor.
    key text primary key,
    surface text not null,
    -- Null for an anonymous page. Bare UUIDs: users and video own these.
    viewer_id uuid,
    -- What the page shows, so a visibility change, a deletion or a channel
    -- update can find the pages to drop.
    video_ids uuid [] not null,
    channel_ids uuid [] not null,
    page jsonb not null,
    created_at timestamptz not null
);

create index pages_viewer on feed.pages (viewer_id);
create index pages_videos on feed.pages using gin (video_ids);
create index pages_channels on feed.pages using gin (channel_ids);
create index pages_created on feed.pages (created_at);

-- Events written in the same transaction as the change they describe, and
-- forwarded to the bus by the relay. See pkg/outbox. feed publishes nothing,
-- so the table stays empty; it is declared because every module's schema
-- carries it.
create table feed.outbox (
    id uuid primary key,
    subject text not null,
    payload bytea not null,
    header jsonb not null default '{}',
    occurred_at timestamptz not null
);

-- Events this module has already handled, so a redelivery is dropped.
create table feed.processed_events (
    event_id uuid not null,
    consumer text not null,
    processed_at timestamptz not null default now(),
    primary key (event_id, consumer)
);
