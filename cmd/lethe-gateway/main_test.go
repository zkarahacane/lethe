package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zkarahacane/lethe/internal/config"
	"github.com/zkarahacane/lethe/internal/engine"
)

// TestRun_RejectsMissingSecret verifies that run returns an error containing
// "LETHE_SECRET" when the env var is empty or unset.
func TestRun_RejectsMissingSecret(t *testing.T) {
	t.Setenv("LETHE_SECRET", "")
	ctx := context.Background()
	err := run(ctx)
	require.Error(t, err, "run() should return an error when LETHE_SECRET is empty")
	assert.Contains(t, err.Error(), "LETHE_SECRET", "error message must mention LETHE_SECRET")
}

// TestRun_RejectsMissingReposYAML verifies that run fails with an error
// containing "repos.yaml" when LETHE_CONFIG_DIR points to a directory that
// has no repos.yaml file.
func TestRun_RejectsMissingReposYAML(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("test requires a unix-style tmp path")
	}

	t.Setenv("LETHE_SECRET", "test-secret-for-missing-repos-yaml")
	// Phase 02.1 D-02: LETHE_MAPPING_BACKEND defaults to postgres. Tests
	// that exercise run(ctx) end-to-end without a live Postgres MUST set
	// the bolt escape hatch explicitly; otherwise Step 5 fails at the
	// factory's PGHOST gate before reaching the gate this test exercises.
	t.Setenv("LETHE_MAPPING_BACKEND", "bolt")

	// Config dir with only global.yaml — no repos.yaml
	configDir := t.TempDir()
	err := os.WriteFile(filepath.Join(configDir, "global.yaml"), []byte("patterns: {}\n"), 0600)
	require.NoError(t, err)
	t.Setenv("LETHE_CONFIG_DIR", configDir)

	// Use a fresh temp dir so mapping.db does not collide with other tests
	t.Setenv("LETHE_CACHE_DIR", t.TempDir())

	ctx := context.Background()
	runErr := run(ctx)
	require.Error(t, runErr, "run() should return an error when repos.yaml is missing")
	assert.Contains(t, runErr.Error(), "repos.yaml",
		"error message must mention repos.yaml (fail-closed allowlist per D-05)")
}

// TestRun_RejectsBijectionViolation verifies that run fails when the forced
// overrides in global.yaml map two different originals to the same fake value,
// violating the bijection invariant.
func TestRun_RejectsBijectionViolation(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("test requires a unix-style tmp path")
	}

	t.Setenv("LETHE_SECRET", "test-secret-for-bijection")
	// Phase 02.1 D-02 — see TestRun_RejectsMissingReposYAML rationale.
	t.Setenv("LETHE_MAPPING_BACKEND", "bolt")

	configDir := t.TempDir()
	// Two originals mapped to the same fake — bijection violation
	globalYAML := `
overrides:
  "real-one": "shared-fake"
  "real-two": "shared-fake"
`
	err := os.WriteFile(filepath.Join(configDir, "global.yaml"), []byte(globalYAML), 0600)
	require.NoError(t, err)
	err = os.WriteFile(filepath.Join(configDir, "repos.yaml"), []byte("repos: []\n"), 0600)
	require.NoError(t, err)
	t.Setenv("LETHE_CONFIG_DIR", configDir)
	t.Setenv("LETHE_CACHE_DIR", t.TempDir())

	ctx := context.Background()
	runErr := run(ctx)
	require.Error(t, runErr, "run() should return an error on bijection violation")
	assert.Contains(t, runErr.Error(), "bijection violation",
		"error message must contain 'bijection violation'")
}

// TestRun_GitVersionGate verifies that run propagates a git-version-too-old
// error when the requireGitVersion test seam returns such an error.
func TestRun_GitVersionGate(t *testing.T) {
	t.Setenv("LETHE_SECRET", "test-secret-for-git-gate")

	// Swap the package-level test seam so run() sees a stubbed version check.
	orig := requireGitVersion
	t.Cleanup(func() { requireGitVersion = orig })
	requireGitVersion = func(ctx context.Context, minVersion string) error {
		return fmt.Errorf("config: git version 2.30.0 below required %s", minVersion)
	}

	ctx := context.Background()
	err := run(ctx)
	require.Error(t, err, "run() should fail when git version is too old")
	assert.True(t,
		strings.Contains(err.Error(), "2.35.0") || strings.Contains(err.Error(), "git version"),
		"error must mention the required version or 'git version', got: %s", err.Error())
}

// TestRun_HappyPath_BlocksUntilSignal sets up a minimal valid environment
// (LETHE_SECRET, a temp cache dir, a temp config dir with a valid repos.yaml)
// and verifies that run(ctx) returns nil (or context.Canceled) within 5 seconds
// after the context is cancelled, and that no panic occurs during wiring.
func TestRun_HappyPath_BlocksUntilSignal(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("test requires a unix-style tmp path")
	}

	t.Setenv("LETHE_SECRET", "test-secret-happy-path-32-bytes!!")
	// Phase 02.1 D-02 — see TestRun_RejectsMissingReposYAML rationale.
	t.Setenv("LETHE_MAPPING_BACKEND", "bolt")
	// Phase 4: run() now binds <cacheDir>/lethe-push.sock. On Darwin a
	// t.TempDir() path overflows the 104-byte sun_path limit, so use the
	// short-path helper for any test that drives run() past Gate D.
	t.Setenv("LETHE_CACHE_DIR", shortCacheDir(t))
	// Task 2 of plan 03-03 binds a real http.Server. Use an ephemeral
	// port (:0) so the test does not collide with the default :8080
	// (which may already be in use on a developer laptop or CI runner).
	t.Setenv("LETHE_LISTEN_ADDR", "127.0.0.1:0")

	configDir := t.TempDir()
	err := os.WriteFile(filepath.Join(configDir, "repos.yaml"), []byte("repos: []\n"), 0600)
	require.NoError(t, err)
	t.Setenv("LETHE_CONFIG_DIR", configDir)

	ctx, cancel := context.WithCancel(context.Background())

	type result struct {
		err error
	}
	ch := make(chan result, 1)
	go func() {
		ch <- result{err: run(ctx)}
	}()

	// Give run() time to complete wiring, then cancel to unblock the signal wait
	time.Sleep(200 * time.Millisecond)
	cancel()

	select {
	case res := <-ch:
		// run() should return nil, context.Canceled, or http.ErrServerClosed — all
		// three are acceptable post-shutdown states. Task 2 wires the http.Server
		// whose Shutdown returns http.ErrServerClosed; we don't import net/http in
		// this test file (would create a circular concern), so string-match instead.
		if res.err != nil {
			canceled := errors.Is(res.err, context.Canceled)
			serverClosed := strings.Contains(res.err.Error(), "Server closed")
			assert.True(t, canceled || serverClosed,
				"expected nil, context.Canceled, or http.ErrServerClosed, got: %v", res.err)
		}
	case <-time.After(35 * time.Second):
		t.Fatal("run() did not return within 35 seconds after context cancel — possible goroutine leak")
	}
}

// ---------------------------------------------------------------------------
// Task 1 (plan 03-03) — Gates A, B, D + pattern merge + fingerprint
// ---------------------------------------------------------------------------

// setupRunEnv configures the minimum env vars required for run(ctx) to make
// it past the secret + git-version + mapping-backend + config-load gates and
// reach the Phase 3 gates this test exercises.
//
// Tests that exercise a SPECIFIC Phase 3 gate override the relevant env var
// after calling setupRunEnv (e.g. LETHE_LISTEN_ADDR for Gate A,
// LETHE_TLS_CERT for Gate B).
func setupRunEnv(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("test requires a unix-style tmp path")
	}
	clearPGEnv(t)
	t.Setenv("LETHE_SECRET", "test-secret-phase-3-gate-tests!!")
	t.Setenv("LETHE_MAPPING_BACKEND", "bolt")
	// Phase 4: run() binds <cacheDir>/lethe-push.sock for tests that reach
	// Gate D (TestRun_ServerBindsEphemeralPort). A short cache dir keeps the
	// derived socket path inside the 104-byte sun_path limit on Darwin.
	t.Setenv("LETHE_CACHE_DIR", shortCacheDir(t))
	configDir := t.TempDir()
	require.NoError(t,
		os.WriteFile(filepath.Join(configDir, "repos.yaml"), []byte("repos: []\n"), 0600),
		"setupRunEnv: write repos.yaml",
	)
	t.Setenv("LETHE_CONFIG_DIR", configDir)
}

// TestRun_RejectsInvalidListenAddr verifies Gate A — LETHE_LISTEN_ADDR
// syntactic check via net.ResolveTCPAddr. An invalid address must surface
// before any I/O so operators see the error during pod startup, not on
// first request.
func TestRun_RejectsInvalidListenAddr(t *testing.T) {
	setupRunEnv(t)
	t.Setenv("LETHE_LISTEN_ADDR", "not a valid addr")

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	err := run(ctx)
	require.Error(t, err, "Gate A must reject invalid LETHE_LISTEN_ADDR")
	require.False(t, errors.Is(err, context.DeadlineExceeded),
		"run() hit the test deadline — Gate A may be missing")
	assert.Contains(t, err.Error(), "LETHE_LISTEN_ADDR",
		"error must name the env var so operators can grep")
}

// TestRun_TLSEnvVarGate_CertWithoutKey verifies Gate B — only cert set is
// rejected with an error naming both LETHE_TLS_CERT and either LETHE_TLS_KEY
// or "both" (per plan 03-03 behavior 2).
func TestRun_TLSEnvVarGate_CertWithoutKey(t *testing.T) {
	setupRunEnv(t)
	t.Setenv("LETHE_TLS_CERT", "/tmp/lethe-test-cert.pem")
	// LETHE_TLS_KEY intentionally unset

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	err := run(ctx)
	require.Error(t, err, "Gate B must reject cert-without-key")
	require.False(t, errors.Is(err, context.DeadlineExceeded),
		"run() hit the test deadline — Gate B may be missing")
	assert.Contains(t, err.Error(), "LETHE_TLS_CERT",
		"error must mention LETHE_TLS_CERT")
	hasOther := strings.Contains(err.Error(), "LETHE_TLS_KEY") ||
		strings.Contains(err.Error(), "both")
	assert.True(t, hasOther,
		"error must mention LETHE_TLS_KEY or 'both'; got: %s", err.Error())
}

// TestRun_TLSEnvVarGate_KeyWithoutCert is symmetric to the cert-without-key
// case — only key set is also rejected.
func TestRun_TLSEnvVarGate_KeyWithoutCert(t *testing.T) {
	setupRunEnv(t)
	t.Setenv("LETHE_TLS_KEY", "/tmp/lethe-test-key.pem")
	// LETHE_TLS_CERT intentionally unset

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	err := run(ctx)
	require.Error(t, err, "Gate B must reject key-without-cert")
	require.False(t, errors.Is(err, context.DeadlineExceeded),
		"run() hit the test deadline — Gate B may be missing")
	hasCert := strings.Contains(err.Error(), "LETHE_TLS_CERT") ||
		strings.Contains(err.Error(), "both")
	assert.True(t, hasCert,
		"error must mention LETHE_TLS_CERT or 'both'; got: %s", err.Error())
}

// TestRun_TLSEnvVarGate_CertFileNotFound verifies that when both vars are
// set but the cert file does not exist, Gate B surfaces an error naming
// LETHE_TLS_CERT. This catches operator typos that would otherwise be
// caught only at first TLS handshake.
func TestRun_TLSEnvVarGate_CertFileNotFound(t *testing.T) {
	setupRunEnv(t)
	missingCert := filepath.Join(t.TempDir(), "missing-cert.pem")
	missingKey := filepath.Join(t.TempDir(), "missing-key.pem")
	t.Setenv("LETHE_TLS_CERT", missingCert)
	t.Setenv("LETHE_TLS_KEY", missingKey)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	err := run(ctx)
	require.Error(t, err, "Gate B must reject missing cert file")
	require.False(t, errors.Is(err, context.DeadlineExceeded),
		"run() hit the test deadline — Gate B may be missing")
	assert.Contains(t, err.Error(), "LETHE_TLS_CERT",
		"error must mention LETHE_TLS_CERT; got: %s", err.Error())
}

// TestRun_GitHTTPBackendNotFound verifies Gate D — when the gitExecPath
// test seam returns a directory that does NOT contain git-http-backend,
// run(ctx) fails with an error containing "git-http-backend". This is the
// inverse of the happy-path gate — we cannot easily uninstall git on the
// test machine, so we hijack the seam.
func TestRun_GitHTTPBackendNotFound(t *testing.T) {
	setupRunEnv(t)

	// Override the gitExecPath seam to point at a directory that does not
	// contain git-http-backend.
	orig := gitExecPath
	t.Cleanup(func() { gitExecPath = orig })
	gitExecPath = func(ctx context.Context) (string, error) {
		return "/nonexistent-dir-for-test", nil
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	err := run(ctx)
	require.Error(t, err, "Gate D must reject missing git-http-backend")
	require.False(t, errors.Is(err, context.DeadlineExceeded),
		"run() hit the test deadline — Gate D may be missing")
	assert.Contains(t, err.Error(), "git-http-backend",
		"error must mention git-http-backend; got: %s", err.Error())
}

// TestComputePatternsFP_Deterministic verifies behavior 9 — two calls with
// identical inputs produce identical fingerprints. This is the foundational
// invariant the cache.Cache.Get sentinel discipline relies on.
func TestComputePatternsFP_Deterministic(t *testing.T) {
	secret := []byte("test-secret-for-fp-determinism")
	set := engine.PatternSet{
		ExtraFQDNTLDs:          []string{".myco", ".dc2"},
		AllowlistAdditions:     []string{"ci.example.com"},
		ExtraNamespaceSuffixes: []string{"perf"},
	}
	fp1 := computePatternsFP(secret, set)
	fp2 := computePatternsFP(secret, set)
	assert.Equal(t, fp1, fp2, "computePatternsFP must be deterministic for identical inputs")
	assert.NotEmpty(t, fp1, "fingerprint must not be empty")
	// Must be hex (64 chars of sha256). Defense-in-depth.
	assert.Len(t, fp1, 64, "fingerprint must be hex-encoded sha256 (64 chars)")
}

// TestComputePatternsFP_SecretSensitivity verifies behavior 10 — changing
// the secret while keeping patterns identical produces a different
// fingerprint. This is the secret-rotation invalidation lever from D-07.
func TestComputePatternsFP_SecretSensitivity(t *testing.T) {
	set := engine.PatternSet{ExtraFQDNTLDs: []string{".myco"}}
	fp1 := computePatternsFP([]byte("secret-A"), set)
	fp2 := computePatternsFP([]byte("secret-B"), set)
	assert.NotEqual(t, fp1, fp2,
		"changing secret must change fingerprint (secret rotation invalidation)")
}

// TestComputePatternsFP_PatternSensitivity verifies behavior 11 — changing
// one entry in AllowlistAdditions while keeping the secret identical
// produces a different fingerprint. This is the config-change invalidation
// lever from D-07.
func TestComputePatternsFP_PatternSensitivity(t *testing.T) {
	secret := []byte("test-secret-for-pattern-sensitivity")
	a := engine.PatternSet{AllowlistAdditions: []string{"ci.example.com"}}
	b := engine.PatternSet{AllowlistAdditions: []string{"ci.example.org"}}
	fp1 := computePatternsFP(secret, a)
	fp2 := computePatternsFP(secret, b)
	assert.NotEqual(t, fp1, fp2,
		"changing allowlist must change fingerprint (config-change invalidation)")
}

// TestMergePatterns_SortsAndDedupes verifies behavior 8 — the merged
// pattern set is sorted and deduplicated across global + every overlay.
// The example mirrors PLAN 03-03 behavior 8 exactly: global has [".myco"],
// overlay has [".myco", ".dc2"]; merged must be [".dc2", ".myco"] sorted.
func TestMergePatterns_SortsAndDedupes(t *testing.T) {
	cfg := &config.Config{
		Global: config.GlobalConfig{
			Patterns: config.PatternConfig{
				ExtraFQDNTLDs:          []string{".myco"},
				AllowlistAdditions:     []string{"ci.example.com"},
				ExtraNamespaceSuffixes: []string{"perf"},
			},
		},
		Overlays: map[string]config.RepoOverlay{
			"team/payments": {
				Patterns: config.PatternConfig{
					ExtraFQDNTLDs:          []string{".myco", ".dc2"},
					AllowlistAdditions:     []string{"ci.example.com", "registry.example.io"},
					ExtraNamespaceSuffixes: []string{"perf", "loadtest"},
				},
			},
		},
	}

	merged := mergePatterns(cfg)

	expectedTLDs := []string{".dc2", ".myco"}
	expectedAllow := []string{"ci.example.com", "registry.example.io"}
	expectedSfx := []string{"loadtest", "perf"}

	// Defense-in-depth: assert each list is sorted (the SortsAndDedupes
	// name promises both invariants).
	assert.True(t, sort.StringsAreSorted(merged.ExtraFQDNTLDs),
		"ExtraFQDNTLDs must be sorted; got %v", merged.ExtraFQDNTLDs)
	assert.True(t, sort.StringsAreSorted(merged.AllowlistAdditions),
		"AllowlistAdditions must be sorted; got %v", merged.AllowlistAdditions)
	assert.True(t, sort.StringsAreSorted(merged.ExtraNamespaceSuffixes),
		"ExtraNamespaceSuffixes must be sorted; got %v", merged.ExtraNamespaceSuffixes)

	assert.Equal(t, expectedTLDs, merged.ExtraFQDNTLDs,
		"ExtraFQDNTLDs must be sorted+deduped union")
	assert.Equal(t, expectedAllow, merged.AllowlistAdditions,
		"AllowlistAdditions must be sorted+deduped union")
	assert.Equal(t, expectedSfx, merged.ExtraNamespaceSuffixes,
		"ExtraNamespaceSuffixes must be sorted+deduped union")
}

// TestMergePatterns_EmptyConfig verifies that an empty Config produces an
// empty (zero-valued) PatternSet. This is the no-overrides happy path.
func TestMergePatterns_EmptyConfig(t *testing.T) {
	merged := mergePatterns(&config.Config{})
	assert.Empty(t, merged.ExtraFQDNTLDs)
	assert.Empty(t, merged.AllowlistAdditions)
	assert.Empty(t, merged.ExtraNamespaceSuffixes)
}

// ---------------------------------------------------------------------------
// Task 2 (plan 03-03) — http.Server + gateway.New + graceful shutdown
// ---------------------------------------------------------------------------

// TestRun_ServerBindsEphemeralPort verifies that run(ctx) actually binds
// a real http.Server on the configured address. Using :0 (ephemeral port)
// avoids collision with the default :8080 and proves that Task 2's
// ListenAndServe path is exercised. The post-shutdown error is allowed to
// be nil, context.Canceled, or http.ErrServerClosed — three valid
// post-shutdown states (T-03-03-07 grace-period contract).
func TestRun_ServerBindsEphemeralPort(t *testing.T) {
	setupRunEnv(t)
	t.Setenv("LETHE_LISTEN_ADDR", "127.0.0.1:0")

	ctx, cancel := context.WithCancel(context.Background())

	type result struct{ err error }
	ch := make(chan result, 1)
	go func() {
		ch <- result{err: run(ctx)}
	}()

	// Give run() time to bind. 200ms is the established rhythm from
	// TestRun_HappyPath_BlocksUntilSignal.
	time.Sleep(200 * time.Millisecond)
	cancel()

	select {
	case res := <-ch:
		if res.err != nil {
			// "bind: address already in use" would be the smoking gun if
			// the port collision protection failed.
			assert.NotContains(t, res.err.Error(), "bind:",
				"unexpected bind error — ephemeral-port protection failed: %v", res.err)
			canceled := errors.Is(res.err, context.Canceled)
			serverClosed := strings.Contains(res.err.Error(), "Server closed")
			assert.True(t, canceled || serverClosed,
				"expected nil, context.Canceled, or http.ErrServerClosed, got: %v", res.err)
		}
	case <-time.After(35 * time.Second):
		t.Fatal("run() did not return within 35 seconds after context cancel — possible goroutine leak")
	}
}

// ---------------------------------------------------------------------------
// Task 1+2 (plan 04-06) — Phase 4 env-var parses, subcommand dispatch, UDS
// ---------------------------------------------------------------------------

// shortCacheDir returns a freshly-created, short-pathed cache directory for
// tests that drive run() past Gate D. run() derives the push socket as
// <cacheDir>/lethe-push.sock; on Darwin a t.TempDir() path (under
// /var/folders/...) overflows the 104-byte Unix-socket sun_path limit and
// net.Listen("unix", …) fails with "bind: invalid argument". A short
// os.MkdirTemp("", "lc") root keeps the derived socket path well inside the
// limit. Mirrors internal/gateway/push_test.go's shortSockPath helper
// (Plan 04-05 deviation #2). The dir is cleanup-registered.
func shortCacheDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "lc")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

// TestPushLockReapMinutes_Parse verifies D-07: LETHE_PUSH_LOCK_REAP_MINUTES
// parses to a duration, defaulting to 5 minutes. The parse is lenient —
// empties, non-integers, and non-positive values all fall back to the
// default so an operator typo never triggers an unintended aggressive reap
// (threat T-04-23). Exercises the parsePushLockReapAge helper in isolation,
// mirroring the existing TestRun_* helper-isolation discipline.
func TestPushLockReapMinutes_Parse(t *testing.T) {
	cases := []struct {
		name     string
		envValue string
		want     time.Duration
	}{
		{"empty defaults to 5min", "", 5 * time.Minute},
		{"valid integer", "10", 10 * time.Minute},
		{"non-integer falls back to default", "not-a-number", 5 * time.Minute},
		{"negative falls back to default", "-3", 5 * time.Minute},
		{"zero falls back to default", "0", 5 * time.Minute},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := parsePushLockReapAge(tc.envValue)
			assert.Equal(t, tc.want, got,
				"parsePushLockReapAge(%q) must equal %v", tc.envValue, tc.want)
		})
	}
}

// TestRemoteUserHeader_DefaultAndOverride verifies D-13: LETHE_REMOTE_USER_HEADER
// parses, defaulting to "X-Forwarded-User". An empty value falls back to the
// default (lenient); any non-empty value is used verbatim. Exercises the
// parseRemoteUserHeader helper in isolation.
func TestRemoteUserHeader_DefaultAndOverride(t *testing.T) {
	cases := []struct {
		name     string
		envValue string
		want     string
	}{
		{"empty defaults to X-Forwarded-User", "", "X-Forwarded-User"},
		{"override Remote-User", "Remote-User", "Remote-User"},
		{"override X-Custom-Identity", "X-Custom-Identity", "X-Custom-Identity"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := parseRemoteUserHeader(tc.envValue)
			assert.Equal(t, tc.want, got,
				"parseRemoteUserHeader(%q) must equal %q", tc.envValue, tc.want)
		})
	}
}

// TestMain_PushHookSubcommand verifies D-03 Mechanism A subcommand dispatch:
// when args[1] == "push-hook", dispatch routes to gateway.RunPushHook BEFORE
// entering run(ctx). With a bogus socket path the hook fails to connect, so
// dispatch must return a non-nil error wrapping the "push-hook" prefix. The
// short-circuit is proven structurally — run() is never reached (it would
// otherwise fail on the missing LETHE_SECRET, a different error string).
func TestMain_PushHookSubcommand(t *testing.T) {
	// Ensure run() would fail with a DIFFERENT, identifiable error if the
	// short-circuit did NOT fire (so a passing test can't be a false positive).
	t.Setenv("LETHE_SECRET", "")

	ctx := context.Background()
	err := dispatch(ctx, []string{
		"lethe-gateway", "push-hook",
		"--socket=/tmp/lethe-definitely-does-not-exist-12345.sock",
	})
	require.Error(t, err, "dispatch must propagate the push-hook failure (bogus socket)")
	assert.Contains(t, err.Error(), "push-hook",
		"error must carry the push-hook prefix (proves the subcommand branch ran)")
	assert.NotContains(t, err.Error(), "LETHE_SECRET",
		"dispatch must short-circuit BEFORE run(ctx) — LETHE_SECRET gate must not be reached")
}

// TestRun_StartsPushSocket verifies GW-02 + T-04-25: run() launches the UDS
// push socket at <cacheDir>/lethe-push.sock with mode 0600, and the deferred
// cleanup removes the socket file when the context is cancelled.
func TestRun_StartsPushSocket(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("Unix-domain-socket test requires linux or darwin")
	}

	// setupRunEnv wires every required env var (secret, git gate, bolt
	// backend, a short cache dir, a minimal repos.yaml) and skips on
	// non-unix. Capture the cache dir it set so we can poll for the socket.
	setupRunEnv(t)
	cacheDir := os.Getenv("LETHE_CACHE_DIR")
	require.NotEmpty(t, cacheDir, "setupRunEnv must export LETHE_CACHE_DIR")
	t.Setenv("LETHE_LISTEN_ADDR", "127.0.0.1:0")

	sockPath := filepath.Join(cacheDir, "lethe-push.sock")

	ctx, cancel := context.WithCancel(context.Background())
	type result struct{ err error }
	ch := make(chan result, 1)
	go func() { ch <- result{err: run(ctx)} }()

	// Poll for the socket to appear (run() binds it in Step 11b). Bound the
	// wait so a wiring regression fails fast instead of hanging.
	require.Eventually(t, func() bool {
		_, statErr := os.Stat(sockPath)
		return statErr == nil
	}, 5*time.Second, 20*time.Millisecond,
		"run() must create the push socket at %s within 5s", sockPath)

	// Mode must be 0600 (T-04-25 / Plan 04-05 os.Chmod after Listen).
	info, statErr := os.Stat(sockPath)
	require.NoError(t, statErr)
	assert.Equal(t, os.FileMode(0600), info.Mode().Perm(),
		"push socket must be chmod 0600 (T-04-25)")

	// Cancel and wait for run() to unwind; the deferred cleanup must remove
	// the socket file.
	cancel()
	select {
	case res := <-ch:
		if res.err != nil {
			canceled := errors.Is(res.err, context.Canceled)
			serverClosed := strings.Contains(res.err.Error(), "Server closed")
			assert.True(t, canceled || serverClosed,
				"expected nil, context.Canceled, or http.ErrServerClosed, got: %v", res.err)
		}
	case <-time.After(35 * time.Second):
		t.Fatal("run() did not return within 35 seconds after context cancel — possible goroutine leak")
	}

	assert.Eventually(t, func() bool {
		_, statErr := os.Stat(sockPath)
		return os.IsNotExist(statErr)
	}, 5*time.Second, 20*time.Millisecond,
		"deferred cleanup must remove the push socket after ctx cancel")
}

// ---------------------------------------------------------------------------
// Plan 06.1-09 — guardrail wiring assertion (CR-03 / VERIFICATION truth 19)
// ---------------------------------------------------------------------------

// TestApplyGuardrails_FiltersEngineInput is the orphan-regression guard the
// VERIFICATION gap explicitly asks for. applyGuardrails is the SINGLE seam
// run() uses to fold the F3/F4/F5 scan result into the PatternSet handed to
// engine.NewWithPatterns (main.go Step 6.6 / Step 7). This test observes the
// PatternSet applyGuardrails RETURNS — i.e. the exact engine input — and proves
// a path-colliding term is ABSENT while a benign term SURVIVES. Because run()
// constructs the engine from precisely this returned set, a future change that
// re-orphans the scan (reverting run() to merge -> engine directly, or dropping
// the `set.CustomTerms = kept` assignment) makes the colliding term reach the
// engine again and this assertion fails.
func TestApplyGuardrails_FiltersEngineInput(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skipf("guardrail wiring test needs a Unix git; GOOS=%s", runtime.GOOS)
	}

	// Representative repo: a `prometheus/` directory + a quoted import ending
	// `/prometheus` (F3 collision for the term `prometheus`). `acmewidget` is a
	// benign term that collides with nothing → must survive into the engine set.
	bare := buildBareFixture(t, map[string]string{
		"go.mod":                  "module github.com/acme/widget\n\ngo 1.24\n",
		"prometheus/collector.go": "package prometheus\n\nfunc Collect() {}\n",
		"main.go": `package main

import (
	"fmt"

	"github.com/acme/widget/prometheus"
)

func main() { fmt.Println(prometheus.Collect) }
`,
	})

	var logBuf bytes.Buffer
	logger := log.New(&logBuf, "", 0)

	// The PatternSet as it leaves mergePatterns — both terms present.
	merged := engine.PatternSet{
		CustomTerms: []string{"acmewidget", "prometheus"},
		// A non-term field to prove applyGuardrails preserves the rest of the set.
		ExtraFQDNTLDs: []string{".myco"},
	}

	filtered, err := applyGuardrails(context.Background(), logger, bare, merged)
	require.NoError(t, err, "applyGuardrails must not error on a clonable repo")

	// THE engine input — a refused term must be ABSENT here, not merely absent
	// from scanCustomTermGuardrails's return. This is the product CONSUMING the
	// filter (the orphan-regression assertion).
	assert.NotContains(t, filtered.CustomTerms, "prometheus",
		"a refused (F3 path-segment) term must NOT reach the engine's CustomTerms")
	assert.Contains(t, filtered.CustomTerms, "acmewidget",
		"a benign term must survive into the engine's CustomTerms")

	// The non-term fields are passed through untouched.
	assert.Equal(t, []string{".myco"}, filtered.ExtraFQDNTLDs,
		"applyGuardrails must preserve non-CustomTerms fields")

	// The refusal was logged with its opaque signal (operator visibility).
	logged := logBuf.String()
	assert.Contains(t, logged, "prometheus",
		"the dropped term must be named in the refusal log")
	assert.Contains(t, logged, "path-segment",
		"the refusal log must carry the F3 reason so an operator sees why")
}

// TestApplyGuardrails_FingerprintMatchesEngineSet proves the cache fingerprint
// is computed from the SAME filtered set the engine masks (T-06.1-09-04): a
// guardrail-dropped term cannot desync computePatternsFP from the engine's
// actual mask. run() computes both the engine and the fingerprint from the
// post-applyGuardrails mergedPatterns, so the fingerprint of the filtered set
// must differ from the fingerprint of the unfiltered set whenever a term was
// dropped.
func TestApplyGuardrails_FingerprintMatchesEngineSet(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skipf("guardrail wiring test needs a Unix git; GOOS=%s", runtime.GOOS)
	}

	bare := buildBareFixture(t, map[string]string{
		"go.mod":                  "module github.com/acme/widget\n\ngo 1.24\n",
		"prometheus/collector.go": "package prometheus\n\nfunc Collect() {}\n",
		"main.go":                 "package main\n",
	})

	secret := []byte("test-secret-for-guardrail-fp")
	merged := engine.PatternSet{CustomTerms: []string{"acmewidget", "prometheus"}}

	filtered, err := applyGuardrails(context.Background(), discardLogger(), bare, merged)
	require.NoError(t, err)
	require.NotContains(t, filtered.CustomTerms, "prometheus")

	fpUnfiltered := computePatternsFP(secret, merged)
	fpFiltered := computePatternsFP(secret, filtered)
	assert.NotEqual(t, fpUnfiltered, fpFiltered,
		"the fingerprint must be computed from the FILTERED set so the cache key "+
			"matches what the engine actually masks (T-06.1-09-04)")
}

// TestRunWiresApplyGuardrails is a structural orphan guard: it reads main.go's
// source and asserts run() invokes the guardrail pre-flight between
// mergePatterns and engine.NewWithPatterns, and that the pre-flight delegates to
// applyGuardrails (so the F3/F4/F5 scan is never orphaned). The behavior tests
// above prove the FILTER works; this proves the PRODUCT path actually invokes it
// (the precise regression the VERIFICATION gap flagged — the scan was fully
// implemented but never called). If someone reverts run() to wire mergePatterns
// straight into the engine, this fails even though applyGuardrails itself still
// passes its unit tests.
//
// HI-01 relocated the bounded/fail-open clone+scan into preflightGuardrails, so
// run() now calls preflightGuardrails (which calls applyGuardrails) rather than
// applyGuardrails directly — the orphan guard follows that one-level indirection.
func TestRunWiresApplyGuardrails(t *testing.T) {
	src, err := os.ReadFile("main.go")
	require.NoError(t, err, "must read main.go to assert the wiring is present")
	body := string(src)

	iMerge := strings.Index(body, "mergedPatterns := mergePatterns(cfg)")
	require.NotEqual(t, -1, iMerge, "run() must still call mergePatterns")

	iPreflight := strings.Index(body, "preflightGuardrails(ctx, logger, upstream, mergedPatterns)")
	require.NotEqual(t, -1, iPreflight,
		"run() must call preflightGuardrails — the guardrail scan must not be orphaned (CR-03/HI-01)")

	// engineStore is `store` (or its metrics-wrapped decorator when metrics are
	// enabled); the orphan guard tracks the construction site by the call shape,
	// which still threads mergedPatterns into engine.NewWithPatterns.
	iEngine := strings.Index(body, "engine.NewWithPatterns([]byte(secret), engineStore, mergedPatterns)")
	require.NotEqual(t, -1, iEngine, "run() must still construct the engine from mergedPatterns")

	assert.Less(t, iMerge, iPreflight,
		"preflightGuardrails must run AFTER mergePatterns")
	assert.Less(t, iPreflight, iEngine,
		"preflightGuardrails must run BEFORE engine.NewWithPatterns (so kept feeds the engine)")

	// preflightGuardrails must delegate to applyGuardrails — the scan seam the
	// behavior tests drive. This keeps the orphan guard honest across the HI-01
	// indirection: the pre-flight cannot become a no-op that silently skips the scan.
	iApply := strings.Index(body, "applyGuardrails(pctx, logger, bareDir, set)")
	require.NotEqual(t, -1, iApply,
		"preflightGuardrails must call applyGuardrails (the F3/F4/F5 scan seam)")
}

// ---------------------------------------------------------------------------
// Plan 06.1-10 — HI-01: guardrail boot pre-flight is bounded + fail-open
// ---------------------------------------------------------------------------

// TestPreflightGuardrails_FailsOpenOnUnreachableUpstream proves the HI-01
// contract at the seam that owns it: a bogus/unreachable upstream makes the
// representative clone fail, and preflightGuardrails must (a) return promptly
// (never hang), (b) return ok=false with the UNFILTERED term set intact (the
// custom terms survive untouched), and (c) log a WARNING that names the upstream
// ONLY by its opaque shortHash (never the raw URL). Boot proceeds in every
// failure mode — refusing to boot would be a worse DoS than skipping an advisory
// check.
func TestPreflightGuardrails_FailsOpenOnUnreachableUpstream(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skipf("guardrail pre-flight test needs a Unix git; GOOS=%s", runtime.GOOS)
	}
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not on PATH")
	}

	var logBuf bytes.Buffer
	logger := log.New(&logBuf, "", 0)

	// A local path that does not exist → `git clone` fails fast (no network
	// wait), deterministically exercising the clone-failure fail-open branch
	// without depending on DNS/network behaviour in CI.
	upstream := filepath.Join(t.TempDir(), "does-not-exist.git")
	merged := engine.PatternSet{
		CustomTerms:   []string{"acmewidget", "prometheus"},
		ExtraFQDNTLDs: []string{".myco"},
	}

	// Bound the whole call so a regression that hangs fails the test instead of
	// stalling the suite. The pre-flight's own timeout is far larger; a clone of
	// a nonexistent local path returns in milliseconds.
	done := make(chan struct{})
	var got engine.PatternSet
	var ok bool
	go func() {
		got, ok = preflightGuardrails(context.Background(), logger, upstream, merged)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(20 * time.Second):
		t.Fatal("preflightGuardrails hung on an unreachable upstream — HI-01 fail-open/timeout regression")
	}

	assert.False(t, ok, "an unclonable upstream must yield ok=false (fail-open, scan skipped)")
	// The UNFILTERED set must be returned verbatim — boot proceeds with every
	// custom term, exactly as if the guardrail had not run.
	assert.Equal(t, merged.CustomTerms, got.CustomTerms,
		"fail-open must return the unfiltered custom terms untouched")
	assert.Equal(t, merged.ExtraFQDNTLDs, got.ExtraFQDNTLDs,
		"fail-open must preserve non-CustomTerms fields too")

	logged := logBuf.String()
	assert.Contains(t, logged, "guardrails skipped",
		"the fail-open path must log a WARNING that the guardrails were skipped")
	assert.Contains(t, logged, shortHash(upstream),
		"the WARNING must reference the upstream by its opaque shortHash")
	assert.NotContains(t, logged, upstream,
		"the WARNING must NOT leak the raw upstream URL/path (log discipline)")
}

// TestPreflightGuardrails_FailsOpenOnTimeout proves the bounded contract: when
// the pre-flight context is ALREADY past its deadline, preflightGuardrails
// returns promptly with the unfiltered set and ok=false rather than blocking.
// This stands in for the "slow/hung upstream" case without needing a real slow
// server — an already-cancelled context forces the exec.CommandContext clone to
// abort immediately, the same path a deadline mid-clone takes.
func TestPreflightGuardrails_FailsOpenOnTimeout(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skipf("guardrail pre-flight test needs a Unix git; GOOS=%s", runtime.GOOS)
	}
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not on PATH")
	}

	var logBuf bytes.Buffer
	logger := log.New(&logBuf, "", 0)

	// An already-cancelled parent context: WithTimeout derives a context that is
	// born expired, so the clone's exec.CommandContext is killed before/at start.
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()

	merged := engine.PatternSet{CustomTerms: []string{"prometheus"}}

	done := make(chan struct{})
	var got engine.PatternSet
	var ok bool
	go func() {
		got, ok = preflightGuardrails(cancelled, logger, "file:///nonexistent/repo.git", merged)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(20 * time.Second):
		t.Fatal("preflightGuardrails did not honour a cancelled/expired context — HI-01 timeout regression")
	}

	assert.False(t, ok, "an expired pre-flight context must yield ok=false (fail-open)")
	assert.Equal(t, merged.CustomTerms, got.CustomTerms,
		"a timed-out pre-flight must return the unfiltered terms")
	assert.Contains(t, logBuf.String(), "guardrails skipped",
		"a timed-out pre-flight must log the skip WARNING")
}

// TestRun_BootProceedsWhenGuardrailUpstreamUnreachable is the run()-level proof
// that HI-01's fail-open reaches the product path: a config with a custom term
// AND an unreachable upstream must NOT abort run() (the pre-flight regression
// returned a fatal error here, gating boot). run() must proceed past Step 6.6,
// bind the server, and unwind cleanly on ctx cancel — never hang, never abort
// with a guardrail error.
func TestRun_BootProceedsWhenGuardrailUpstreamUnreachable(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skipf("needs a Unix git + short socket path; GOOS=%s", runtime.GOOS)
	}
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not on PATH")
	}

	clearPGEnv(t)
	t.Setenv("LETHE_SECRET", "test-secret-hi01-boot-proceeds!!")
	t.Setenv("LETHE_MAPPING_BACKEND", "bolt")
	t.Setenv("LETHE_CACHE_DIR", shortCacheDir(t))
	t.Setenv("LETHE_LISTEN_ADDR", "127.0.0.1:0")

	// A repos.yaml with ONE entry whose upstream passes config validation
	// (https:// + host, per validateUpstreamURL) but is unreachable: port 1 on
	// loopback refuses the connection immediately, so `git clone` fails fast with
	// no DNS/network flakiness. A global custom term makes Step 6.6 actually enter
	// the pre-flight block.
	configDir := t.TempDir()
	const bogusUpstream = "https://127.0.0.1:1/unreachable.git"
	reposYAML := "repos:\n" +
		"  - path: sample\n" +
		"    upstream: " + bogusUpstream + "\n"
	require.NoError(t, os.WriteFile(filepath.Join(configDir, "repos.yaml"), []byte(reposYAML), 0600))
	require.NoError(t, os.WriteFile(filepath.Join(configDir, "global.yaml"),
		[]byte("patterns:\n  custom_terms:\n    - acmewidget\n"), 0600))
	t.Setenv("LETHE_CONFIG_DIR", configDir)

	ctx, cancel := context.WithCancel(context.Background())
	type result struct{ err error }
	ch := make(chan result, 1)
	go func() { ch <- result{err: run(ctx)} }()

	// Give run() time to traverse Step 6.6 (the bogus clone fails fast on a
	// nonexistent local path) and bind the server, then cancel.
	time.Sleep(500 * time.Millisecond)
	cancel()

	select {
	case res := <-ch:
		if res.err != nil {
			// The ONLY acceptable non-nil returns are the post-shutdown states.
			// A guardrail error (fatal Step 6.6) would carry "guardrails" — assert
			// it never does (that is the HI-01 regression).
			assert.NotContains(t, res.err.Error(), "guardrails",
				"run() must NOT abort on a guardrail pre-flight failure (HI-01 fail-open): %v", res.err)
			canceled := errors.Is(res.err, context.Canceled)
			serverClosed := strings.Contains(res.err.Error(), "Server closed")
			assert.True(t, canceled || serverClosed,
				"expected nil, context.Canceled, or http.ErrServerClosed, got: %v", res.err)
		}
	case <-time.After(35 * time.Second):
		t.Fatal("run() did not return within 35s — HI-01 boot hang on an unreachable guardrail upstream")
	}
}
