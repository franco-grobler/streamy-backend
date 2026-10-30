-- Schema owned by the transcode module. See docs/design/transcode.md.
create schema if not exists transcode;

-- One video's encoding work. A worker holds a lease with an expiry rather than
-- marking the row running, so a job whose worker dies returns to the queue
-- when the lease runs out.
create table transcode.jobs (
    id uuid primary key,
    -- A bare UUID: video owns that table.
    video_id uuid not null,
    channel_id uuid,
    -- Where the source is in object storage, from upload.completed.
    source_key text not null,
    -- The ladder rungs requested. Truncated at the source resolution once the
    -- source has been probed.
    profiles text [] not null,
    state text not null default 'queued' check (
        state in (
            'queued', 'leased', 'probing', 'encoding', 'packaging',
            'completed', 'failed'
        )
    ),
    progress real not null default 0,
    attempts integer not null default 0,
    max_attempts integer not null,
    worker_id text,
    lease_expires_at timestamptz,
    -- A failed attempt is retried after a backoff, not immediately.
    not_before timestamptz not null default now(),
    failure_reason text,
    -- What the source turned out to be, once probed.
    probe jsonb,
    -- The trace context of the upload that caused the job, so the encode
    -- continues that trace.
    trace_header jsonb not null default '{}',
    hls_manifest_key text,
    dash_manifest_key text,
    -- When the job last entered the queue: the start of queue.wait.
    queued_at timestamptz not null default now(),
    leased_at timestamptz,
    started_at timestamptz,
    completed_at timestamptz,
    created_at timestamptz not null default now(),
    updated_at timestamptz not null default now()
);

-- A video has at most one live job. This is also what makes the upload
-- consumer idempotent on video identifier under concurrent delivery.
create unique index jobs_one_live_per_video on transcode.jobs (video_id)
where state not in ('completed', 'failed');

-- What a worker scans for work.
create index jobs_queue on transcode.jobs (not_before)
where state = 'queued';

-- What the reaper scans for expired leases.
create index jobs_leases on transcode.jobs (lease_expires_at)
where state in ('leased', 'probing', 'encoding', 'packaging');

-- A video's jobs, newest first, for GetJobStatus and GetRenditions.
create index jobs_video on transcode.jobs (video_id, created_at desc);

-- One rendition within a job: the unit that is retried. A task that
-- succeeded is not redone when a later rung fails and the job is re-leased.
create table transcode.tasks (
    id uuid primary key,
    job_id uuid not null references transcode.jobs (id) on delete cascade,
    profile text not null,
    state text not null default 'pending' check (
        state in ('pending', 'running', 'completed', 'failed')
    ),
    progress real not null default 0,
    attempts integer not null default 0,
    failure_reason text,
    started_at timestamptz,
    completed_at timestamptz,
    unique (job_id, profile)
);

-- A finished variant, and where it landed in object storage.
create table transcode.renditions (
    id uuid primary key,
    job_id uuid not null references transcode.jobs (id) on delete cascade,
    profile text not null,
    width integer not null,
    height integer not null,
    bitrate_bps bigint not null,
    video_codec text not null,
    audio_codec text not null default '',
    -- The RFC 6381 codecs attribute for the master playlist and the MPD.
    codecs text not null,
    -- The variant playlist; its segments sit beside it.
    object_key text not null,
    duration_seconds double precision not null,
    size_bytes bigint not null,
    created_at timestamptz not null default now(),
    unique (job_id, profile)
);

-- Videos that have been deleted. The upload consumer refuses to start a job
-- for one, since delivery is unordered, and the purge sweep deletes their
-- objects once no worker can still be writing them.
create table transcode.deleted_videos (
    video_id uuid primary key,
    deleted_at timestamptz not null default now(),
    purged_at timestamptz
);

create index deleted_videos_unpurged on transcode.deleted_videos (deleted_at)
where purged_at is null;

-- Events written in the same transaction as the change they describe, and
-- forwarded to the bus by the relay. See pkg/outbox.
create table transcode.outbox (
    id uuid primary key,
    subject text not null,
    payload bytea not null,
    header jsonb not null default '{}',
    occurred_at timestamptz not null
);

-- Events this module has already handled, so a redelivery is dropped.
create table transcode.processed_events (
    event_id uuid not null,
    consumer text not null,
    processed_at timestamptz not null default now(),
    primary key (event_id, consumer)
);
