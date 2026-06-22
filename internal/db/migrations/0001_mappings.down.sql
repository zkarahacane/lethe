-- 0001_mappings.down.sql — drop the mappings table and its bijection index.

DROP INDEX IF EXISTS mappings_fake_uniq;
DROP TABLE IF EXISTS mappings;
