-- 0004_repos_upstream_credential.down.sql — drop the per-repo upstream auth columns.

ALTER TABLE repos DROP COLUMN IF EXISTS upstream_credential;
ALTER TABLE repos DROP COLUMN IF EXISTS upstream_auth_type;
