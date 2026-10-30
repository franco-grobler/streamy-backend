-- Add new schema named "transcode"
CREATE SCHEMA IF NOT EXISTS "transcode";
-- Create "deleted_videos" table
CREATE TABLE "transcode"."deleted_videos" ("video_id" uuid NOT NULL, "deleted_at" timestamptz NOT NULL DEFAULT now(), "purged_at" timestamptz NULL, PRIMARY KEY ("video_id"));
-- Create index "deleted_videos_unpurged" to table: "deleted_videos"
CREATE INDEX "deleted_videos_unpurged" ON "transcode"."deleted_videos" ("deleted_at") WHERE (purged_at IS NULL);
-- Create "jobs" table
CREATE TABLE "transcode"."jobs" ("id" uuid NOT NULL, "video_id" uuid NOT NULL, "channel_id" uuid NULL, "source_key" text NOT NULL, "profiles" text[] NOT NULL, "state" text NOT NULL DEFAULT 'queued', "progress" real NOT NULL DEFAULT 0, "attempts" integer NOT NULL DEFAULT 0, "max_attempts" integer NOT NULL, "worker_id" text NULL, "lease_expires_at" timestamptz NULL, "not_before" timestamptz NOT NULL DEFAULT now(), "failure_reason" text NULL, "probe" jsonb NULL, "trace_header" jsonb NOT NULL DEFAULT '{}', "hls_manifest_key" text NULL, "dash_manifest_key" text NULL, "queued_at" timestamptz NOT NULL DEFAULT now(), "leased_at" timestamptz NULL, "started_at" timestamptz NULL, "completed_at" timestamptz NULL, "created_at" timestamptz NOT NULL DEFAULT now(), "updated_at" timestamptz NOT NULL DEFAULT now(), PRIMARY KEY ("id"), CONSTRAINT "jobs_state_check" CHECK (state = ANY (ARRAY['queued'::text, 'leased'::text, 'probing'::text, 'encoding'::text, 'packaging'::text, 'completed'::text, 'failed'::text])));
-- Create index "jobs_leases" to table: "jobs"
CREATE INDEX "jobs_leases" ON "transcode"."jobs" ("lease_expires_at") WHERE (state = ANY (ARRAY['leased'::text, 'probing'::text, 'encoding'::text, 'packaging'::text]));
-- Create index "jobs_one_live_per_video" to table: "jobs"
CREATE UNIQUE INDEX "jobs_one_live_per_video" ON "transcode"."jobs" ("video_id") WHERE (state <> ALL (ARRAY['completed'::text, 'failed'::text]));
-- Create index "jobs_queue" to table: "jobs"
CREATE INDEX "jobs_queue" ON "transcode"."jobs" ("not_before") WHERE (state = 'queued'::text);
-- Create index "jobs_video" to table: "jobs"
CREATE INDEX "jobs_video" ON "transcode"."jobs" ("video_id", "created_at" DESC);
-- Create "outbox" table
CREATE TABLE "transcode"."outbox" ("id" uuid NOT NULL, "subject" text NOT NULL, "payload" bytea NOT NULL, "header" jsonb NOT NULL DEFAULT '{}', "occurred_at" timestamptz NOT NULL, PRIMARY KEY ("id"));
-- Create "processed_events" table
CREATE TABLE "transcode"."processed_events" ("event_id" uuid NOT NULL, "consumer" text NOT NULL, "processed_at" timestamptz NOT NULL DEFAULT now(), PRIMARY KEY ("event_id", "consumer"));
-- Create "renditions" table
CREATE TABLE "transcode"."renditions" ("id" uuid NOT NULL, "job_id" uuid NOT NULL, "profile" text NOT NULL, "width" integer NOT NULL, "height" integer NOT NULL, "bitrate_bps" bigint NOT NULL, "video_codec" text NOT NULL, "audio_codec" text NOT NULL DEFAULT '', "codecs" text NOT NULL, "object_key" text NOT NULL, "duration_seconds" double precision NOT NULL, "size_bytes" bigint NOT NULL, "created_at" timestamptz NOT NULL DEFAULT now(), PRIMARY KEY ("id"), CONSTRAINT "renditions_job_id_profile_key" UNIQUE ("job_id", "profile"), CONSTRAINT "renditions_job_id_fkey" FOREIGN KEY ("job_id") REFERENCES "transcode"."jobs" ("id") ON UPDATE NO ACTION ON DELETE CASCADE);
-- Create "tasks" table
CREATE TABLE "transcode"."tasks" ("id" uuid NOT NULL, "job_id" uuid NOT NULL, "profile" text NOT NULL, "state" text NOT NULL DEFAULT 'pending', "progress" real NOT NULL DEFAULT 0, "attempts" integer NOT NULL DEFAULT 0, "failure_reason" text NULL, "started_at" timestamptz NULL, "completed_at" timestamptz NULL, PRIMARY KEY ("id"), CONSTRAINT "tasks_job_id_profile_key" UNIQUE ("job_id", "profile"), CONSTRAINT "tasks_job_id_fkey" FOREIGN KEY ("job_id") REFERENCES "transcode"."jobs" ("id") ON UPDATE NO ACTION ON DELETE CASCADE, CONSTRAINT "tasks_state_check" CHECK (state = ANY (ARRAY['pending'::text, 'running'::text, 'completed'::text, 'failed'::text])));
