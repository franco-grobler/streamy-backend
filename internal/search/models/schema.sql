-- Schema owned by the search module: a read model built entirely from other
-- modules' events, with no authoritative data of its own.
create schema if not exists search;

-- One searchable document per publicly visible video, channel or playlist.
-- A video made private has its document deleted rather than flagged, so its
-- text does not stay in the index behind a filter.
create table search.documents (
  -- The UUID of the video, channel or playlist.
  entity_id uuid primary key,
  type text not null check (type in ('video', 'channel', 'playlist')),
  title text not null default '',
  description text not null default '',
  -- Tags for a video; handle and keywords for a channel.
  keywords text not null default '',
  -- The channel a video or playlist belongs to. Held so results can be
  -- hydrated in one users call, and so a deleted profile's videos can be found.
  channel_id uuid,
  -- The user who owns a channel or playlist.
  owner_id uuid,
  -- The date the date sort and filters use: publication for a video, creation
  -- for a channel, the last change for a playlist.
  published_at timestamptz not null,
  -- Ranking signals and filter values, copied when the document is indexed.
  duration_seconds int,
  has_captions boolean,
  max_resolution int,
  -- A video its creator marked age-restricted: left out of the results of a
  -- viewer whose restricted mode is on, unless the video is on their own
  -- channel.
  age_restricted boolean not null default false,
  views bigint not null default 0,
  likes bigint not null default 0,
  -- Weighted: title above keywords above description.
  document tsvector generated always as (
    setweight(to_tsvector('english'::regconfig, title), 'A')
    || setweight(to_tsvector('english'::regconfig, keywords), 'B')
    || setweight(to_tsvector('english'::regconfig, description), 'C')
  ) stored,
  indexed_at timestamptz not null default now()
);

create index documents_text_idx on search.documents using gin (document);
create index documents_channel_idx on search.documents (channel_id);
create index documents_owner_idx on search.documents (owner_id);

-- Per entity, the last event applied. It outlives the document: events arrive
-- unordered, so an older one must be recognised and discarded even after the
-- document has been removed, or a late video.updated would re-index a video
-- that was made private.
create table search.index_state (
  entity_id uuid primary key,
  type text not null check (type in ('video', 'channel', 'playlist')),
  last_event_id uuid,
  -- occurred_at of the newest event applied.
  last_event_at timestamptz not null,
  -- When it was applied; a rebuild takes these over its own copy.
  applied_at timestamptz not null,
  -- The entity is not in the index as of the last event.
  removed boolean not null default true,
  -- The entity was deleted. Terminal: nothing re-indexes it.
  deleted boolean not null default false
);

-- What people search for, for suggestions. Queries are not attributed to a
-- viewer.
create table search.query_log (
  -- Lower-cased, with whitespace collapsed.
  query text primary key,
  searches bigint not null default 0,
  -- Hits on the first page the last time it was searched.
  results int not null default 0,
  last_searched_at timestamptz not null
);

-- Prefix matching for suggestions.
create index query_log_prefix_idx on search.query_log (query text_pattern_ops);

-- Index rebuilds, which walk the owning modules' ports.
create table search.reindex_jobs (
  id uuid primary key,
  state text not null check (state in ('queued', 'running', 'completed', 'failed')),
  -- Restricts the rebuild to one entity type; null rebuilds all three.
  type text check (type in ('video', 'channel', 'playlist')),
  -- Rebuild only documents whose source changed after this time.
  since timestamptz,
  documents_indexed bigint not null default 0,
  started_at timestamptz,
  -- Advanced as the rebuild progresses; a running job that stops advancing
  -- has died with its process.
  heartbeat_at timestamptz,
  completed_at timestamptz,
  failure_reason text,
  created_at timestamptz not null default now()
);

-- At most one rebuild queued or running at a time.
create unique index reindex_jobs_active_idx on search.reindex_jobs ((true))
where state in ('queued', 'running');

-- Events written in the same transaction as the change they describe, and
-- forwarded to the bus by the relay. See pkg/outbox. search publishes nothing
-- today; the table is kept so the module's shape matches every other's.
create table search.outbox (
  id uuid primary key,
  subject text not null,
  payload bytea not null,
  header jsonb not null default '{}',
  occurred_at timestamptz not null
);

-- Events this module has already handled, so a redelivery is dropped.
create table search.processed_events (
  event_id uuid not null,
  consumer text not null,
  processed_at timestamptz not null default now(),
  primary key (event_id, consumer)
);
