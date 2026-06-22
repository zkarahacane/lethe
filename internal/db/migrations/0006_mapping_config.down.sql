-- 0006_mapping_config.down.sql — drop per-repo mapping config and stats.

DROP TABLE IF EXISTS mapping_stats;
DROP INDEX IF EXISTS mapping_config_org_default_idx;
DROP INDEX IF EXISTS mapping_config_repo_idx;
DROP TABLE IF EXISTS mapping_config;
