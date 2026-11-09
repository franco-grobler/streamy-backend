-- Modify "videos" table
ALTER TABLE "video"."videos" ADD COLUMN "age_restricted" boolean NOT NULL DEFAULT false;
