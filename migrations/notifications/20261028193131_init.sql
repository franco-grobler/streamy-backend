-- Add new schema named "notification"
-- migrate.Apply creates the schema before running the first migration, to
-- hold its revision table, so this must tolerate it existing.
CREATE SCHEMA IF NOT EXISTS "notification";
-- Create "delivery_attempts" table
CREATE TABLE "notification"."delivery_attempts" ("notification_id" uuid NOT NULL, "device_id" uuid NOT NULL, "recipient_id" uuid NOT NULL, "state" text NOT NULL DEFAULT 'queued', "attempts" integer NOT NULL DEFAULT 0, "last_error" text NULL, "next_attempt_at" timestamptz NOT NULL DEFAULT now(), "created_at" timestamptz NOT NULL DEFAULT now(), "updated_at" timestamptz NOT NULL DEFAULT now(), PRIMARY KEY ("notification_id", "device_id"), CONSTRAINT "delivery_attempts_state_check" CHECK (state = ANY (ARRAY['queued'::text, 'sent'::text, 'failed'::text])));
-- Create index "delivery_attempts_device_idx" to table: "delivery_attempts"
CREATE INDEX "delivery_attempts_device_idx" ON "notification"."delivery_attempts" ("device_id");
-- Create index "delivery_attempts_due_idx" to table: "delivery_attempts"
CREATE INDEX "delivery_attempts_due_idx" ON "notification"."delivery_attempts" ("next_attempt_at") WHERE (state = 'queued'::text);
-- Create index "delivery_attempts_recipient_idx" to table: "delivery_attempts"
CREATE INDEX "delivery_attempts_recipient_idx" ON "notification"."delivery_attempts" ("recipient_id");
-- Create "devices" table
CREATE TABLE "notification"."devices" ("id" uuid NOT NULL, "user_id" uuid NOT NULL, "platform" text NOT NULL, "token" text NOT NULL, "name" text NULL, "registered_at" timestamptz NOT NULL DEFAULT now(), "last_delivery_at" timestamptz NULL, PRIMARY KEY ("id"), CONSTRAINT "devices_token_key" UNIQUE ("token"), CONSTRAINT "devices_platform_check" CHECK (platform = ANY (ARRAY['ios'::text, 'android'::text, 'web'::text])));
-- Create index "devices_user_idx" to table: "devices"
CREATE INDEX "devices_user_idx" ON "notification"."devices" ("user_id");
-- Create "fanout_jobs" table
CREATE TABLE "notification"."fanout_jobs" ("id" uuid NOT NULL, "video_id" uuid NOT NULL, "channel_id" uuid NOT NULL, "category_id" uuid NULL, "state" text NOT NULL DEFAULT 'pending', "cursor" text NOT NULL DEFAULT '', "lease_owner" text NULL, "lease_expires_at" timestamptz NULL, "leases" integer NOT NULL DEFAULT 0, "pages" integer NOT NULL DEFAULT 0, "recipients" bigint NOT NULL DEFAULT 0, "filtered" bigint NOT NULL DEFAULT 0, "occurred_at" timestamptz NOT NULL, "created_at" timestamptz NOT NULL DEFAULT now(), "completed_at" timestamptz NULL, PRIMARY KEY ("id"), CONSTRAINT "fanout_jobs_video_id_key" UNIQUE ("video_id"), CONSTRAINT "fanout_jobs_state_check" CHECK (state = ANY (ARRAY['pending'::text, 'running'::text, 'completed'::text, 'cancelled'::text])));
-- Create index "fanout_jobs_runnable_idx" to table: "fanout_jobs"
CREATE INDEX "fanout_jobs_runnable_idx" ON "notification"."fanout_jobs" ("created_at") WHERE (state = ANY (ARRAY['pending'::text, 'running'::text]));
-- Create "notifications" table
CREATE TABLE "notification"."notifications" ("id" uuid NOT NULL, "recipient_id" uuid NOT NULL, "kind" text NOT NULL, "subject_id" uuid NOT NULL, "video_id" uuid NULL, "channel_id" uuid NULL, "comment_id" uuid NULL, "body" text NULL, "fanout_job_id" uuid NULL, "read_at" timestamptz NULL, "created_at" timestamptz NOT NULL DEFAULT now(), PRIMARY KEY ("recipient_id", "id"), CONSTRAINT "notifications_subject_key" UNIQUE ("recipient_id", "kind", "subject_id"), CONSTRAINT "notifications_kind_check" CHECK (kind = ANY (ARRAY['video-published'::text, 'comment-reply'::text, 'comment-on-video'::text, 'comment-flagged'::text, 'transcode-failed'::text, 'new-subscriber'::text]))) PARTITION BY HASH ("recipient_id");
-- Create index "notifications_created_idx" to table: "notifications"
CREATE INDEX "notifications_created_idx" ON "notification"."notifications" ("created_at");
-- Create index "notifications_unread_idx" to table: "notifications"
CREATE INDEX "notifications_unread_idx" ON "notification"."notifications" ("recipient_id", "id") WHERE (read_at IS NULL);
-- Create index "notifications_video_idx" to table: "notifications"
CREATE INDEX "notifications_video_idx" ON "notification"."notifications" ("video_id") WHERE (video_id IS NOT NULL);
-- Create "outbox" table
CREATE TABLE "notification"."outbox" ("id" uuid NOT NULL, "subject" text NOT NULL, "payload" bytea NOT NULL, "header" jsonb NOT NULL DEFAULT '{}', "occurred_at" timestamptz NOT NULL, PRIMARY KEY ("id"));
-- Create "preferences" table
CREATE TABLE "notification"."preferences" ("user_id" uuid NOT NULL, "default_level" text NOT NULL DEFAULT 'personalised', "kinds" jsonb NOT NULL DEFAULT '{}', "push" boolean NOT NULL DEFAULT true, "email" boolean NOT NULL DEFAULT false, "quiet_hours_start" text NULL, "quiet_hours_end" text NULL, "time_zone" text NULL, "updated_at" timestamptz NOT NULL DEFAULT now(), PRIMARY KEY ("user_id"), CONSTRAINT "preferences_default_level_check" CHECK (default_level = ANY (ARRAY['all'::text, 'personalised'::text, 'none'::text])));
-- Create "processed_events" table
CREATE TABLE "notification"."processed_events" ("event_id" uuid NOT NULL, "consumer" text NOT NULL, "processed_at" timestamptz NOT NULL DEFAULT now(), PRIMARY KEY ("event_id", "consumer"));
-- Create "subscriptions" table
CREATE TABLE "notification"."subscriptions" ("channel_id" uuid NOT NULL, "user_id" uuid NOT NULL, "level" text NOT NULL, "updated_at" timestamptz NOT NULL DEFAULT now(), PRIMARY KEY ("channel_id", "user_id"), CONSTRAINT "subscriptions_level_check" CHECK (level = ANY (ARRAY['all'::text, 'personalised'::text, 'none'::text])));
-- Create index "subscriptions_user_idx" to table: "subscriptions"
CREATE INDEX "subscriptions_user_idx" ON "notification"."subscriptions" ("user_id");
-- Create "unread_counts" table
CREATE TABLE "notification"."unread_counts" ("user_id" uuid NOT NULL, "count" bigint NOT NULL DEFAULT 0, PRIMARY KEY ("user_id"), CONSTRAINT "unread_counts_count_check" CHECK (count >= 0));
