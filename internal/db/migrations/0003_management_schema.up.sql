-- 0003_management_schema.sql — the multi-tenant management plane.
--
-- tenants/users/tokens/repos/grants live in Postgres only (the bbolt backend
-- stays a mapping-only single-tenant escape hatch — no management tables there).
--
-- IDs are TEXT PKs (UUIDs generated application-side by tenancy.newID) rather
-- than uuid columns + a DB extension, to avoid a hard dependency on pgcrypto /
-- uuid-ossp being installed on the target Postgres. Application-generated IDs
-- keep the schema portable across managed Postgres flavors.
--
-- FKs cascade on delete where the child has no meaning without its parent:
-- deleting a tenant removes its users/repos; deleting a user removes its
-- tokens/grants; deleting a repo removes its grants.

CREATE TABLE IF NOT EXISTS tenants (
    id         TEXT        NOT NULL PRIMARY KEY,
    slug       TEXT        NOT NULL UNIQUE,
    name       TEXT        NOT NULL DEFAULT '',
    created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE IF NOT EXISTS users (
    id         TEXT        NOT NULL PRIMARY KEY,
    tenant_id  TEXT        NOT NULL REFERENCES tenants (id) ON DELETE CASCADE,
    email      TEXT        NOT NULL,
    role       TEXT        NOT NULL DEFAULT 'member',
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (tenant_id, email)
);

CREATE TABLE IF NOT EXISTS tokens (
    id           TEXT        NOT NULL PRIMARY KEY,
    user_id      TEXT        NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    token_hash   TEXT        NOT NULL UNIQUE,
    name         TEXT        NOT NULL DEFAULT '',
    scopes       TEXT[]      NOT NULL DEFAULT '{}',
    expires_at   TIMESTAMPTZ,
    created_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    last_used_at TIMESTAMPTZ
);

CREATE TABLE IF NOT EXISTS repos (
    id         TEXT        NOT NULL PRIMARY KEY,
    tenant_id  TEXT        NOT NULL REFERENCES tenants (id) ON DELETE CASCADE,
    path       TEXT        NOT NULL,
    upstream   TEXT        NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (tenant_id, path)
);

CREATE TABLE IF NOT EXISTS grants (
    id         TEXT        NOT NULL PRIMARY KEY,
    user_id    TEXT        NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    repo_id    TEXT        NOT NULL REFERENCES repos (id) ON DELETE CASCADE,
    permission TEXT        NOT NULL CHECK (permission IN ('read', 'write')),
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (user_id, repo_id)
);

-- Auth lookup path (Phase 11): FindByHash joins tokens -> users -> tenants.
-- token_hash already UNIQUE; index user_id for the join and the cascade scan.
CREATE INDEX IF NOT EXISTS tokens_user_id_idx ON tokens (user_id);

-- RBAC lookup path (Phase 12): GrantRepo.Check filters by (user_id, repo_id),
-- already covered by the UNIQUE(user_id, repo_id) constraint's index.
