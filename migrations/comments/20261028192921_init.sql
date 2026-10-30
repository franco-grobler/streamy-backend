-- Add new schema named "comments". IF NOT EXISTS because pkg/migrate creates it
-- first, to hold the revision table.
CREATE SCHEMA IF NOT EXISTS "comments";
-- Create "processed_events" table
CREATE TABLE "comments"."processed_events" ("event_id" uuid NOT NULL, "consumer" text NOT NULL, "processed_at" timestamptz NOT NULL DEFAULT now(), PRIMARY KEY ("event_id", "consumer"));
-- Create "blocked_words" table
CREATE TABLE "comments"."blocked_words" ("channel_id" uuid NOT NULL, "word" character varying(100) NOT NULL, PRIMARY KEY ("channel_id", "word"));
-- Create "channel_settings" table
CREATE TABLE "comments"."channel_settings" ("channel_id" uuid NOT NULL, "policy" text NOT NULL, "hold_suspected" boolean NOT NULL DEFAULT false, "updated_at" timestamptz NOT NULL DEFAULT now(), PRIMARY KEY ("channel_id"), CONSTRAINT "channel_settings_policy_check" CHECK (policy = ANY (ARRAY['open'::text, 'hold-all'::text, 'disabled'::text])));
-- Create "comments" table
CREATE TABLE "comments"."comments" ("id" uuid NOT NULL, "video_id" uuid NOT NULL, "video_channel_id" uuid NOT NULL, "author_channel_id" uuid NOT NULL, "author_user_id" uuid NOT NULL, "parent_id" uuid NULL, "reply_to_channel_id" uuid NULL, "text" text NOT NULL, "state" text NOT NULL, "edited" boolean NOT NULL DEFAULT false, "pinned" boolean NOT NULL DEFAULT false, "hearted" boolean NOT NULL DEFAULT false, "likes" bigint NOT NULL DEFAULT 0, "dislikes" bigint NOT NULL DEFAULT 0, "reply_count" bigint NOT NULL DEFAULT 0, "score" bigint NULL GENERATED ALWAYS AS ((likes - dislikes) + (2 * reply_count)) STORED, "created_at" timestamptz NOT NULL DEFAULT now(), "updated_at" timestamptz NOT NULL DEFAULT now(), PRIMARY KEY ("id"), CONSTRAINT "comments_parent_id_fkey" FOREIGN KEY ("parent_id") REFERENCES "comments"."comments" ("id") ON UPDATE NO ACTION ON DELETE CASCADE, CONSTRAINT "comments_state_check" CHECK (state = ANY (ARRAY['published'::text, 'held'::text, 'rejected'::text, 'deleted'::text])), CONSTRAINT "comments_text_check" CHECK (char_length(text) <= 10000));
-- Create index "comments_author_channel" to table: "comments"
CREATE INDEX "comments_author_channel" ON "comments"."comments" ("author_channel_id");
-- Create index "comments_author_user" to table: "comments"
CREATE INDEX "comments_author_user" ON "comments"."comments" ("author_user_id");
-- Create index "comments_replies" to table: "comments"
CREATE INDEX "comments_replies" ON "comments"."comments" ("parent_id", "created_at", "id") WHERE (parent_id IS NOT NULL);
-- Create index "comments_thread_recent" to table: "comments"
CREATE INDEX "comments_thread_recent" ON "comments"."comments" ("video_id", "pinned" DESC, "created_at" DESC, "id" DESC) WHERE (parent_id IS NULL);
-- Create index "comments_thread_relevant" to table: "comments"
CREATE INDEX "comments_thread_relevant" ON "comments"."comments" ("video_id", "pinned" DESC, "score" DESC, "id" DESC) WHERE (parent_id IS NULL);
-- Create index "comments_video" to table: "comments"
CREATE INDEX "comments_video" ON "comments"."comments" ("video_id");
-- Create "deleted_videos" table
CREATE TABLE "comments"."deleted_videos" ("video_id" uuid NOT NULL, "deleted_at" timestamptz NOT NULL DEFAULT now(), PRIMARY KEY ("video_id"));
-- Create "erased_users" table
CREATE TABLE "comments"."erased_users" ("user_id" uuid NOT NULL, "erased_at" timestamptz NOT NULL DEFAULT now(), PRIMARY KEY ("user_id"));
-- Create "outbox" table
CREATE TABLE "comments"."outbox" ("id" uuid NOT NULL, "subject" text NOT NULL, "payload" bytea NOT NULL, "header" jsonb NOT NULL DEFAULT '{}', "occurred_at" timestamptz NOT NULL, PRIMARY KEY ("id"));
-- Create "blocked_channels" table
CREATE TABLE "comments"."blocked_channels" ("channel_id" uuid NOT NULL, "blocked_channel_id" uuid NOT NULL, "created_at" timestamptz NOT NULL DEFAULT now(), PRIMARY KEY ("channel_id", "blocked_channel_id"));
-- Create index "blocked_channels_blocked" to table: "blocked_channels"
CREATE INDEX "blocked_channels_blocked" ON "comments"."blocked_channels" ("blocked_channel_id");
-- Create "video_counts" table
CREATE TABLE "comments"."video_counts" ("video_id" uuid NOT NULL, "total" bigint NOT NULL DEFAULT 0, PRIMARY KEY ("video_id"));
-- Create "videos" table
CREATE TABLE "comments"."videos" ("video_id" uuid NOT NULL, "hidden" boolean NOT NULL, "changed_at" timestamptz NOT NULL, PRIMARY KEY ("video_id"));
-- Create "comment_ratings" table
CREATE TABLE "comments"."comment_ratings" ("comment_id" uuid NOT NULL, "user_id" uuid NOT NULL, "rating" text NOT NULL, "updated_at" timestamptz NOT NULL DEFAULT now(), PRIMARY KEY ("comment_id", "user_id"), CONSTRAINT "comment_ratings_comment_id_fkey" FOREIGN KEY ("comment_id") REFERENCES "comments"."comments" ("id") ON UPDATE NO ACTION ON DELETE CASCADE, CONSTRAINT "comment_ratings_rating_check" CHECK (rating = ANY (ARRAY['like'::text, 'dislike'::text])));
-- Create index "comment_ratings_user" to table: "comment_ratings"
CREATE INDEX "comment_ratings_user" ON "comments"."comment_ratings" ("user_id");
-- Create "moderation_items" table
CREATE TABLE "comments"."moderation_items" ("id" uuid NOT NULL, "comment_id" uuid NOT NULL, "channel_id" uuid NOT NULL, "reason" text NOT NULL, "queued_at" timestamptz NOT NULL DEFAULT now(), "decided_at" timestamptz NULL, "decision" text NULL, PRIMARY KEY ("id"), CONSTRAINT "moderation_items_comment_id_fkey" FOREIGN KEY ("comment_id") REFERENCES "comments"."comments" ("id") ON UPDATE NO ACTION ON DELETE CASCADE, CONSTRAINT "moderation_items_decided" CHECK ((decided_at IS NULL) = (decision IS NULL)), CONSTRAINT "moderation_items_decision_check" CHECK (decision = ANY (ARRAY['approved'::text, 'rejected'::text, 'removed'::text])), CONSTRAINT "moderation_items_reason_check" CHECK (reason = ANY (ARRAY['policy'::text, 'blocked-word'::text, 'blocked-author'::text, 'reported'::text])));
-- Create index "moderation_items_pending" to table: "moderation_items"
CREATE UNIQUE INDEX "moderation_items_pending" ON "comments"."moderation_items" ("comment_id") WHERE (decided_at IS NULL);
-- Create index "moderation_items_queue" to table: "moderation_items"
CREATE INDEX "moderation_items_queue" ON "comments"."moderation_items" ("channel_id", "queued_at", "id") WHERE (decided_at IS NULL);
-- Create "reports" table
CREATE TABLE "comments"."reports" ("comment_id" uuid NOT NULL, "reporter_id" uuid NOT NULL, "reason" text NOT NULL, "detail" text NULL, "created_at" timestamptz NOT NULL DEFAULT now(), PRIMARY KEY ("comment_id", "reporter_id"), CONSTRAINT "reports_comment_id_fkey" FOREIGN KEY ("comment_id") REFERENCES "comments"."comments" ("id") ON UPDATE NO ACTION ON DELETE CASCADE, CONSTRAINT "reports_detail_check" CHECK (char_length(detail) <= 1000), CONSTRAINT "reports_reason_check" CHECK (reason = ANY (ARRAY['spam'::text, 'harassment'::text, 'hate-speech'::text, 'misinformation'::text, 'sexual-content'::text, 'violence'::text, 'other'::text])));
-- Create index "reports_reporter" to table: "reports"
CREATE INDEX "reports_reporter" ON "comments"."reports" ("reporter_id");
