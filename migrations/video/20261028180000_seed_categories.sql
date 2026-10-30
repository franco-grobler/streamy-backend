-- The fixed category list. The identifiers are constants so that every
-- environment, and every module that stores a category_id, agrees on them.
INSERT INTO "video"."categories" ("id", "name", "slug", "position") VALUES
  ('01928000-0000-7000-8000-000000000001', 'Film & Animation', 'film-animation', 1),
  ('01928000-0000-7000-8000-000000000002', 'Autos & Vehicles', 'autos-vehicles', 2),
  ('01928000-0000-7000-8000-000000000003', 'Music', 'music', 3),
  ('01928000-0000-7000-8000-000000000004', 'Pets & Animals', 'pets-animals', 4),
  ('01928000-0000-7000-8000-000000000005', 'Sports', 'sports', 5),
  ('01928000-0000-7000-8000-000000000006', 'Travel & Events', 'travel-events', 6),
  ('01928000-0000-7000-8000-000000000007', 'Gaming', 'gaming', 7),
  ('01928000-0000-7000-8000-000000000008', 'People & Blogs', 'people-blogs', 8),
  ('01928000-0000-7000-8000-000000000009', 'Comedy', 'comedy', 9),
  ('01928000-0000-7000-8000-00000000000a', 'Entertainment', 'entertainment', 10),
  ('01928000-0000-7000-8000-00000000000b', 'News & Politics', 'news-politics', 11),
  ('01928000-0000-7000-8000-00000000000c', 'Howto & Style', 'howto-style', 12),
  ('01928000-0000-7000-8000-00000000000d', 'Education', 'education', 13),
  ('01928000-0000-7000-8000-00000000000e', 'Science & Technology', 'science-technology', 14),
  ('01928000-0000-7000-8000-00000000000f', 'Nonprofits & Activism', 'nonprofits-activism', 15);
