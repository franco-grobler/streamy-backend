-- Add new schema named "users". IF NOT EXISTS because pkg/migrate creates it
-- first, to hold the revision table.
CREATE SCHEMA IF NOT EXISTS "users";
-- Create "credential_cleanups" table
CREATE TABLE "users"."credential_cleanups" ("auth_id" uuid NOT NULL, "reason" text NOT NULL, "not_before" timestamptz NOT NULL, "attempts" integer NOT NULL DEFAULT 0, "last_error" text NULL, "created_at" timestamptz NOT NULL DEFAULT now(), PRIMARY KEY ("auth_id"), CONSTRAINT "credential_cleanups_reason_check" CHECK (reason = ANY (ARRAY['registration'::text, 'deletion'::text])));
-- Create index "credential_cleanups_due" to table: "credential_cleanups"
CREATE INDEX "credential_cleanups_due" ON "users"."credential_cleanups" ("not_before");
-- Create "erased_accounts" table
CREATE TABLE "users"."erased_accounts" ("auth_id" uuid NOT NULL, "erased_at" timestamptz NOT NULL DEFAULT now(), PRIMARY KEY ("auth_id"));
-- Create "outbox" table
CREATE TABLE "users"."outbox" ("id" uuid NOT NULL, "subject" text NOT NULL, "payload" bytea NOT NULL, "header" jsonb NOT NULL DEFAULT '{}', "occurred_at" timestamptz NOT NULL, PRIMARY KEY ("id"));
-- Create "processed_events" table
CREATE TABLE "users"."processed_events" ("event_id" uuid NOT NULL, "consumer" text NOT NULL, "processed_at" timestamptz NOT NULL DEFAULT now(), PRIMARY KEY ("event_id", "consumer"));
-- Create "profiles" table
CREATE TABLE "users"."profiles" ("auth_id" uuid NOT NULL, "display_name" character varying(100) NOT NULL, "description" text NULL, "country" character(2) NULL, "created_at" timestamptz NOT NULL DEFAULT now(), "updated_at" timestamptz NOT NULL DEFAULT now(), PRIMARY KEY ("auth_id"), CONSTRAINT "profiles_description_check" CHECK (char_length(description) <= 5000));
-- Create "channels" table
CREATE TABLE "users"."channels" ("id" uuid NOT NULL, "owner_id" uuid NOT NULL, "handle" character varying(31) NOT NULL, "title" character varying(100) NOT NULL, "description" text NULL, "keywords" text[] NOT NULL DEFAULT '{}', "avatar_key" text NULL, "banner_key" text NULL, "branding_updated_at" timestamptz NULL, "created_at" timestamptz NOT NULL DEFAULT now(), "updated_at" timestamptz NOT NULL DEFAULT now(), PRIMARY KEY ("id"), CONSTRAINT "channels_owner_id_key" UNIQUE ("owner_id"), CONSTRAINT "channels_owner_id_fkey" FOREIGN KEY ("owner_id") REFERENCES "users"."profiles" ("auth_id") ON UPDATE NO ACTION ON DELETE CASCADE, CONSTRAINT "channels_description_check" CHECK (char_length(description) <= 5000));
-- Create "channel_links" table
CREATE TABLE "users"."channel_links" ("channel_id" uuid NOT NULL, "position" smallint NOT NULL, "title" character varying(100) NOT NULL, "url" text NOT NULL, PRIMARY KEY ("channel_id", "position"), CONSTRAINT "channel_links_channel_id_fkey" FOREIGN KEY ("channel_id") REFERENCES "users"."channels" ("id") ON UPDATE NO ACTION ON DELETE CASCADE);
-- Create "handles" table
CREATE TABLE "users"."handles" ("handle" character varying(31) NOT NULL, "channel_id" uuid NULL, "claimed_at" timestamptz NOT NULL DEFAULT now(), "released_at" timestamptz NULL, PRIMARY KEY ("handle"), CONSTRAINT "handles_channel_id_key" UNIQUE ("channel_id"), CONSTRAINT "handles_channel_id_fkey" FOREIGN KEY ("channel_id") REFERENCES "users"."channels" ("id") ON UPDATE NO ACTION ON DELETE NO ACTION, CONSTRAINT "handles_held_or_released" CHECK ((channel_id IS NULL) = (released_at IS NOT NULL)));
-- Create "preferences" table
CREATE TABLE "users"."preferences" ("auth_id" uuid NOT NULL, "language" character varying(35) NOT NULL, "region" character(2) NOT NULL, "restricted_mode" boolean NOT NULL, "autoplay" boolean NOT NULL, "default_quality" text NULL, "default_playback_rate" real NULL, "updated_at" timestamptz NOT NULL DEFAULT now(), PRIMARY KEY ("auth_id"), CONSTRAINT "preferences_auth_id_fkey" FOREIGN KEY ("auth_id") REFERENCES "users"."profiles" ("auth_id") ON UPDATE NO ACTION ON DELETE CASCADE, CONSTRAINT "preferences_default_playback_rate_check" CHECK ((default_playback_rate >= (0.25)::double precision) AND (default_playback_rate <= (2)::double precision)), CONSTRAINT "preferences_default_quality_check" CHECK (default_quality = ANY (ARRAY['auto'::text, '144p'::text, '240p'::text, '360p'::text, '480p'::text, '720p'::text, '1080p'::text, '1440p'::text, '2160p'::text])));
