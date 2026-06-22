-- 0008_session_auth.sql — console session auth persistence foundation.
--
-- Two parts, both idempotent (IF NOT EXISTS), auto-registered by the embedded
-- migrations/*.sql runner via the 0008 numeric prefix (do NOT edit migrate.go).
--
-- (1) users.password_hash — a NULLABLE TEXT column.
--     The value is an opaque argon2id-encoded string set by the local-password
--     provider (Plan 02); this migration only carves out its home. It is
--     deliberately NULLABLE with NO DEFAULT and NO backfill because:
--       * existing rows are PAT-only users that have never had a local
--         password — they stay NULL,
--       * the invite-before-set-password flow creates a user before any
--         password exists, so a NULL hash is the natural "no local password
--         set" sentinel,
--       * future SSO/OIDC users will authenticate without ever owning a local
--         password.
--     A NULL hash means "cannot authenticate by password" — the local-password
--     provider treats it as a hard auth failure, never as an empty password.
--     password_hash is SECRET material: it is never logged and never serialized
--     into any DTO.
--
-- (2) sessions — server-side session storage for the console session-cookie
--     auth (Plan 03). One row per live browser session, scoped to exactly one
--     (user, tenant):
--       id                  — the opaque session id and TEXT PRIMARY KEY. The
--                             value itself is a high-entropy CSPRNG secret minted
--                             app-side by the session service (Plan 03); this
--                             column merely stores it. SECRET material: never
--                             logged.
--       user_id             — owning user; FK -> users(id) ON DELETE CASCADE.
--       tenant_id           — owning tenant; sessions are tenant-scoped exactly
--                             like every other management table. FK ->
--                             tenants(id) ON DELETE CASCADE. Deleting either the
--                             user or the tenant structurally purges the session,
--                             so an orphaned / cross-tenant session is impossible.
--       csrf_token          — per-session CSRF secret for the double-submit
--                             pattern (Plan 03). SECRET material: never logged.
--       created_at          — mint time.
--       last_seen_at        — last activity; advanced by the idle-window touch.
--       idle_expires_at     — sliding idle deadline; bumped on each touch.
--       absolute_expires_at — hard ceiling; never extended (caps session
--                             liveness regardless of activity).
--       revoked_at          — server-side logout / rotation marker; NULL while
--                             live. Validity/expiry/revocation logic lives in the
--                             Plan 03 session service, NOT in the schema or DAL.
--       user_agent/client_ip — best-effort request provenance for the session
--                             list UI; default '' so a caller may omit them.
--
--     sessions_user_id_idx          serves per-user revocation/listing
--                                   (RevokeAllForUser, the session-list UI).
--     sessions_absolute_expires_at_idx serves the housekeeping expiry sweep
--                                   (DeleteExpired).

ALTER TABLE users ADD COLUMN IF NOT EXISTS password_hash TEXT;

CREATE TABLE IF NOT EXISTS sessions (
    id                  TEXT        NOT NULL PRIMARY KEY,
    user_id             TEXT        NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    tenant_id           TEXT        NOT NULL REFERENCES tenants (id) ON DELETE CASCADE,
    csrf_token          TEXT        NOT NULL,
    created_at          TIMESTAMPTZ NOT NULL DEFAULT now(),
    last_seen_at        TIMESTAMPTZ NOT NULL DEFAULT now(),
    idle_expires_at     TIMESTAMPTZ NOT NULL,
    absolute_expires_at TIMESTAMPTZ NOT NULL,
    revoked_at          TIMESTAMPTZ,
    user_agent          TEXT        NOT NULL DEFAULT '',
    client_ip           TEXT        NOT NULL DEFAULT ''
);

-- Per-user revocation/listing path: WHERE user_id = $1.
CREATE INDEX IF NOT EXISTS sessions_user_id_idx ON sessions (user_id);

-- Expiry-sweep path: WHERE absolute_expires_at < $1.
CREATE INDEX IF NOT EXISTS sessions_absolute_expires_at_idx ON sessions (absolute_expires_at);
