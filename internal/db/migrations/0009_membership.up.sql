-- 0009_membership.up.sql — the EXPAND half of an expand-contract migration to a
-- GLOBAL identity with multi-tenant membership (Phase 20, v4.0).
--
-- WHAT THIS IS
--   This is the EXPAND step only. It ADDS the new structure (user_tenants
--   membership table, users.default_tenant_id, sessions.active_tenant_id) and
--   BACKFILLS it from the existing single-tenant rows. The destructive CONTRACT
--   step — dropping users.tenant_id / users.role and swapping
--   UNIQUE(tenant_id,email) for UNIQUE(email) — is DEFERRED to a later migration
--   (Phase 21+), once the running gateway code stops reading the old columns.
--   Auto-registered by the embedded migrations/*.sql runner via the 0009 prefix
--   (do NOT edit migrate.go).
--
-- REQUIREMENT COVERAGE
--   DATA-01 — introduces user_tenants, users.default_tenant_id (nullable FK), and
--             sessions.active_tenant_id (the session active-tenant column), each
--             backfilled from the current single-tenant state.
--   DATA-02 — the cross-tenant email-collision guard (below) detects and reports
--             every email that exists under 2+ tenants and ABORTS atomically
--             before any structural change.
--   TEN-01/TEN-02/TEN-03 — membership home, default-tenant pointer, and the
--             PER-MEMBERSHIP role respectively.
--
-- WHY NOTHING IS DROPPED HERE
--   The running gateway still reads users.tenant_id, users.role, and the
--   UNIQUE(tenant_id,email) constraint (the ~30 management handlers + the Phase-19
--   session code). Dropping any of them now would break live reads mid-deploy.
--   Expand-contract requires the new structure to land and backfill first; the old
--   structure is removed only after all readers have migrated. Hence EXPAND-ONLY:
--   this file drops no column and removes no constraint.
--
-- WHY unique(email) IS NOT ENFORCED YET
--   Today the same email under two tenants is TWO separate users rows, so a global
--   UNIQUE(email) would reject inserts that the still-tenant-scoped code legally
--   makes (it writes tenant_id-scoped duplicate emails). Enforcing UNIQUE(email)
--   before the code migrates would break those inserts. The collision PRE-CHECK
--   below satisfies the safety guarantee NOW (a populated DB with cross-tenant
--   duplicates cannot migrate at all); the actual UNIQUE(email) ENFORCEMENT is
--   staged with the CONTRACT migration, once collisions are known-resolved.

-- =====================================================================
-- 1. CROSS-TENANT EMAIL COLLISION GUARD (DATA-02, satisfies ROADMAP SC#4)
-- =====================================================================
-- Runs FIRST, before any structural change, so a refusal leaves the schema
-- completely untouched. golang-migrate applies a migration version inside a
-- transaction, so the RAISE EXCEPTION below rolls the WHOLE version back:
-- schema_migrations does NOT advance and NO partial change is committed (atomic
-- refusal). NO data is dropped or merged automatically — resolving a collision
-- (merge or rename the duplicate identities) is an explicit operator action.
-- Recommended operator procedure: take a backup, resolve every reported email,
-- then re-run the migration. See 0009_membership.down.sql for the reversal.
DO $$
DECLARE
    colliding_emails TEXT;
BEGIN
    SELECT string_agg(email, ', ' ORDER BY email)
      INTO colliding_emails
      FROM (
          SELECT email
            FROM users
        GROUP BY email
          HAVING COUNT(DISTINCT tenant_id) > 1
      ) AS dupes;

    IF colliding_emails IS NOT NULL THEN
        RAISE EXCEPTION
            '0009: refusing migration — the following email(s) exist under multiple tenants and would collapse to one identity: %. Resolve each collision (merge or rename) before migrating; no data is merged or dropped automatically (see 0009_membership.down.sql / runbook).',
            colliding_emails;
    END IF;
END
$$;

-- =====================================================================
-- 2. user_tenants — the multi-tenant membership table (TEN-01 home, TEN-03 role)
-- =====================================================================
-- Composite PRIMARY KEY (user_id, tenant_id): a user has at most one membership
-- per tenant, and there is NO surrogate id (so the backfill mints nothing — it
-- reuses the existing application-generated user/tenant ids). The per-membership
-- `role` (TEN-03) lets the same global identity be an admin in one tenant and a
-- member in another. Both FKs ON DELETE CASCADE so deleting a tenant or a user
-- structurally purges its memberships — an orphaned / cross-tenant membership is
-- impossible (FK-cascade correctness; security boundary).
CREATE TABLE IF NOT EXISTS user_tenants (
    user_id    TEXT        NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    tenant_id  TEXT        NOT NULL REFERENCES tenants (id) ON DELETE CASCADE,
    role       TEXT        NOT NULL DEFAULT 'member' CHECK (role IN ('admin', 'member')),
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (user_id, tenant_id)
);

-- The composite PK already covers per-USER lookups (WHERE user_id = $1). The
-- reverse direction — list-all-users-for-a-tenant (WHERE tenant_id = $1), the
-- member-management join path — needs its own index.
CREATE INDEX IF NOT EXISTS user_tenants_tenant_id_idx ON user_tenants (tenant_id);

-- BACKFILL: one membership per existing user, carrying that user's CURRENT role
-- (TEN-03). ON CONFLICT DO NOTHING makes the backfill idempotent / re-runnable.
INSERT INTO user_tenants (user_id, tenant_id, role)
SELECT id, tenant_id, role
  FROM users
ON CONFLICT (user_id, tenant_id) DO NOTHING;

-- =====================================================================
-- 3. users.default_tenant_id — the global identity's default tenant (TEN-02)
-- =====================================================================
-- NULLABLE with FK ON DELETE SET NULL: a user may have their default tenant
-- removed without deleting the identity itself. SET NULL keeps the GLOBAL identity
-- intact (never orphaned) when the pointed-at tenant is deleted; the user simply
-- has no default until one is re-chosen.
ALTER TABLE users ADD COLUMN IF NOT EXISTS default_tenant_id TEXT
    REFERENCES tenants (id) ON DELETE SET NULL;

-- BACKFILL: the user's current (single) tenant becomes their default. The
-- WHERE default_tenant_id IS NULL guard keeps the ALTER+UPDATE idempotent on
-- re-run (already-set defaults are left untouched).
UPDATE users SET default_tenant_id = tenant_id WHERE default_tenant_id IS NULL;

-- =====================================================================
-- 4. sessions.active_tenant_id — the session's mutable active tenant (DATA-01)
-- =====================================================================
-- An EXPLICIT NEW column, deliberately NOT a repurpose of sessions.tenant_id:
-- sessions.tenant_id is NOT NULL with an ON DELETE CASCADE FK and is READ BY the
-- Phase-19 session code (SessionRepo / the session service). Silently changing its
-- meaning to "mutable active tenant" mid-expand would alter behavior for running
-- code and violate expand-contract. The CONTRACT step (Phase 21+) reconciles the
-- two; until then sessions.tenant_id is left UNTOUCHED.
--
-- NULLABLE so existing rows backfill cleanly; FK ON DELETE CASCADE so a deleted
-- tenant cannot leave a session pointing at a dead tenant.
ALTER TABLE sessions ADD COLUMN IF NOT EXISTS active_tenant_id TEXT
    REFERENCES tenants (id) ON DELETE CASCADE;

-- BACKFILL: each existing session's active tenant starts as its (single) scoped
-- tenant. WHERE active_tenant_id IS NULL keeps the ALTER+UPDATE idempotent.
UPDATE sessions SET active_tenant_id = tenant_id WHERE active_tenant_id IS NULL;
