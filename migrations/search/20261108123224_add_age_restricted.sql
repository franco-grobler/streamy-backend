-- Modify "documents" table
ALTER TABLE "search"."documents" ADD COLUMN "age_restricted" boolean NOT NULL DEFAULT false;
