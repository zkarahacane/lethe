-- 0005_audit_events.sql — the queryable audit store + org/user lifecycle status
-- (Phase 16 — Audit Store + Org Status + Invite Flow).
--
-- audit_events records every management-plane mutation and git-plane operation
-- (D-01). It follows the 0003 table-shape template exactly: a TEXT PK holding an
-- application-generated UUID (tenancy.newID / audit.newID — no pgcrypto/uuid-ossp
-- dependency), a tenant FK that cascades on tenant delete, and CHECK enums that
-- constrain plane/result to a closed set at the DB (the app-side Valid() gate is
-- the second line of defense).
--
--   plane    — which plane emitted the event: 'git' (clone/push) or 'mgmt'
--              (API mutation). CHECK-constrained (D-01).
--   actor    — FREE TEXT, NOT a FK to users.id (D-02): for mgmt events it is the
--              authenticated user's email; for git events the sanitized
--              X-Forwarded-User client value with an "unknown" fallback. A clone
--              has no users row, so a FK would break the git plane. Free-text
--              fields are control-byte/log-injection sanitized by the WRITERS
--              (api/gateway) before Record — the store persists bytes verbatim
--              and is not itself the injection surface (D-04).
--   detail   — nullable JSONB for structured per-action extras; never a secret.
--
-- The (tenant_id, created_at DESC) index serves BOTH the D-15 time-ordered
-- tenant-scoped query and the D-18 created_at cursor pagination.
--
-- tenants.status / users.status add the org-lifecycle (D-10) and invite (D-13)
-- soft flags via idempotent ADD COLUMN IF NOT EXISTS ALTERs, mirroring 0004 and
-- the grants.permission CHECK convention in 0003. Suspension is a soft flag —
-- never a delete — so re-activation restores access with no data loss (D-10).
-- All four statements are idempotent; 0005 auto-registers via the embedded
-- migrations/*.sql runner (do NOT edit migrate.go).

CREATE TABLE IF NOT EXISTS audit_events (
    id         TEXT        NOT NULL PRIMARY KEY,
    tenant_id  TEXT        NOT NULL REFERENCES tenants (id) ON DELETE CASCADE,
    plane      TEXT        NOT NULL CHECK (plane IN ('git', 'mgmt')),
    actor      TEXT        NOT NULL,
    action     TEXT        NOT NULL,
    resource   TEXT        NOT NULL,
    result     TEXT        NOT NULL CHECK (result IN ('ok', 'denied', 'unauthorized')),
    detail     JSONB,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- D-15 time-ordered scoped query + D-18 created_at cursor pagination.
CREATE INDEX IF NOT EXISTS audit_events_tenant_created_idx
    ON audit_events (tenant_id, created_at DESC);

ALTER TABLE tenants ADD COLUMN IF NOT EXISTS status TEXT NOT NULL DEFAULT 'active'
    CHECK (status IN ('active', 'suspended'));  -- soft suspend flag, never a delete (D-10)

ALTER TABLE users ADD COLUMN IF NOT EXISTS status TEXT NOT NULL DEFAULT 'active'
    CHECK (status IN ('active', 'pending'));  -- invite flow: pending -> active on accept (D-13)
