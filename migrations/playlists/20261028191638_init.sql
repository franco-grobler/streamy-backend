-- Add new schema named "playlist". IF NOT EXISTS because pkg/migrate creates
-- it first, to hold the revision table.
CREATE SCHEMA IF NOT EXISTS "playlist";
-- Create "outbox" table
CREATE TABLE "playlist"."outbox" ("id" uuid NOT NULL, "subject" text NOT NULL, "payload" bytea NOT NULL, "header" jsonb NOT NULL DEFAULT '{}', "occurred_at" timestamptz NOT NULL, PRIMARY KEY ("id"));
-- Create "playlists" table
CREATE TABLE "playlist"."playlists" ("id" uuid NOT NULL, "owner_id" uuid NOT NULL, "channel_id" uuid NULL, "kind" text NOT NULL, "title" character varying(150) NOT NULL, "description" text NOT NULL DEFAULT '', "visibility" text NOT NULL DEFAULT 'private', "item_count" bigint NOT NULL DEFAULT 0, "created_at" timestamptz NOT NULL DEFAULT now(), "updated_at" timestamptz NOT NULL DEFAULT now(), PRIMARY KEY ("id"), CONSTRAINT "playlists_item_count_check" CHECK (item_count >= 0), CONSTRAINT "playlists_kind_check" CHECK (kind = ANY (ARRAY['user'::text, 'watch-later'::text, 'liked'::text])), CONSTRAINT "playlists_visibility_check" CHECK (visibility = ANY (ARRAY['public'::text, 'unlisted'::text, 'private'::text])));
-- Create index "playlists_channel_idx" to table: "playlists"
CREATE INDEX "playlists_channel_idx" ON "playlist"."playlists" ("channel_id", "id") WHERE (visibility = 'public'::text);
-- Create index "playlists_owner_idx" to table: "playlists"
CREATE INDEX "playlists_owner_idx" ON "playlist"."playlists" ("owner_id", "id");
-- Create index "playlists_system_idx" to table: "playlists"
CREATE UNIQUE INDEX "playlists_system_idx" ON "playlist"."playlists" ("owner_id", "kind") WHERE (kind <> 'user'::text);
-- Create "processed_events" table
CREATE TABLE "playlist"."processed_events" ("event_id" uuid NOT NULL, "consumer" text NOT NULL, "processed_at" timestamptz NOT NULL DEFAULT now(), PRIMARY KEY ("event_id", "consumer"));
-- Create "ratings" table
CREATE TABLE "playlist"."ratings" ("viewer_id" uuid NOT NULL, "video_id" uuid NOT NULL, "liked" boolean NOT NULL, "event_at" timestamptz NOT NULL, PRIMARY KEY ("viewer_id", "video_id"));
-- Create "video_states" table
CREATE TABLE "playlist"."video_states" ("video_id" uuid NOT NULL, "state" text NOT NULL, "event_at" timestamptz NOT NULL, PRIMARY KEY ("video_id"), CONSTRAINT "video_states_state_check" CHECK (state = ANY (ARRAY['available'::text, 'private'::text, 'deleted'::text])));
-- Create "items" table
CREATE TABLE "playlist"."items" ("id" uuid NOT NULL, "playlist_id" uuid NOT NULL, "video_id" uuid NOT NULL, "position" numeric NOT NULL, "added_at" timestamptz NOT NULL DEFAULT now(), "created_at" timestamptz NOT NULL DEFAULT now(), "updated_at" timestamptz NOT NULL DEFAULT now(), PRIMARY KEY ("id"), CONSTRAINT "items_playlist_id_video_id_key" UNIQUE ("playlist_id", "video_id"), CONSTRAINT "items_playlist_id_fkey" FOREIGN KEY ("playlist_id") REFERENCES "playlist"."playlists" ("id") ON UPDATE NO ACTION ON DELETE CASCADE);
-- Create index "items_order_idx" to table: "items"
CREATE INDEX "items_order_idx" ON "playlist"."items" ("playlist_id", "position", "id");
-- Create index "items_video_idx" to table: "items"
CREATE INDEX "items_video_idx" ON "playlist"."items" ("video_id");
