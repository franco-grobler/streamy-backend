-- Add new schema named "playback"
CREATE SCHEMA IF NOT EXISTS "playback";
-- Create "outbox" table
CREATE TABLE "playback"."outbox" ("id" uuid NOT NULL, "subject" text NOT NULL, "payload" bytea NOT NULL, "header" jsonb NOT NULL DEFAULT '{}', "occurred_at" timestamptz NOT NULL, PRIMARY KEY ("id"));
-- Create "processed_events" table
CREATE TABLE "playback"."processed_events" ("event_id" uuid NOT NULL, "consumer" text NOT NULL, "processed_at" timestamptz NOT NULL DEFAULT now(), PRIMARY KEY ("event_id", "consumer"));
-- Create "recent_views" table
CREATE TABLE "playback"."recent_views" ("viewer_key" text NOT NULL, "video_id" uuid NOT NULL, "recorded_at" timestamptz NOT NULL, PRIMARY KEY ("viewer_key", "video_id"));
-- Create index "recent_views_video" to table: "recent_views"
CREATE INDEX "recent_views_video" ON "playback"."recent_views" ("video_id");
-- Create "resume_positions" table
CREATE TABLE "playback"."resume_positions" ("viewer_id" uuid NOT NULL, "video_id" uuid NOT NULL, "position_seconds" double precision NOT NULL, "updated_at" timestamptz NOT NULL, PRIMARY KEY ("viewer_id", "video_id"));
-- Create index "resume_positions_video" to table: "resume_positions"
CREATE INDEX "resume_positions_video" ON "playback"."resume_positions" ("video_id");
-- Create "sessions" table
CREATE TABLE "playback"."sessions" ("id" uuid NOT NULL, "video_id" uuid NOT NULL, "channel_id" uuid NULL, "viewer_id" uuid NULL, "client_id" text NULL, "device" text NOT NULL DEFAULT 'other', "started_at" timestamptz NOT NULL, "last_heartbeat_at" timestamptz NULL, "ended_at" timestamptz NULL, "position_seconds" double precision NOT NULL DEFAULT 0, "watched_seconds" double precision NOT NULL DEFAULT 0, "buffering_seconds" double precision NOT NULL DEFAULT 0, "view_threshold_seconds" double precision NOT NULL, "view_recorded" boolean NOT NULL DEFAULT false, "updated_at" timestamptz NOT NULL DEFAULT now(), PRIMARY KEY ("id"));
-- Create index "sessions_open" to table: "sessions"
CREATE INDEX "sessions_open" ON "playback"."sessions" ("last_heartbeat_at") WHERE (ended_at IS NULL);
-- Create index "sessions_video" to table: "sessions"
CREATE INDEX "sessions_video" ON "playback"."sessions" ("video_id");
-- Create index "sessions_viewer" to table: "sessions"
CREATE INDEX "sessions_viewer" ON "playback"."sessions" ("viewer_id") WHERE (viewer_id IS NOT NULL);
-- Create "video_visibility" table
CREATE TABLE "playback"."video_visibility" ("video_id" uuid NOT NULL, "changed_at" timestamptz NOT NULL, PRIMARY KEY ("video_id"));
