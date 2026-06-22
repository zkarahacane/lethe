-- 0001_mappings.sql — adopt the pre-existing mappings table.
--
-- This is the verbatim, idempotent DDL formerly bootstrapped inline by
-- internal/mapping/postgres.go (createTableSQL + createIndexSQL). Moving it
-- under the migrator means a single owner manages the whole Postgres schema,
-- while existing databases — already carrying this exact table and index — are
-- unaffected: every statement is IF NOT EXISTS, so applying 0001 to a populated
-- DB is a no-op that simply records version 1 in schema_migrations.
--
-- (category, original) is the natural primary key: one original per category
-- maps to exactly one fake. The global UNIQUE INDEX on fake is the SQL-layer
-- enforcement of the cross-category bijection invariant (see postgres.go Put).

CREATE TABLE IF NOT EXISTS mappings (
    category   TEXT NOT NULL,
    original   TEXT NOT NULL,
    fake       TEXT NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (category, original)
);

CREATE UNIQUE INDEX IF NOT EXISTS mappings_fake_uniq ON mappings (fake);
