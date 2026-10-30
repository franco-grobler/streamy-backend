-- Add new schema named "video"
-- migrate.Apply creates the schema before running the first migration, to
-- hold its revision table, so this must tolerate it existing.
CREATE SCHEMA IF NOT EXISTS "video";
-- Create "categories" table
CREATE TABLE "video"."categories" ("id" uuid NOT NULL, "name" text NOT NULL, "slug" text NOT NULL, "position" integer NOT NULL, PRIMARY KEY ("id"), CONSTRAINT "categories_slug_key" UNIQUE ("slug"));
-- Create "object_deletions" table
CREATE TABLE "video"."object_deletions" ("id" uuid NOT NULL, "object_key" text NOT NULL, "multipart_id" text NULL, "attempts" integer NOT NULL DEFAULT 0, "created_at" timestamptz NOT NULL DEFAULT now(), PRIMARY KEY ("id"));
-- Create "outbox" table
CREATE TABLE "video"."outbox" ("id" uuid NOT NULL, "subject" text NOT NULL, "payload" bytea NOT NULL, "header" jsonb NOT NULL DEFAULT '{}', "occurred_at" timestamptz NOT NULL, PRIMARY KEY ("id"));
-- Create "processed_events" table
CREATE TABLE "video"."processed_events" ("event_id" uuid NOT NULL, "consumer" text NOT NULL, "processed_at" timestamptz NOT NULL DEFAULT now(), PRIMARY KEY ("event_id", "consumer"));
-- Create "videos" table
CREATE TABLE "video"."videos" ("id" uuid NOT NULL, "channel_id" uuid NOT NULL, "owner_id" uuid NOT NULL, "title" character varying(100) NOT NULL, "description" text NOT NULL DEFAULT '', "category_id" uuid NULL, "tags" text[] NOT NULL DEFAULT '{}', "status" text NOT NULL, "visibility" text NOT NULL DEFAULT 'private', "duration_seconds" integer NOT NULL DEFAULT 0, "failure_reason" text NULL, "transcode_state" text NULL, "transcode_progress" real NOT NULL DEFAULT 0, "transcode_event_at" timestamptz NULL, "publish_requested" boolean NOT NULL DEFAULT false, "scheduled_at" timestamptz NULL, "published_at" timestamptz NULL, "source_key" text NULL, "original_filename" text NOT NULL DEFAULT '', "content_type" text NOT NULL DEFAULT '', "created_at" timestamptz NOT NULL DEFAULT now(), "updated_at" timestamptz NOT NULL DEFAULT now(), PRIMARY KEY ("id"), CONSTRAINT "videos_category_id_fkey" FOREIGN KEY ("category_id") REFERENCES "video"."categories" ("id") ON UPDATE NO ACTION ON DELETE NO ACTION, CONSTRAINT "videos_status_check" CHECK (status = ANY (ARRAY['draft'::text, 'uploading'::text, 'uploaded'::text, 'processing'::text, 'ready'::text, 'published'::text, 'failed'::text, 'deleted'::text])), CONSTRAINT "videos_visibility_check" CHECK (visibility = ANY (ARRAY['public'::text, 'unlisted'::text, 'private'::text])));
-- Create index "videos_channel_idx" to table: "videos"
CREATE INDEX "videos_channel_idx" ON "video"."videos" ("channel_id", "id");
-- Create index "videos_listed_idx" to table: "videos"
CREATE INDEX "videos_listed_idx" ON "video"."videos" ("id") WHERE ((status = 'published'::text) AND (visibility = 'public'::text));
-- Create index "videos_owner_idx" to table: "videos"
CREATE INDEX "videos_owner_idx" ON "video"."videos" ("owner_id");
-- Create index "videos_scheduled_idx" to table: "videos"
CREATE INDEX "videos_scheduled_idx" ON "video"."videos" ("scheduled_at") WHERE ((status = 'ready'::text) AND publish_requested);
-- Create "captions" table
CREATE TABLE "video"."captions" ("video_id" uuid NOT NULL, "language" text NOT NULL, "label" text NOT NULL DEFAULT '', "automatic" boolean NOT NULL DEFAULT false, "object_key" text NOT NULL, "created_at" timestamptz NOT NULL DEFAULT now(), "updated_at" timestamptz NOT NULL DEFAULT now(), PRIMARY KEY ("video_id", "language"), CONSTRAINT "captions_video_id_fkey" FOREIGN KEY ("video_id") REFERENCES "video"."videos" ("id") ON UPDATE NO ACTION ON DELETE CASCADE);
-- Create "thumbnails" table
CREATE TABLE "video"."thumbnails" ("id" uuid NOT NULL, "video_id" uuid NOT NULL, "kind" text NOT NULL, "object_key" text NOT NULL, "selected" boolean NOT NULL DEFAULT false, "created_at" timestamptz NOT NULL DEFAULT now(), PRIMARY KEY ("id"), CONSTRAINT "thumbnails_video_id_object_key_key" UNIQUE ("video_id", "object_key"), CONSTRAINT "thumbnails_video_id_fkey" FOREIGN KEY ("video_id") REFERENCES "video"."videos" ("id") ON UPDATE NO ACTION ON DELETE CASCADE, CONSTRAINT "thumbnails_kind_check" CHECK (kind = ANY (ARRAY['generated'::text, 'uploaded'::text])));
-- Create index "thumbnails_selected_idx" to table: "thumbnails"
CREATE UNIQUE INDEX "thumbnails_selected_idx" ON "video"."thumbnails" ("video_id") WHERE selected;
-- Create "uploads" table
CREATE TABLE "video"."uploads" ("id" uuid NOT NULL, "video_id" uuid NOT NULL, "owner_id" uuid NOT NULL, "multipart_id" text NOT NULL, "object_key" text NOT NULL, "status" text NOT NULL, "size_bytes" bigint NOT NULL, "part_size_bytes" bigint NOT NULL, "part_count" integer NOT NULL, "content_type" text NOT NULL DEFAULT '', "parts" jsonb NOT NULL DEFAULT '[]', "expires_at" timestamptz NOT NULL, "completed_at" timestamptz NULL, "created_at" timestamptz NOT NULL DEFAULT now(), "updated_at" timestamptz NOT NULL DEFAULT now(), PRIMARY KEY ("id"), CONSTRAINT "uploads_video_id_fkey" FOREIGN KEY ("video_id") REFERENCES "video"."videos" ("id") ON UPDATE NO ACTION ON DELETE CASCADE, CONSTRAINT "uploads_status_check" CHECK (status = ANY (ARRAY['open'::text, 'completed'::text, 'aborted'::text, 'expired'::text])));
-- Create index "uploads_expiry_idx" to table: "uploads"
CREATE INDEX "uploads_expiry_idx" ON "video"."uploads" ("expires_at") WHERE (status = 'open'::text);
-- Create index "uploads_open_idx" to table: "uploads"
CREATE UNIQUE INDEX "uploads_open_idx" ON "video"."uploads" ("video_id") WHERE (status = 'open'::text);
