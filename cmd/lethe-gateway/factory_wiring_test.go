// Tests that lock the Phase 02.1 mapping-store wiring change at
// cmd/lethe-gateway/main.go Step 5.
//
// Until plan 02.1 ships, main.go:98 calls mapping.Open directly with a
// hard-coded bolt path. After plan 02.1, Step 5 calls mapping.New(ctx,
// cacheDir) which dispatches by LETHE_MAPPING_BACKEND. The tests below
// exercise the NEW behaviour:
//
//   - With LETHE_MAPPING_BACKEND=postgres and no PG* env, run(ctx) must
//     fail at the factory's PGHOST gate (RESEARCH §"Pitfalls" empty-DSN
//     mitigation). Failure message must contain the substring "PGHOST"
//     and the existing "open mapping store" wrap from main.go.
//   - With LETHE_MAPPING_BACKEND=sqlite (invalid), run(ctx) must fail
//     with the factory's invalid-backend message — substring
//     "LETHE_MAPPING_BACKEND" present in the error.
//
// These tests will fail (RED) until main.go Step 5 calls mapping.New
// instead of mapping.Open. Once the wiring change lands, they pass
// (GREEN) and lock the contract against future refactors that might
// silently revert to mapping.Open and reintroduce the empty-DSN gotcha.
package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// clearPGEnv mirrors the helper used in internal/mapping/factory_test.go.
// Without this, a contributor laptop that already exports PGHOST/PGDATABASE
// for an unrelated project would leak into the gateway's Step-5 gate.
func clearPGEnv(t *testing.T) {
	t.Helper()
	for _, v := range []string{
		"PGHOST", "PGPORT", "PGUSER", "PGPASSWORD", "PGDATABASE", "PGSSLMODE",
		"PGCONNECT_TIMEOUT", "PGSERVICE", "PGSERVICEFILE", "PGPASSFILE",
	} {
		t.Setenv(v, "")
	}
}

// TestRun_PostgresBackendMissingPGHOST verifies that selecting the
// postgres backend without PGHOST causes run(ctx) to fail at the
// factory's PG* completeness gate BEFORE any bolt file is created.
//
// This locks the CONTEXT D-03 + RESEARCH §"Pitfalls" contract: the
// empty-DSN gotcha mitigation lives in the factory, not in PostgresStore,
// and the gateway's Step-5 wrap (gateway: open mapping store: ...) still
// fires around the factory's error.
func TestRun_PostgresBackendMissingPGHOST(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("test requires a unix-style tmp path")
	}

	t.Setenv("LETHE_SECRET", "test-secret-for-postgres-pghost-gate")
	clearPGEnv(t)
	t.Setenv("LETHE_MAPPING_BACKEND", "postgres")

	cacheDir := t.TempDir()
	t.Setenv("LETHE_CACHE_DIR", cacheDir)

	// Provide a valid config dir so the test fails specifically at Step 5,
	// not earlier at the repos.yaml gate.
	configDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(configDir, "repos.yaml"), []byte("repos: []\n"), 0600))
	t.Setenv("LETHE_CONFIG_DIR", configDir)

	// 5s deadline ensures the test does NOT hang if the wiring change is
	// missing (the fallback path runs through Steps 6-11 and blocks on
	// <-ctx.Done() at Step 11). A correctly-wired run() returns the
	// PGHOST error in microseconds, well under the deadline.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	err := run(ctx)
	require.Error(t, err, "run() must reject postgres backend with empty PGHOST")
	require.False(t, errors.Is(err, context.DeadlineExceeded),
		"run() hit the test deadline — Step 5 likely still uses mapping.Open and ignored LETHE_MAPPING_BACKEND")
	assert.Contains(t, err.Error(), "PGHOST",
		"error must surface the factory's PGHOST gate message")
	assert.Contains(t, err.Error(), "open mapping store",
		"error must keep the gateway Step-5 wrap so log greps still work")

	// Defense-in-depth: the bolt file must NOT have been created — Step 5
	// failed before the bolt branch could run.
	_, statErr := os.Stat(filepath.Join(cacheDir, "mapping.db"))
	assert.True(t, os.IsNotExist(statErr),
		"no bolt file may exist when postgres backend was selected and gate failed; statErr=%v", statErr)
}

// TestRun_InvalidBackend verifies the factory's invalid-backend gate is
// reachable from the gateway. The error must name LETHE_MAPPING_BACKEND
// verbatim so operators can grep their pod env.
func TestRun_InvalidBackend(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("test requires a unix-style tmp path")
	}

	t.Setenv("LETHE_SECRET", "test-secret-for-invalid-backend-gate")
	clearPGEnv(t)
	t.Setenv("LETHE_MAPPING_BACKEND", "sqlite")
	t.Setenv("LETHE_CACHE_DIR", t.TempDir())

	configDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(configDir, "repos.yaml"), []byte("repos: []\n"), 0600))
	t.Setenv("LETHE_CONFIG_DIR", configDir)

	// 5s deadline ensures the test does NOT hang if the wiring change is
	// missing — same rationale as TestRun_PostgresBackendMissingPGHOST.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	err := run(ctx)
	require.Error(t, err, "run() must reject invalid LETHE_MAPPING_BACKEND value")
	require.False(t, errors.Is(err, context.DeadlineExceeded),
		"run() hit the test deadline — Step 5 likely still uses mapping.Open and ignored LETHE_MAPPING_BACKEND")
	assert.Contains(t, err.Error(), "LETHE_MAPPING_BACKEND",
		"error must name the env var so operators can grep their config")
	assert.Contains(t, err.Error(), "open mapping store",
		"error must keep the gateway Step-5 wrap")
}
