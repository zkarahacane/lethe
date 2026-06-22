-- 0007_repo_ignore_rules.down.sql — drop the per-repo letheignore glob rules.

DROP INDEX IF EXISTS repo_ignore_rules_repo_purpose_idx;
DROP TABLE IF EXISTS repo_ignore_rules;
