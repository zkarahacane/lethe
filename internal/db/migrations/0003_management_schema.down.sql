-- 0003_management_schema.down.sql — drop the management plane (FK-safe order).

DROP INDEX IF EXISTS tokens_user_id_idx;
DROP TABLE IF EXISTS grants;
DROP TABLE IF EXISTS tokens;
DROP TABLE IF EXISTS repos;
DROP TABLE IF EXISTS users;
DROP TABLE IF EXISTS tenants;
