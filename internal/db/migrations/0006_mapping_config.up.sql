-- 0006_mapping_config.sql — per-repo mapping configuration + per-repo
-- substitution statistics (Phase 17 — Per-Repo Mapping Config + Dry-Run Preview).
--
-- mapping_config holds the per-repo pattern overrides AND the org-wide default
-- (D-01). It follows the 0003 table-shape template: a tenant FK that cascades on
-- tenant delete, a repo FK that cascades on repo delete, and a single config
-- JSONB column (mirroring the 0005 detail JSONB precedent) carrying the
-- per-pattern disable flags + scope + allowlist + extra TLDs/namespace-suffixes.
--
--   tenant_id — the owning tenant; every row is tenant-scoped. A cross-tenant
--               read is impossible because every query filters tenant_id.
--   repo_id   — NULLABLE (D-01). `repo_id IS NULL` is THE org-default row: a repo
--               with no override row inherits it, and the row's *presence* — not
--               any field compare — drives the SC#1 "using org defaults"
--               indicator. FK repos(id) ON DELETE CASCADE removes per-repo rows
--               when a repo is deleted; the org-default row (NULL repo) survives.
--   config    — the serialized mapcfg.Config (DisabledCategories/Scope/Allowlist/
--               ExtraFQDNTLDs/ExtraNamespaceSuffixes); never a secret.
--
-- A plain UNIQUE (tenant_id, repo_id) treats NULLs as DISTINCT, so it would
-- permit many org-default rows per tenant. Org-default uniqueness is therefore
-- enforced with a partial unique index over (tenant_id) WHERE repo_id IS NULL,
-- and per-repo uniqueness with a partial unique index over (tenant_id, repo_id)
-- WHERE repo_id IS NOT NULL. These two partial indexes are also the ON CONFLICT
-- targets the store's UpsertConfig uses.
--
-- mapping_stats records the per-repo substitution counters (D-06) written once
-- per git operation: total BIGINT + a per-type counts JSONB (JSONB chosen over
-- four int columns to mirror the 0005 precedent and avoid a schema change if a
-- fifth category is ever toggled) + last_clone_at. Stats are always per-repo
-- (never org-default), so a concrete composite PRIMARY KEY (tenant_id, repo_id)
-- is correct here — and is the ON CONFLICT target the atomic increment uses.
--
-- All statements are idempotent (IF NOT EXISTS); 0006 auto-registers via the
-- embedded migrations/*.sql runner (do NOT edit migrate.go).

CREATE TABLE IF NOT EXISTS mapping_config (
    tenant_id  TEXT        NOT NULL REFERENCES tenants (id) ON DELETE CASCADE,
    repo_id    TEXT        REFERENCES repos (id) ON DELETE CASCADE,  -- NULL = org-default row (D-01)
    config     JSONB       NOT NULL,
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- Per-repo override uniqueness (one config row per concrete repo).
CREATE UNIQUE INDEX IF NOT EXISTS mapping_config_repo_idx
    ON mapping_config (tenant_id, repo_id) WHERE repo_id IS NOT NULL;

-- Org-default uniqueness (exactly one repo_id IS NULL row per tenant). A plain
-- UNIQUE would treat NULLs as distinct, so the partial index is required.
CREATE UNIQUE INDEX IF NOT EXISTS mapping_config_org_default_idx
    ON mapping_config (tenant_id) WHERE repo_id IS NULL;

CREATE TABLE IF NOT EXISTS mapping_stats (
    tenant_id     TEXT        NOT NULL REFERENCES tenants (id) ON DELETE CASCADE,
    repo_id       TEXT        NOT NULL REFERENCES repos (id) ON DELETE CASCADE,
    total         BIGINT      NOT NULL DEFAULT 0,
    counts        JSONB       NOT NULL DEFAULT '{}'::jsonb,  -- per-type counts (D-06)
    last_clone_at TIMESTAMPTZ,
    updated_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (tenant_id, repo_id)
);
