-- 0009_membership.down.sql — reverse the 0009 EXPAND migration cleanly (SC#5).
--
-- Reverses every object 0009 up created, in OPPOSITE dependency order, all
-- idempotent (IF EXISTS). Dropping user_tenants removes all membership rows
-- wholesale — no orphan is possible because memberships live only in that table.
-- Dropping the added columns removes their backfilled values entirely (the clean
-- reversal — there is nothing to "un-backfill"). The collision-guard DO-block
-- created no object, so it needs no reversal.

ALTER TABLE sessions DROP COLUMN IF EXISTS active_tenant_id;
ALTER TABLE users DROP COLUMN IF EXISTS default_tenant_id;
DROP INDEX IF EXISTS user_tenants_tenant_id_idx;
DROP TABLE IF EXISTS user_tenants;
