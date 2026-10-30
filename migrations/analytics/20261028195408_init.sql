-- Add new schema named "analytics"
-- migrate.Apply creates the schema before running the first migration, to
-- hold its revision table, so this must tolerate it existing.
CREATE SCHEMA IF NOT EXISTS "analytics";
-- Create "channel_daily" table
CREATE TABLE "analytics"."channel_daily" ("channel_id" uuid NOT NULL, "day" date NOT NULL, "subscribers_gained" bigint NOT NULL DEFAULT 0, "subscribers_lost" bigint NOT NULL DEFAULT 0, PRIMARY KEY ("channel_id", "day"));
-- Create "channel_hourly" table
CREATE TABLE "analytics"."channel_hourly" ("channel_id" uuid NOT NULL, "hour" timestamptz NOT NULL, "subscribers_gained" bigint NOT NULL DEFAULT 0, "subscribers_lost" bigint NOT NULL DEFAULT 0, PRIMARY KEY ("channel_id", "hour"));
-- Create "demographic_daily" table
CREATE TABLE "analytics"."demographic_daily" ("video_id" uuid NOT NULL, "day" date NOT NULL, "dimension" text NOT NULL, "value" text NOT NULL, "views" bigint NOT NULL, PRIMARY KEY ("video_id", "day", "dimension", "value"));
-- Create "outbox" table
CREATE TABLE "analytics"."outbox" ("id" uuid NOT NULL, "subject" text NOT NULL, "payload" bytea NOT NULL, "header" jsonb NOT NULL DEFAULT '{}', "occurred_at" timestamptz NOT NULL, PRIMARY KEY ("id"));
-- Create "processed_events" table
CREATE TABLE "analytics"."processed_events" ("event_id" uuid NOT NULL, "consumer" text NOT NULL, "processed_at" timestamptz NOT NULL DEFAULT now(), PRIMARY KEY ("event_id", "consumer"));
-- Create "raw_events" table
CREATE TABLE "analytics"."raw_events" ("event_id" uuid NOT NULL, "seq" integer NOT NULL, "kind" text NOT NULL, "occurred_at" timestamptz NOT NULL, "received_at" timestamptz NOT NULL, "video_id" uuid NULL, "channel_id" uuid NULL, "user_id" uuid NULL, "session_id" uuid NULL, "client_id" text NULL, "label" text NULL, "device" text NULL, "position_seconds" double precision NULL, "playing" boolean NULL, "likes" smallint NULL, "dislikes" smallint NULL, "amount" integer NULL, PRIMARY KEY ("event_id", "seq", "occurred_at")) PARTITION BY RANGE ("occurred_at");
-- Create index "raw_events_session_idx" to table: "raw_events"
CREATE INDEX "raw_events_session_idx" ON "analytics"."raw_events" ("session_id") WHERE (kind = 'session'::text);
-- Create index "raw_events_user_idx" to table: "raw_events"
CREATE INDEX "raw_events_user_idx" ON "analytics"."raw_events" ("user_id") WHERE (user_id IS NOT NULL);
-- Create index "raw_events_window_idx" to table: "raw_events"
CREATE INDEX "raw_events_window_idx" ON "analytics"."raw_events" ("occurred_at", "kind");
-- Create "realtime_views" table
CREATE TABLE "analytics"."realtime_views" ("video_id" uuid NOT NULL, "bucket" timestamptz NOT NULL, "channel_id" uuid NULL, "views" bigint NOT NULL DEFAULT 0, "watch_seconds" bigint NOT NULL DEFAULT 0, "updated_at" timestamptz NOT NULL, PRIMARY KEY ("video_id", "bucket"));
-- Create index "realtime_views_channel_idx" to table: "realtime_views"
CREATE INDEX "realtime_views_channel_idx" ON "analytics"."realtime_views" ("channel_id", "bucket");
-- Create "retention_daily" table
CREATE TABLE "analytics"."retention_daily" ("video_id" uuid NOT NULL, "day" date NOT NULL, "bucket" smallint NOT NULL, "sessions" bigint NOT NULL, PRIMARY KEY ("video_id", "day", "bucket"));
-- Create "rollup_windows" table
CREATE TABLE "analytics"."rollup_windows" ("kind" text NOT NULL, "window_start" timestamptz NOT NULL, "version" bigint NOT NULL DEFAULT 0, "rolled_version" bigint NOT NULL DEFAULT 0, "dirtied_at" timestamptz NULL, "lease_until" timestamptz NULL, "rolled_at" timestamptz NULL, PRIMARY KEY ("kind", "window_start"), CONSTRAINT "rollup_windows_kind_check" CHECK (kind = ANY (ARRAY['hour'::text, 'day'::text])));
-- Create index "rollup_windows_dirty_idx" to table: "rollup_windows"
CREATE INDEX "rollup_windows_dirty_idx" ON "analytics"."rollup_windows" ("window_start") WHERE (version > rolled_version);
-- Create "traffic_daily" table
CREATE TABLE "analytics"."traffic_daily" ("video_id" uuid NOT NULL, "day" date NOT NULL, "source" text NOT NULL, "views" bigint NOT NULL, PRIMARY KEY ("video_id", "day", "source"));
-- Create "video_daily" table
CREATE TABLE "analytics"."video_daily" ("video_id" uuid NOT NULL, "day" date NOT NULL, "channel_id" uuid NULL, "views" bigint NOT NULL DEFAULT 0, "watch_seconds" double precision NOT NULL DEFAULT 0, "likes" bigint NOT NULL DEFAULT 0, "dislikes" bigint NOT NULL DEFAULT 0, "comments" bigint NOT NULL DEFAULT 0, "impressions" bigint NOT NULL DEFAULT 0, "clicks" bigint NOT NULL DEFAULT 0, "shares" bigint NOT NULL DEFAULT 0, "sessions" bigint NOT NULL DEFAULT 0, PRIMARY KEY ("video_id", "day"));
-- Create index "video_daily_channel_idx" to table: "video_daily"
CREATE INDEX "video_daily_channel_idx" ON "analytics"."video_daily" ("channel_id", "day");
-- Create "video_hourly" table
CREATE TABLE "analytics"."video_hourly" ("video_id" uuid NOT NULL, "hour" timestamptz NOT NULL, "channel_id" uuid NULL, "views" bigint NOT NULL DEFAULT 0, "watch_seconds" double precision NOT NULL DEFAULT 0, "likes" bigint NOT NULL DEFAULT 0, "dislikes" bigint NOT NULL DEFAULT 0, "comments" bigint NOT NULL DEFAULT 0, "impressions" bigint NOT NULL DEFAULT 0, "clicks" bigint NOT NULL DEFAULT 0, "shares" bigint NOT NULL DEFAULT 0, PRIMARY KEY ("video_id", "hour"));
-- Create index "video_hourly_channel_idx" to table: "video_hourly"
CREATE INDEX "video_hourly_channel_idx" ON "analytics"."video_hourly" ("channel_id", "hour");
-- Create "videos" table
CREATE TABLE "analytics"."videos" ("video_id" uuid NOT NULL, "channel_id" uuid NOT NULL, "duration_seconds" integer NOT NULL DEFAULT 0, "published_at" timestamptz NULL, "deleted_at" timestamptz NULL, "event_at" timestamptz NOT NULL, PRIMARY KEY ("video_id"));
-- Create index "videos_channel_idx" to table: "videos"
CREATE INDEX "videos_channel_idx" ON "analytics"."videos" ("channel_id");
