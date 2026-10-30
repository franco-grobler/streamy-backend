-- Add new schema named "feed"
CREATE SCHEMA IF NOT EXISTS "feed";
-- Create "outbox" table
CREATE TABLE "feed"."outbox" ("id" uuid NOT NULL, "subject" text NOT NULL, "payload" bytea NOT NULL, "header" jsonb NOT NULL DEFAULT '{}', "occurred_at" timestamptz NOT NULL, PRIMARY KEY ("id"));
-- Create "pages" table
CREATE TABLE "feed"."pages" ("key" text NOT NULL, "surface" text NOT NULL, "viewer_id" uuid NULL, "video_ids" uuid[] NOT NULL, "channel_ids" uuid[] NOT NULL, "page" jsonb NOT NULL, "created_at" timestamptz NOT NULL, PRIMARY KEY ("key"));
-- Create index "pages_channels" to table: "pages"
CREATE INDEX "pages_channels" ON "feed"."pages" USING gin ("channel_ids");
-- Create index "pages_created" to table: "pages"
CREATE INDEX "pages_created" ON "feed"."pages" ("created_at");
-- Create index "pages_videos" to table: "pages"
CREATE INDEX "pages_videos" ON "feed"."pages" USING gin ("video_ids");
-- Create index "pages_viewer" to table: "pages"
CREATE INDEX "pages_viewer" ON "feed"."pages" ("viewer_id");
-- Create "processed_events" table
CREATE TABLE "feed"."processed_events" ("event_id" uuid NOT NULL, "consumer" text NOT NULL, "processed_at" timestamptz NOT NULL DEFAULT now(), PRIMARY KEY ("event_id", "consumer"));
