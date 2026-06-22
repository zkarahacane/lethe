-- 0010_push_verification.up.sql — push-trust signals + held-push capture
-- (Phase 29 — Maturity-Gated Push-Side Verification).
--
-- push_maturity persists the raw push-trust SIGNALS only (D-02): a clean-push
-- counter plus three timestamps. The discrete LOW/HIGH state is DERIVED on read
-- by internal/pushverify.Derive (D-01) — deliberately NOT stored, so the
-- persisted row can never drift from the derivation formula. Follows the 0006
-- mapping_stats template: tenant FK + repo FK each cascading on delete,
-- composite primary key, all statements idempotent (IF NOT EXISTS).
--
--   clean_push_count      — count of clean approved pushes; incremented under a
--                           SELECT ... FOR UPDATE transaction so two concurrent
--                           approvals never lose an increment
--   last_freeze_at        — when the mapping table last changed; a freeze breaks
--                           stability until a NEW clean push lands (D-01)
--   last_clean_push_at    — when the last clean approved push landed
--   roundtrip_verified_at — when the round-trip proof last ran for the current
--                           frozen table; must be >= last_freeze_at to count
--
-- pending_push materializes EVERYTHING the review + replay needs AT HOLD TIME
-- (D-04): git wipes the quarantine objects when the pre-receive hook rejects,
-- so nothing is recomputable after the held verdict returns. The row carries
-- the exact refspecs, the ref tuples, the resolved shadow-side commit OIDs
-- (one per refspec — the ForwardHeldPush staleness probe), the real-side
-- parent OID, and the materialized fake→real diff payload. The forward target
-- URL and its secret are deliberately ABSENT — both are resolved fresh at
-- forward time, which also survives rotation between hold and approval.
--
--   push_id         — application-generated uuid string, the row identity
--   req_id          — the gateway request id of the held push (audit join key)
--   client_identity — the authenticated pusher (display + audit)
--   refspecs        — JSONB array of the exact refspec strings, incl. any
--                     force '+' prefix
--   ref_tuples      — JSONB array of {name, old, new} for audit + display
--   shadow_news     — JSONB array of resolved shadow-side commit OIDs
--   real_parent     — the real-side parent OID the diff was computed against
--   diff            — the materialized fake→real payload (bounded at capture)
--
-- All statements are idempotent (IF NOT EXISTS); 0010 auto-registers via the
-- embedded migrations/*.sql runner (do NOT edit migrate.go).

CREATE TABLE IF NOT EXISTS push_maturity (
    tenant_id             TEXT        NOT NULL REFERENCES tenants (id) ON DELETE CASCADE,
    repo_id               TEXT        NOT NULL REFERENCES repos (id) ON DELETE CASCADE,
    clean_push_count      BIGINT      NOT NULL DEFAULT 0,
    last_freeze_at        TIMESTAMPTZ,
    last_clean_push_at    TIMESTAMPTZ,
    roundtrip_verified_at TIMESTAMPTZ,
    updated_at            TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (tenant_id, repo_id)
);

CREATE TABLE IF NOT EXISTS pending_push (
    push_id         TEXT        PRIMARY KEY,
    tenant_id       TEXT        NOT NULL REFERENCES tenants (id) ON DELETE CASCADE,
    repo_id         TEXT        NOT NULL REFERENCES repos (id) ON DELETE CASCADE,
    req_id          TEXT        NOT NULL,
    client_identity TEXT        NOT NULL,
    refspecs        JSONB       NOT NULL,
    ref_tuples      JSONB       NOT NULL,
    shadow_news     JSONB       NOT NULL DEFAULT '[]'::jsonb,
    real_parent     TEXT        NOT NULL DEFAULT '',
    diff            JSONB       NOT NULL,
    held_at         TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- Oldest-first pending list per repo (review queue ordering).
CREATE INDEX IF NOT EXISTS pending_push_repo_idx
    ON pending_push (tenant_id, repo_id, held_at);
