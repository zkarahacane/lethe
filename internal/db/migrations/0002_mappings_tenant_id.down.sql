-- 0002_mappings_tenant_id.down.sql — revert mappings to the single-tenant shape.
--
-- DEV-ONLY rollback: fails if any non-'default' tenant rows collide on
-- (category, original) or on `fake` once tenant_id is dropped — restoring the
-- global (category, original) PK and the global UNIQUE(fake) index assumes the
-- table only holds the 'default' tenant (the pre-0002 invariant).

DROP INDEX IF EXISTS mappings_fake_uniq;
ALTER TABLE mappings DROP CONSTRAINT IF EXISTS mappings_pkey;
ALTER TABLE mappings ADD PRIMARY KEY (category, original);
CREATE UNIQUE INDEX IF NOT EXISTS mappings_fake_uniq ON mappings (fake);
ALTER TABLE mappings DROP COLUMN IF EXISTS tenant_id;
