-- Add new schema named "search". IF NOT EXISTS because pkg/migrate creates
-- it first, to hold the revision table.
CREATE SCHEMA IF NOT EXISTS "search";
-- Create "documents" table
CREATE TABLE "search"."documents" ("entity_id" uuid NOT NULL, "type" text NOT NULL, "title" text NOT NULL DEFAULT '', "description" text NOT NULL DEFAULT '', "keywords" text NOT NULL DEFAULT '', "channel_id" uuid NULL, "owner_id" uuid NULL, "published_at" timestamptz NOT NULL, "duration_seconds" integer NULL, "has_captions" boolean NULL, "max_resolution" integer NULL, "views" bigint NOT NULL DEFAULT 0, "likes" bigint NOT NULL DEFAULT 0, "document" tsvector NULL GENERATED ALWAYS AS ((setweight(to_tsvector('english'::regconfig, title), 'A'::"char") || setweight(to_tsvector('english'::regconfig, keywords), 'B'::"char")) || setweight(to_tsvector('english'::regconfig, description), 'C'::"char")) STORED, "indexed_at" timestamptz NOT NULL DEFAULT now(), PRIMARY KEY ("entity_id"), CONSTRAINT "documents_type_check" CHECK (type = ANY (ARRAY['video'::text, 'channel'::text, 'playlist'::text])));
-- Create index "documents_channel_idx" to table: "documents"
CREATE INDEX "documents_channel_idx" ON "search"."documents" ("channel_id");
-- Create index "documents_owner_idx" to table: "documents"
CREATE INDEX "documents_owner_idx" ON "search"."documents" ("owner_id");
-- Create index "documents_text_idx" to table: "documents"
CREATE INDEX "documents_text_idx" ON "search"."documents" USING gin ("document");
-- Create "index_state" table
CREATE TABLE "search"."index_state" ("entity_id" uuid NOT NULL, "type" text NOT NULL, "last_event_id" uuid NULL, "last_event_at" timestamptz NOT NULL, "applied_at" timestamptz NOT NULL, "removed" boolean NOT NULL DEFAULT true, "deleted" boolean NOT NULL DEFAULT false, PRIMARY KEY ("entity_id"), CONSTRAINT "index_state_type_check" CHECK (type = ANY (ARRAY['video'::text, 'channel'::text, 'playlist'::text])));
-- Create "outbox" table
CREATE TABLE "search"."outbox" ("id" uuid NOT NULL, "subject" text NOT NULL, "payload" bytea NOT NULL, "header" jsonb NOT NULL DEFAULT '{}', "occurred_at" timestamptz NOT NULL, PRIMARY KEY ("id"));
-- Create "processed_events" table
CREATE TABLE "search"."processed_events" ("event_id" uuid NOT NULL, "consumer" text NOT NULL, "processed_at" timestamptz NOT NULL DEFAULT now(), PRIMARY KEY ("event_id", "consumer"));
-- Create "query_log" table
CREATE TABLE "search"."query_log" ("query" text NOT NULL, "searches" bigint NOT NULL DEFAULT 0, "results" integer NOT NULL DEFAULT 0, "last_searched_at" timestamptz NOT NULL, PRIMARY KEY ("query"));
-- Create index "query_log_prefix_idx" to table: "query_log"
CREATE INDEX "query_log_prefix_idx" ON "search"."query_log" ("query" text_pattern_ops);
-- Create "reindex_jobs" table
CREATE TABLE "search"."reindex_jobs" ("id" uuid NOT NULL, "state" text NOT NULL, "type" text NULL, "since" timestamptz NULL, "documents_indexed" bigint NOT NULL DEFAULT 0, "started_at" timestamptz NULL, "heartbeat_at" timestamptz NULL, "completed_at" timestamptz NULL, "failure_reason" text NULL, "created_at" timestamptz NOT NULL DEFAULT now(), PRIMARY KEY ("id"), CONSTRAINT "reindex_jobs_state_check" CHECK (state = ANY (ARRAY['queued'::text, 'running'::text, 'completed'::text, 'failed'::text])), CONSTRAINT "reindex_jobs_type_check" CHECK (type = ANY (ARRAY['video'::text, 'channel'::text, 'playlist'::text])));
-- Create index "reindex_jobs_active_idx" to table: "reindex_jobs"
CREATE UNIQUE INDEX "reindex_jobs_active_idx" ON "search"."reindex_jobs" ((true)) WHERE (state = ANY (ARRAY['queued'::text, 'running'::text]));
