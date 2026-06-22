-- 0002_mappings_tenant_id.sql — make mappings tenant-scoped.
--
-- Adds tenant_id as the leading key dimension. Backward-compatible: existing
-- rows backfill to 'default' (the NOT NULL DEFAULT), so the current
-- single-store path keeps working unchanged as tenant 'default'. The
-- per-tenant HKDF-derived secret that pairs with this column lands in Phase 9;
-- here we only establish the schema dimension.
--
-- Key reshaping:
--   - PRIMARY KEY (category, original) -> (tenant_id, category, original):
--     the same original may now map to different fakes in different tenants.
--   - global UNIQUE INDEX mappings_fake_uniq (fake) -> per-tenant unique index
--     (tenant_id, fake): the bijection invariant becomes per-tenant, so two
--     tenants may independently produce the same fake without collision while
--     it stays bijective within each tenant.
--
-- The new fake index keeps the name mappings_fake_uniq so the SQLSTATE 23505
-- ConstraintName check in postgres.go Put (the "bijection violation:" dispatch)
-- continues to fire on the right constraint without code changes in this phase.

ALTER TABLE mappings
    ADD COLUMN IF NOT EXISTS tenant_id TEXT NOT NULL DEFAULT 'default';

ALTER TABLE mappings DROP CONSTRAINT IF EXISTS mappings_pkey;
ALTER TABLE mappings ADD PRIMARY KEY (tenant_id, category, original);

DROP INDEX IF EXISTS mappings_fake_uniq;
CREATE UNIQUE INDEX IF NOT EXISTS mappings_fake_uniq ON mappings (tenant_id, fake);
