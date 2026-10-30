-- The raw event store's default partition. Atlas does not model PARTITION
-- OF, so it is written by hand. The module creates a partition per day ahead
-- of time and drops expired ones; the default catches only what falls
-- outside them, such as an event far older than the newest partition.
CREATE TABLE "analytics"."raw_events_default" PARTITION OF "analytics"."raw_events" DEFAULT;
