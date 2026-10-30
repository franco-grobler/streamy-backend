-- Add new schema named "engagement". IF NOT EXISTS because pkg/migrate creates it
-- first, to hold the revision table.
CREATE SCHEMA IF NOT EXISTS "engagement";
-- Create "channel_counters" table
CREATE TABLE "engagement"."channel_counters" ("channel_id" uuid NOT NULL, "subscribers" bigint NOT NULL DEFAULT 0, "views" bigint NOT NULL DEFAULT 0, PRIMARY KEY ("channel_id"));
-- Create "deleted_videos" table
CREATE TABLE "engagement"."deleted_videos" ("video_id" uuid NOT NULL, "deleted_at" timestamptz NOT NULL DEFAULT now(), PRIMARY KEY ("video_id"));
-- Create "erased_users" table
CREATE TABLE "engagement"."erased_users" ("user_id" uuid NOT NULL, "erased_at" timestamptz NOT NULL DEFAULT now(), PRIMARY KEY ("user_id"));
-- Create "history" table
CREATE TABLE "engagement"."history" ("viewer_id" uuid NOT NULL, "video_id" uuid NOT NULL, "watched_at" timestamptz NOT NULL, PRIMARY KEY ("viewer_id", "video_id"));
-- Create index "history_expiry" to table: "history"
CREATE INDEX "history_expiry" ON "engagement"."history" ("watched_at");
-- Create index "history_recent" to table: "history"
CREATE INDEX "history_recent" ON "engagement"."history" ("viewer_id", "watched_at" DESC, "video_id" DESC);
-- Create index "history_video" to table: "history"
CREATE INDEX "history_video" ON "engagement"."history" ("video_id");
-- Create "history_settings" table
CREATE TABLE "engagement"."history_settings" ("viewer_id" uuid NOT NULL, "paused" boolean NOT NULL DEFAULT false, "cleared_at" timestamptz NULL, "updated_at" timestamptz NOT NULL DEFAULT now(), PRIMARY KEY ("viewer_id"));
-- Create "outbox" table
CREATE TABLE "engagement"."outbox" ("id" uuid NOT NULL, "subject" text NOT NULL, "payload" bytea NOT NULL, "header" jsonb NOT NULL DEFAULT '{}', "occurred_at" timestamptz NOT NULL, PRIMARY KEY ("id"));
-- Create "processed_events" table
CREATE TABLE "engagement"."processed_events" ("event_id" uuid NOT NULL, "consumer" text NOT NULL, "processed_at" timestamptz NOT NULL DEFAULT now(), PRIMARY KEY ("event_id", "consumer"));
-- Create index "processed_events_age" to table: "processed_events"
CREATE INDEX "processed_events_age" ON "engagement"."processed_events" ("processed_at");
-- Create "ratings" table
CREATE TABLE "engagement"."ratings" ("viewer_id" uuid NOT NULL, "video_id" uuid NOT NULL, "rating" text NOT NULL, "updated_at" timestamptz NOT NULL DEFAULT now(), PRIMARY KEY ("viewer_id", "video_id"), CONSTRAINT "ratings_rating_check" CHECK (rating = ANY (ARRAY['like'::text, 'dislike'::text])));
-- Create index "ratings_video" to table: "ratings"
CREATE INDEX "ratings_video" ON "engagement"."ratings" ("video_id");
-- Create "subscriptions" table
CREATE TABLE "engagement"."subscriptions" ("id" uuid NOT NULL, "channel_id" uuid NOT NULL, "subscriber_id" uuid NOT NULL, "created_at" timestamptz NOT NULL DEFAULT now(), PRIMARY KEY ("id"), CONSTRAINT "subscriptions_pair" UNIQUE ("channel_id", "subscriber_id"));
-- Create index "subscriptions_by_subscriber" to table: "subscriptions"
CREATE INDEX "subscriptions_by_subscriber" ON "engagement"."subscriptions" ("subscriber_id", "created_at" DESC, "id" DESC);
-- Create "video_counters" table
CREATE TABLE "engagement"."video_counters" ("video_id" uuid NOT NULL, "views" bigint NOT NULL DEFAULT 0, "likes" bigint NOT NULL DEFAULT 0, "dislikes" bigint NOT NULL DEFAULT 0, PRIMARY KEY ("video_id"));
