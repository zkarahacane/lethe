-- 0004_repos_upstream_credential.sql — per-repo upstream auth (Phase 15).
--
-- Adds the columns the gateway needs to authenticate to a private real
-- upstream at clone/push time (MGMT-06, D-03/D-04):
--
--   upstream_auth_type  — how the gateway authenticates to the upstream:
--                         'public' (no credential, current behavior),
--                         'token'  (an HTTPS PAT held in upstream_credential),
--                         'ssh_key' RESERVED for forward-compat (D-02) — no UI
--                                   exposes it and no SSH transport is built
--                                   this phase; the value is reserved only so a
--                                   later migration need not relax the CHECK.
--   upstream_credential — opaque AES-256-GCM ciphertext (nonce || ciphertext ||
--                         tag) of the upstream token, produced by
--                         internal/crypto. NULL when public. The plaintext
--                         credential is NEVER written here and never serialized
--                         into any DTO (D-04).
--
-- Both ALTERs are idempotent (ADD COLUMN IF NOT EXISTS) and mirror the
-- CHECK (... IN (...)) convention used for grants.permission in 0003.

ALTER TABLE repos ADD COLUMN IF NOT EXISTS upstream_auth_type TEXT NOT NULL DEFAULT 'public'
    CHECK (upstream_auth_type IN ('public', 'token', 'ssh_key'));  -- ssh_key reserved (D-02), no transport built

ALTER TABLE repos ADD COLUMN IF NOT EXISTS upstream_credential BYTEA;  -- AES-256-GCM ciphertext||nonce; NULL when public
