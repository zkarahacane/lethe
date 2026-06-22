// Package mapping_test — black-box tests for the env-var-driven factory
// introduced in Phase 02.1 (CONTEXT D-01..D-04).
//
// These tests exercise the factory's gate logic without touching either
// backend's I/O path:
//
//   - Invalid LETHE_MAPPING_BACKEND values must abort with an error that
//     names the env var and lists the valid values (D-03 fail-fast).
//   - Unset LETHE_MAPPING_BACKEND must take the postgres branch (D-02 —
//     the proof point is that the test fails at the PGHOST gate, NOT at
//     the invalid-backend gate).
//   - The postgres branch (explicit or default) must reject empty PGHOST
//     or empty PGDATABASE BEFORE delegating to NewPostgresStore — this
//     mitigates the RESEARCH §"Pitfalls" empty-DSN gotcha where
//     pgxpool.New silently connects to localhost:5432 as $USER.
//   - The bolt branch must construct a working store at
//     cacheDir/mapping.db with no observable change in path semantics
//     vs the previous gateway call site (main.go:98 pre-Phase 02.1).
//
// V-4 (full env-matrix) and V-5 (unreachable PG) land in plan 03 with the
// testcontainers harness; this file ships the static gates that do not
// require a live Postgres.
//
// Env-hygiene discipline (WR-06): every test in this package that exercises
// the factory MUST start with `clearPGEnv(t)` BEFORE any `t.Setenv` for the
// scenario it cares about. TestMain in postgres_test.go exports container
// PG* vars at package startup and does NOT clean them up; without
// clearPGEnv the test would inherit the testcontainers DSN and the
// scenario under test would not be what the operator reads. Existing tests
// follow this rule — keep it intact when adding new tests.
package mapping_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zkarahacane/lethe/internal/mapping"
)

// clearPGEnv resets the libpq env vars that pgxpool.ParseConfig("") reads
// internally. Without this, a contributor laptop that already exports
// PGHOST/PGDATABASE for an unrelated project would leak into the factory's
// empty-DSN gate and produce flaky results across machines.
//
// t.Setenv("X", "") restores the prior value on test end, so this is safe
// to call from any test that constructs the factory.
func clearPGEnv(t *testing.T) {
	t.Helper()
	for _, v := range []string{
		"PGHOST", "PGPORT", "PGUSER", "PGPASSWORD", "PGDATABASE", "PGSSLMODE",
		"PGCONNECT_TIMEOUT", "PGSERVICE", "PGSERVICEFILE", "PGPASSFILE",
	} {
		t.Setenv(v, "")
	}
}

// TestNew_InvalidBackend verifies that an unrecognised LETHE_MAPPING_BACKEND
// value aborts with an error that names the env var and lists the valid
// values (CONTEXT D-03 strict fail-fast).
func TestNew_InvalidBackend(t *testing.T) {
	clearPGEnv(t)
	t.Setenv("LETHE_MAPPING_BACKEND", "sqlite")

	store, err := mapping.New(context.Background(), t.TempDir())
	require.Error(t, err, "factory must reject unknown backend values")
	assert.Nil(t, store, "no partially-constructed store on error (D-03)")
	assert.Contains(t, err.Error(), "LETHE_MAPPING_BACKEND",
		"error must name the env var so operators can grep their config")
	assert.Contains(t, err.Error(), "bolt",
		"error must list valid value 'bolt'")
	assert.Contains(t, err.Error(), "postgres",
		"error must list valid value 'postgres'")
}

// TestNew_UnsetDefaultsToPostgres locks CONTEXT D-02: an unset
// LETHE_MAPPING_BACKEND takes the postgres branch.
//
// The proof point is that the call fails at the PGHOST gate (the second
// gate, postgres-specific) rather than at the invalid-backend gate (the
// first gate). If D-02 ever regressed to "default = bolt", the call
// would succeed against the bolt branch and this test would fail.
func TestNew_UnsetDefaultsToPostgres(t *testing.T) {
	clearPGEnv(t)
	t.Setenv("LETHE_MAPPING_BACKEND", "")

	store, err := mapping.New(context.Background(), t.TempDir())
	require.Error(t, err, "postgres branch must fail when PGHOST is unset")
	assert.Nil(t, store)
	assert.Contains(t, err.Error(), "PGHOST",
		"unset LETHE_MAPPING_BACKEND must take the postgres branch (D-02) — "+
			"failure must surface the PG* gate, not the backend gate")
}

// TestNew_PostgresMissingPGHOST locks the empty-DSN gotcha mitigation
// (RESEARCH §"Pitfalls"). When LETHE_MAPPING_BACKEND=postgres but PGHOST
// is empty, the factory MUST fail before delegating to NewPostgresStore;
// otherwise pgxpool silently constructs a config pointing at
// localhost:5432 as $(whoami) and the failure surfaces as a 5-second
// connection-refused instead of an immediate config error.
func TestNew_PostgresMissingPGHOST(t *testing.T) {
	clearPGEnv(t)
	t.Setenv("LETHE_MAPPING_BACKEND", "postgres")
	t.Setenv("PGDATABASE", "lethe")
	// PGHOST intentionally left empty.

	store, err := mapping.New(context.Background(), t.TempDir())
	require.Error(t, err, "explicit postgres backend must reject empty PGHOST")
	assert.Nil(t, store)
	assert.Contains(t, err.Error(), "PGHOST",
		"error must name the missing env var verbatim")
}

// TestNew_PostgresMissingPGDATABASE mirrors TestNew_PostgresMissingPGHOST
// for the other half of the libpq completeness check.
func TestNew_PostgresMissingPGDATABASE(t *testing.T) {
	clearPGEnv(t)
	t.Setenv("LETHE_MAPPING_BACKEND", "postgres")
	t.Setenv("PGHOST", "127.0.0.1")
	// PGDATABASE intentionally left empty.

	store, err := mapping.New(context.Background(), t.TempDir())
	require.Error(t, err, "explicit postgres backend must reject empty PGDATABASE")
	assert.Nil(t, store)
	assert.Contains(t, err.Error(), "PGDATABASE",
		"error must name the missing env var verbatim")
}

// TestNew_BoltBranch verifies that LETHE_MAPPING_BACKEND=bolt constructs a
// working store at cacheDir/mapping.db and that the file actually appears
// on disk. The path semantics MUST match the pre-Phase 02.1 gateway call
// site (cmd/lethe-gateway/main.go:98) so no operator's mapping file moves.
func TestNew_BoltBranch(t *testing.T) {
	clearPGEnv(t)
	t.Setenv("LETHE_MAPPING_BACKEND", "bolt")
	cacheDir := t.TempDir()

	store, err := mapping.New(context.Background(), cacheDir)
	require.NoError(t, err, "bolt branch must construct without error")
	require.NotNil(t, store)
	t.Cleanup(func() { _ = store.Close() })

	// The file must exist at the expected path (path semantics from
	// the pre-Phase 02.1 main.go:98 call site).
	_, statErr := os.Stat(filepath.Join(cacheDir, "mapping.db"))
	assert.NoError(t, statErr, "bolt branch must create mapping.db inside cacheDir")
}

// TestNew_BoltBranchRoundTrip verifies that the value returned by the
// factory actually satisfies the engine.Store contract end-to-end — the
// factory's return type (mapping.Store local alias) MUST be structurally
// compatible with engine.Store so engine.New accepts it at the gateway's
// next step (main.go:106).
//
// This catches a regression where someone narrows the return type alias
// to fewer methods than engine.Store requires.
func TestNew_BoltBranchRoundTrip(t *testing.T) {
	clearPGEnv(t)
	t.Setenv("LETHE_MAPPING_BACKEND", "bolt")

	store, err := mapping.New(context.Background(), t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	// Exercise every method on the Store interface to verify the alias
	// covers the full surface.
	require.NoError(t, store.Put("app.prod.company.internal", "atlas.north.horizon.local", mapping.CategoryFQDN))

	fake, found, err := store.Get("app.prod.company.internal")
	require.NoError(t, err)
	assert.True(t, found)
	assert.Equal(t, "atlas.north.horizon.local", fake)

	original, found, err := store.GetReverse("atlas.north.horizon.local")
	require.NoError(t, err)
	assert.True(t, found)
	assert.Equal(t, "app.prod.company.internal", original)

	entries, err := store.List()
	require.NoError(t, err)
	assert.Len(t, entries, 1)

	exported, err := store.Export()
	require.NoError(t, err)
	assert.Len(t, exported, 1)
}

// TestNew_CloseIsIdempotent verifies the close-twice contract via the
// factory-returned interface. Both backend implementations guarantee
// idempotent Close (mapping.go:49-60 and postgres.go:336-345); the
// factory must surface that guarantee through its return type.
func TestNew_CloseIsIdempotent(t *testing.T) {
	clearPGEnv(t)
	t.Setenv("LETHE_MAPPING_BACKEND", "bolt")

	store, err := mapping.New(context.Background(), t.TempDir())
	require.NoError(t, err)

	require.NoError(t, store.Close(), "first Close must succeed")
	require.NoError(t, store.Close(), "second Close must be a no-op (idempotent)")
}

// ----- V-4 / V-5 from 02.1-RESEARCH.md §Validation Architecture --------
//
// The individual TestNew_* tests above (from plan 02.1-02) lock the same
// gates one-at-a-time. The table-driven TestNew_EnvMatrix below packages
// the full 5-row matrix into a single test for the V-4 acceptance
// criterion in plan 02.1-03. Both forms coexist intentionally:
//   - The named-test form is easier to find via `go test -run TestNew_X`
//     and surfaces a regression as a single FAIL line.
//   - The table-driven form is the plan-mandated V-4 shape and exercises
//     the gate sequence in a single test binary invocation.
//
// TestNew_PostgresUnreachable (V-5) does not duplicate anything from
// plan 02.1-02 — it requires actual network I/O (connect-refused to a
// closed port) which the static-gate tests above intentionally never
// exercise. The 6-second elapsed bound enforces the 5s ping budget
// from RESEARCH §"Pool Defaults".

// TestNew_EnvMatrix — V-4 from RESEARCH.md §Validation Architecture.
//
// Five rows covering the full factory dispatch surface:
//
//  1. Invalid backend — wraps the substring "LETHE_MAPPING_BACKEND" so
//     operators can grep their pod env (CONTEXT D-03).
//  2. Explicit "bolt" — happy-path file creation under cacheDir.
//  3. Explicit "postgres" missing PGHOST — empty-DSN gotcha gate fires
//     before pgxpool.ParseConfig wanders into localhost:5432.
//  4. Explicit "postgres" missing PGDATABASE — second half of the gate.
//  5. Unset LETHE_MAPPING_BACKEND — proves D-02 (default=postgres) by
//     failing at the PGHOST gate (the postgres-branch gate) rather than
//     the invalid-backend default switch branch.
//
// This test does NOT require Postgres — every postgres case fails at the
// env-completeness gate BEFORE NewPostgresStore is called, so the test
// is fully runnable on a Docker-less / Postgres-less developer box.
func TestNew_EnvMatrix(t *testing.T) {
	cases := []struct {
		name       string
		backend    string // value for LETHE_MAPPING_BACKEND ("" = unset)
		pgHost     string
		pgDB       string
		wantErr    bool
		wantErrSub string
		wantBoltDB bool // expect a bolt file under cacheDir
	}{
		{
			name:       "invalid backend",
			backend:    "sqlite",
			wantErr:    true,
			wantErrSub: "LETHE_MAPPING_BACKEND",
		},
		{
			name:       "bolt explicit",
			backend:    "bolt",
			wantBoltDB: true,
		},
		{
			name:       "postgres missing PGHOST",
			backend:    "postgres",
			pgDB:       "lethe",
			wantErr:    true,
			wantErrSub: "PGHOST",
		},
		{
			name:       "postgres missing PGDATABASE",
			backend:    "postgres",
			pgHost:     "127.0.0.1",
			wantErr:    true,
			wantErrSub: "PGDATABASE",
		},
		{
			// Proves CONTEXT D-02: unset → postgres branch.
			// The failure surfaces at the PGHOST gate (postgres-specific)
			// rather than the invalid-backend default branch.
			name:       "unset defaults to postgres (D-02)",
			backend:    "",
			wantErr:    true,
			wantErrSub: "PGHOST",
		},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			clearPGEnv(t)
			t.Setenv("LETHE_MAPPING_BACKEND", tc.backend)
			t.Setenv("PGHOST", tc.pgHost)
			t.Setenv("PGDATABASE", tc.pgDB)
			cacheDir := t.TempDir()

			store, err := mapping.New(context.Background(), cacheDir)
			if tc.wantErr {
				require.Error(t, err, "case %q must return an error", tc.name)
				assert.Contains(t, err.Error(), tc.wantErrSub,
					"error must contain %q", tc.wantErrSub)
				assert.Nil(t, store, "no partially-constructed store on error (D-03)")
				return
			}
			require.NoError(t, err)
			require.NotNil(t, store)
			t.Cleanup(func() { _ = store.Close() })
			if tc.wantBoltDB {
				_, statErr := os.Stat(filepath.Join(cacheDir, "mapping.db"))
				require.NoError(t, statErr, "bolt branch must create mapping.db inside cacheDir")
			}
		})
	}
}

// TestNew_PostgresUnreachable — V-5 from RESEARCH.md §Validation Architecture.
//
// Points PGHOST at 127.0.0.1:1 (closed port — connect-refused on every
// modern OS), forces PGCONNECT_TIMEOUT=2 (libpq env honoured natively by
// pgx). The factory MUST:
//   - return an error within the 5s ping budget (RESEARCH §"Pool Defaults"
//     opTimeout = 5s).
//   - return store == nil (no partially-constructed store leaks past the
//     fail-fast gate, CONTEXT D-03).
//
// The 6-second bound = 5s pgx ping ceiling + 1s slack for test scheduler
// jitter (rapid GC pauses, container overhead on shared CI). If this
// elapsed bound starts flaking, the right answer is to investigate the
// ping path, not to widen the bound — anything past 5s is a real bug.
//
// This test does NOT require a live Postgres or Docker — connect-refused
// happens on every developer box because port 1 is reserved and never
// open. The test runs in <100ms typical, hard ceiling 6s.
func TestNew_PostgresUnreachable(t *testing.T) {
	clearPGEnv(t)
	t.Setenv("LETHE_MAPPING_BACKEND", "postgres")
	t.Setenv("PGHOST", "127.0.0.1")
	t.Setenv("PGPORT", "1") // closed port — connect-refused on every OS
	t.Setenv("PGDATABASE", "lethe")
	t.Setenv("PGUSER", "lethe")
	t.Setenv("PGCONNECT_TIMEOUT", "2")
	// Lock the failure mode to connect-refused (WR-06). clearPGEnv unsets
	// PGSSLMODE, but on a host where PGSSLMODE=require leaks in from a
	// shell init script, the test would fail at TLS handshake instead of
	// connect-refused — a confusing diagnostic. Pin it explicitly.
	t.Setenv("PGSSLMODE", "disable")

	start := time.Now()
	store, err := mapping.New(context.Background(), t.TempDir())
	elapsed := time.Since(start)

	require.Error(t, err, "unreachable postgres must fail")
	assert.Nil(t, store, "no partially-constructed store on error (D-03)")
	assert.Less(t, elapsed, 6*time.Second,
		"fail-fast inside the 5s ping budget (elapsed=%s)", elapsed)
}
