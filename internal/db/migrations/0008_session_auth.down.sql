-- 0008_session_auth.down.sql — drop session storage and the users.password_hash column.

DROP INDEX IF EXISTS sessions_absolute_expires_at_idx;
DROP INDEX IF EXISTS sessions_user_id_idx;
DROP TABLE IF EXISTS sessions;
ALTER TABLE users DROP COLUMN IF EXISTS password_hash;
