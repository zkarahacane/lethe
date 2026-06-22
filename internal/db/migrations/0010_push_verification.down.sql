-- 0010_push_verification.down.sql — drop the held-push capture and push-trust
-- signal tables (reverse dependency order, 0006 down discipline).

DROP INDEX IF EXISTS pending_push_repo_idx;
DROP TABLE IF EXISTS pending_push;
DROP TABLE IF EXISTS push_maturity;
