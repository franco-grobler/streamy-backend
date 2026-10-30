-- The inbox partitions. Atlas does not model PARTITION OF, so they are
-- written by hand. Eight hash partitions on the recipient keep each one an
-- order of magnitude smaller than the whole, and every inbox read in one.
CREATE TABLE "notification"."notifications_p0" PARTITION OF "notification"."notifications" FOR VALUES WITH (MODULUS 8, REMAINDER 0);
CREATE TABLE "notification"."notifications_p1" PARTITION OF "notification"."notifications" FOR VALUES WITH (MODULUS 8, REMAINDER 1);
CREATE TABLE "notification"."notifications_p2" PARTITION OF "notification"."notifications" FOR VALUES WITH (MODULUS 8, REMAINDER 2);
CREATE TABLE "notification"."notifications_p3" PARTITION OF "notification"."notifications" FOR VALUES WITH (MODULUS 8, REMAINDER 3);
CREATE TABLE "notification"."notifications_p4" PARTITION OF "notification"."notifications" FOR VALUES WITH (MODULUS 8, REMAINDER 4);
CREATE TABLE "notification"."notifications_p5" PARTITION OF "notification"."notifications" FOR VALUES WITH (MODULUS 8, REMAINDER 5);
CREATE TABLE "notification"."notifications_p6" PARTITION OF "notification"."notifications" FOR VALUES WITH (MODULUS 8, REMAINDER 6);
CREATE TABLE "notification"."notifications_p7" PARTITION OF "notification"."notifications" FOR VALUES WITH (MODULUS 8, REMAINDER 7);
