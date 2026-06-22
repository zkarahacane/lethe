-- 0007_repo_ignore_rules.sql — per-repo "letheignore" glob rules
-- (the analysis-time half of the letheignore feature).
--
-- repo_ignore_rules holds the glob patterns that tell the mapping-analysis
-- (suggest) pipeline which HEAD-tracked files to SKIP during extraction — the
-- noise-reduction list for vendored deps, lockfiles, Dockerfiles, and generated
-- code. It follows the 0003 / 0006 table-shape template: TEXT id PK holding an
-- application-generated UUID (no pgcrypto/uuid-ossp dependency), a tenant FK that
-- cascades on tenant delete, and a repo FK that cascades on repo delete.
--
--   tenant_id — the owning tenant; every row is tenant-scoped. A cross-tenant
--               read is impossible because every store query filters tenant_id.
--   repo_id   — the concrete repo the rule belongs to. ON DELETE CASCADE removes
--               a repo's rules when the repo is deleted.
--   pattern   — one gitignore/glob-style pattern (e.g. 'vendor/**', '**/*.lock').
--               Never a secret, never a real infrastructure value.
--   purpose   — the rule's scope. v1 only ever writes/reads 'analysis' (the
--               suggest-phase skip list). The column is deliberately present for
--               future extension (in-repo '.letheignore', skip-anonymize,
--               per-file mapping) without a schema change.
--
-- UNIQUE (repo_id, pattern, purpose) makes a (repo, pattern, purpose) triple
-- idempotent (the store's delete-all-then-insert ReplacePatterns never trips it,
-- and a future incremental upsert path can use it as an ON CONFLICT target).
-- The (repo_id, purpose) index serves the store's ListPatterns lookup.
--
-- All statements are idempotent (IF NOT EXISTS); 0007 auto-registers via the
-- embedded migrations/*.sql runner (do NOT edit migrate.go).

CREATE TABLE IF NOT EXISTS repo_ignore_rules (
    id         TEXT        NOT NULL PRIMARY KEY,
    tenant_id  TEXT        NOT NULL REFERENCES tenants (id) ON DELETE CASCADE,
    repo_id    TEXT        NOT NULL REFERENCES repos (id) ON DELETE CASCADE,
    pattern    TEXT        NOT NULL,
    purpose    TEXT        NOT NULL DEFAULT 'analysis',
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (repo_id, pattern, purpose)
);

-- ListPatterns lookup path: WHERE repo_id = $1 AND purpose = $2.
CREATE INDEX IF NOT EXISTS repo_ignore_rules_repo_purpose_idx
    ON repo_ignore_rules (repo_id, purpose);
