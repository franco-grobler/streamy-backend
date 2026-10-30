-- Schema owned by the notifications module: bell levels, the inbox, delivery
-- preferences, registered devices and fan-out. See docs/design/notifications.md.
create schema if not exists notification;

-- The inbox. One row per recipient per thing that happened, and the largest
-- table in the platform by row count because of fan-out amplification.
-- Partitioned by recipient, so that every inbox read touches one partition;
-- the partitions themselves are created by a hand-written migration, because
-- Atlas does not model PARTITION OF. recipient_id, subject_id and the other
-- references are bare UUIDs: the entities belong to other modules.
create table notification.notifications (
  -- A UUIDv7, so the inbox orders by it.
  id uuid not null,
  recipient_id uuid not null,
  kind text not null check (
    kind in (
      'video-published', 'comment-reply', 'comment-on-video',
      'comment-flagged', 'transcode-failed', 'new-subscriber'
    )
  ),
  -- What the notification is about: the video, comment, job or subscriber,
  -- per kind. Unique with the recipient and kind, so a redelivered event or a
  -- lost fan-out cursor cannot write a second row.
  subject_id uuid not null,
  video_id uuid,
  channel_id uuid,
  comment_id uuid,
  -- Text the event carried, such as a failed encode's reason.
  body text,
  -- The fan-out job that wrote the row, null for a single notification.
  fanout_job_id uuid,
  read_at timestamptz,
  created_at timestamptz not null default now(),
  primary key (recipient_id, id),
  constraint notifications_subject_key unique (recipient_id, kind, subject_id)
) partition by hash (recipient_id);

-- The unread filter of the inbox.
create index notifications_unread_idx on notification.notifications (
  recipient_id, id
) where read_at is null;

-- video.deleted removes every notification about the video.
create index notifications_video_idx on notification.notifications (video_id)
where video_id is not null;

-- The rolling retention sweep.
create index notifications_created_idx on notification.notifications (
  created_at
);

-- The badge count, maintained in the transaction that changes the inbox so
-- that the most polled endpoint never counts the largest table.
create table notification.unread_counts (
  user_id uuid primary key,
  count bigint not null default 0 check (count >= 0)
);

-- A viewer's bell level for a channel. engagement owns the subscription; this
-- holds only the level, and a missing row means the viewer's default.
create table notification.subscriptions (
  channel_id uuid not null,
  user_id uuid not null,
  level text not null check (level in ('all', 'personalised', 'none')),
  -- When the level was last set, so a stale unsubscribe cannot drop a level
  -- chosen after it.
  updated_at timestamptz not null default now(),
  primary key (channel_id, user_id)
);

-- profile.deleted drops a viewer's levels across channels.
create index subscriptions_user_idx on notification.subscriptions (user_id);

-- Global preferences; a missing row means the defaults.
create table notification.preferences (
  user_id uuid primary key,
  default_level text not null default 'personalised' check (
    default_level in ('all', 'personalised', 'none')
  ),
  -- Per-kind opt-out: a kind mapped to false is not delivered.
  kinds jsonb not null default '{}',
  push boolean not null default true,
  email boolean not null default false,
  -- Local times of day, HH:MM, interpreted in time_zone.
  quiet_hours_start text,
  quiet_hours_end text,
  time_zone text,
  updated_at timestamptz not null default now()
);

-- A registered push endpoint. A token names one device, so registering it
-- again, even for another user, moves it rather than duplicating it.
create table notification.devices (
  id uuid primary key,
  user_id uuid not null,
  platform text not null check (platform in ('ios', 'android', 'web')),
  token text not null unique,
  name text,
  registered_at timestamptz not null default now(),
  last_delivery_at timestamptz
);

create index devices_user_idx on notification.devices (user_id);

-- A publication being fanned out: a leased job with a persisted cursor over
-- engagement.GetSubscriberIDs. Unique on the video, so a redelivered
-- video.published finds the job and stops.
create table notification.fanout_jobs (
  id uuid primary key,
  video_id uuid not null unique,
  channel_id uuid not null,
  category_id uuid,
  state text not null default 'pending' check (
    state in ('pending', 'running', 'completed', 'cancelled')
  ),
  -- The opaque cursor of the next page; empty before the first.
  cursor text not null default '',
  lease_owner text,
  lease_expires_at timestamptz,
  -- How often the job has been leased; more than once is a resumption.
  leases int not null default 0,
  pages int not null default 0,
  recipients bigint not null default 0,
  filtered bigint not null default 0,
  -- When the publication happened, which fanout.duration is measured from.
  occurred_at timestamptz not null,
  created_at timestamptz not null default now(),
  completed_at timestamptz
);

-- Workers claim the oldest runnable job.
create index fanout_jobs_runnable_idx on notification.fanout_jobs (
  created_at
) where state in ('pending', 'running');

-- A queued push. Queued in the transaction that writes the notification and
-- sent by a separate worker, so a failing push provider cannot stall the
-- inbox.
create table notification.delivery_attempts (
  notification_id uuid not null,
  device_id uuid not null,
  recipient_id uuid not null,
  state text not null default 'queued' check (
    state in ('queued', 'sent', 'failed')
  ),
  attempts int not null default 0,
  last_error text,
  next_attempt_at timestamptz not null default now(),
  created_at timestamptz not null default now(),
  updated_at timestamptz not null default now(),
  primary key (notification_id, device_id)
);

create index delivery_attempts_due_idx on notification.delivery_attempts (
  next_attempt_at
) where state = 'queued';

create index delivery_attempts_recipient_idx
on notification.delivery_attempts (recipient_id);

create index delivery_attempts_device_idx on notification.delivery_attempts (
  device_id
);

-- Events written in the same transaction as the change they describe, and
-- forwarded to the bus by the relay. See pkg/outbox.
create table notification.outbox (
  id uuid primary key,
  subject text not null,
  payload bytea not null,
  header jsonb not null default '{}',
  occurred_at timestamptz not null
);

-- Events this module has already handled, so a redelivery is dropped.
create table notification.processed_events (
  event_id uuid not null,
  consumer text not null,
  processed_at timestamptz not null default now(),
  primary key (event_id, consumer)
);
