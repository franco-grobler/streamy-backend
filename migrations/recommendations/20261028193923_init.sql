-- Add new schema named "recommendation"
CREATE SCHEMA IF NOT EXISTS "recommendation";
-- Create "processed_events" table
CREATE TABLE "recommendation"."processed_events" ("event_id" uuid NOT NULL, "consumer" text NOT NULL, "processed_at" timestamptz NOT NULL DEFAULT now(), PRIMARY KEY ("event_id", "consumer"));
-- Create "suppressions" table
CREATE TABLE "recommendation"."suppressions" ("viewer_id" uuid NOT NULL, "kind" text NOT NULL, "target_id" uuid NOT NULL, "created_at" timestamptz NOT NULL DEFAULT now(), PRIMARY KEY ("viewer_id", "kind", "target_id"), CONSTRAINT "suppressions_kind" CHECK (kind = ANY (ARRAY['video'::text, 'channel'::text])));
-- Create index "suppressions_target" to table: "suppressions"
CREATE INDEX "suppressions_target" ON "recommendation"."suppressions" ("target_id");
-- Create "deleted_videos" table
CREATE TABLE "recommendation"."deleted_videos" ("video_id" uuid NOT NULL, "deleted_at" timestamptz NOT NULL, PRIMARY KEY ("video_id"));
-- Create "items" table
CREATE TABLE "recommendation"."items" ("video_id" uuid NOT NULL, "channel_id" uuid NULL, "category_id" uuid NULL, "duration_seconds" integer NOT NULL DEFAULT 0, "published_at" timestamptz NULL, "visibility" text NOT NULL DEFAULT 'public', "in_pool" boolean NULL GENERATED ALWAYS AS ((published_at IS NOT NULL) AND (visibility = 'public'::text)) STORED, "views" bigint NOT NULL DEFAULT 0, "likes" bigint NOT NULL DEFAULT 0, "dislikes" bigint NOT NULL DEFAULT 0, "velocity" real NOT NULL DEFAULT 0, "metadata_at" timestamptz NULL, "visibility_at" timestamptz NULL, "updated_at" timestamptz NOT NULL DEFAULT now(), PRIMARY KEY ("video_id"));
-- Create index "items_pool_category" to table: "items"
CREATE INDEX "items_pool_category" ON "recommendation"."items" ("category_id", "published_at" DESC) WHERE in_pool;
-- Create index "items_pool_channel" to table: "items"
CREATE INDEX "items_pool_channel" ON "recommendation"."items" ("channel_id", "published_at" DESC) WHERE in_pool;
-- Create index "items_pool_recent" to table: "items"
CREATE INDEX "items_pool_recent" ON "recommendation"."items" ("published_at" DESC, "video_id" DESC) WHERE in_pool;
-- Create "jobs" table
CREATE TABLE "recommendation"."jobs" ("id" uuid NOT NULL, "job" text NOT NULL, "region" text NULL, "state" text NOT NULL DEFAULT 'queued', "worker_id" text NULL, "lease_expires_at" timestamptz NULL, "rows_written" bigint NULL, "failure_reason" text NULL, "queued_at" timestamptz NOT NULL DEFAULT now(), "started_at" timestamptz NULL, "completed_at" timestamptz NULL, PRIMARY KEY ("id"), CONSTRAINT "jobs_job" CHECK (job = ANY (ARRAY['trending'::text, 'covisitation'::text, 'decay'::text])), CONSTRAINT "jobs_state" CHECK (state = ANY (ARRAY['queued'::text, 'leased'::text, 'running'::text, 'completed'::text, 'failed'::text])));
-- Create index "jobs_one_active" to table: "jobs"
CREATE UNIQUE INDEX "jobs_one_active" ON "recommendation"."jobs" ("job", (COALESCE(region, ''::text))) WHERE (state = ANY (ARRAY['queued'::text, 'leased'::text, 'running'::text]));
-- Create index "jobs_queued" to table: "jobs"
CREATE INDEX "jobs_queued" ON "recommendation"."jobs" ("queued_at") WHERE (state = 'queued'::text);
-- Create "outbox" table
CREATE TABLE "recommendation"."outbox" ("id" uuid NOT NULL, "subject" text NOT NULL, "payload" bytea NOT NULL, "header" jsonb NOT NULL DEFAULT '{}', "occurred_at" timestamptz NOT NULL, PRIMARY KEY ("id"));
-- Create "covisitation" table
CREATE TABLE "recommendation"."covisitation" ("video_id" uuid NOT NULL, "related_id" uuid NOT NULL, "strength" double precision NOT NULL, PRIMARY KEY ("video_id", "related_id"));
-- Create index "covisitation_related" to table: "covisitation"
CREATE INDEX "covisitation_related" ON "recommendation"."covisitation" ("related_id");
-- Create "ratings" table
CREATE TABLE "recommendation"."ratings" ("viewer_id" uuid NOT NULL, "video_id" uuid NOT NULL, "rating" text NOT NULL, "rated_at" timestamptz NOT NULL, PRIMARY KEY ("viewer_id", "video_id"));
-- Create index "ratings_recent" to table: "ratings"
CREATE INDEX "ratings_recent" ON "recommendation"."ratings" ("rated_at") WHERE (rating = 'like'::text);
-- Create index "ratings_video" to table: "ratings"
CREATE INDEX "ratings_video" ON "recommendation"."ratings" ("video_id");
-- Create "affinities" table
CREATE TABLE "recommendation"."affinities" ("viewer_id" uuid NOT NULL, "kind" text NOT NULL, "target_id" uuid NOT NULL, "weight" double precision NOT NULL, "ref_at" timestamptz NOT NULL, "last_seen_at" timestamptz NOT NULL, PRIMARY KEY ("viewer_id", "kind", "target_id"), CONSTRAINT "affinities_kind" CHECK (kind = ANY (ARRAY['category'::text, 'channel'::text])));
-- Create "subscriptions" table
CREATE TABLE "recommendation"."subscriptions" ("viewer_id" uuid NOT NULL, "channel_id" uuid NOT NULL, "active" boolean NOT NULL, "changed_at" timestamptz NOT NULL, PRIMARY KEY ("viewer_id", "channel_id"));
-- Create index "subscriptions_channel" to table: "subscriptions"
CREATE INDEX "subscriptions_channel" ON "recommendation"."subscriptions" ("channel_id");
-- Create "profiles" table
CREATE TABLE "recommendation"."profiles" ("name" text NOT NULL, "description" text NOT NULL DEFAULT '', "recency" double precision NOT NULL, "popularity" double precision NOT NULL, "affinity" double precision NOT NULL, "covisitation" double precision NOT NULL, "diversity_penalty" double precision NOT NULL, "candidate_pool_size" integer NOT NULL, "active" boolean NOT NULL DEFAULT false, "created_at" timestamptz NOT NULL DEFAULT now(), "updated_at" timestamptz NOT NULL DEFAULT now(), PRIMARY KEY ("name"));
-- Create index "profiles_one_active" to table: "profiles"
CREATE UNIQUE INDEX "profiles_one_active" ON "recommendation"."profiles" ("active") WHERE active;
-- Create "views" table
CREATE TABLE "recommendation"."views" ("event_id" uuid NOT NULL, "viewer_key" text NOT NULL, "viewer_id" uuid NULL, "video_id" uuid NOT NULL, "viewed_at" timestamptz NOT NULL, PRIMARY KEY ("event_id"));
-- Create index "views_recent" to table: "views"
CREATE INDEX "views_recent" ON "recommendation"."views" ("viewed_at");
-- Create index "views_video" to table: "views"
CREATE INDEX "views_video" ON "recommendation"."views" ("video_id", "viewed_at");
-- Create index "views_viewer" to table: "views"
CREATE INDEX "views_viewer" ON "recommendation"."views" ("viewer_key", "viewed_at");
-- Create "trending_snapshots" table
CREATE TABLE "recommendation"."trending_snapshots" ("region" text NOT NULL, "category_id" uuid NOT NULL, "computed_at" timestamptz NOT NULL, PRIMARY KEY ("region", "category_id"));
-- Create "viewers" table
CREATE TABLE "recommendation"."viewers" ("viewer_id" uuid NOT NULL, "region" text NULL, "reset_at" timestamptz NULL, "updated_at" timestamptz NOT NULL DEFAULT now(), PRIMARY KEY ("viewer_id"));
-- Create "trending" table
CREATE TABLE "recommendation"."trending" ("region" text NOT NULL, "category_id" uuid NOT NULL, "rank" integer NOT NULL, "video_id" uuid NOT NULL, "score" double precision NOT NULL, "velocity" double precision NOT NULL, PRIMARY KEY ("region", "category_id", "rank"), CONSTRAINT "trending_region_category_id_fkey" FOREIGN KEY ("region", "category_id") REFERENCES "recommendation"."trending_snapshots" ("region", "category_id") ON UPDATE NO ACTION ON DELETE CASCADE);
-- Create index "trending_video" to table: "trending"
CREATE INDEX "trending_video" ON "recommendation"."trending" ("video_id");
