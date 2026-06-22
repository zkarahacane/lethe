// tenant_push_test.go (package gateway, internal) verifies the Phase 13A push
// tenant threading: when servePushTenant has recorded a (tenantID, upstream)
// pair keyed by req_id, HandlePushEnvelope routes the push through the
// TENANT-SCOPED cache surfaces (RunReverseForTenant against the tenant's bare
// repo dir + the tenant shadow dir), using the correct per-tenant runner. It
// also asserts the single-tenant path is untouched when no tenant record exists,
// and that two tenants never cross-substitute (each push hits ONLY its own
// tenant runner).
package gateway

import (
	"bytes"
	"context"
	"log"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zkarahacane/lethe/internal/cache"
	"github.com/zkarahacane/lethe/internal/config"
	"github.com/zkarahacane/lethe/internal/engine"
)

// tenantTestRegistry builds a minimal *engine.Registry for Option unit tests.
func tenantTestRegistry(t *testing.T) *engine.Registry {
	t.Helper()
	reg, err := engine.NewRegistry([]byte("opt-test-master-secret"), engine.PatternSet{},
		func(string) (engine.Store, error) { return nil, nil })
	require.NoError(t, err)
	return reg
}

// recordingReverseRunner records the srcBareDir its RunReverse was called with,
// and how many times. It satisfies cache.Runner + the reverse interface.
type recordingReverseRunner struct {
	mu      sync.Mutex
	calls   int
	lastSrc string
	lastDst string
}

func (r *recordingReverseRunner) Run(_ context.Context, _ string, _ string) error { return nil }
func (r *recordingReverseRunner) RunReverse(_ context.Context, srcBareDir, dstBareDir string, _, _ []string, _ []string, _ string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls++
	r.lastSrc = srcBareDir
	r.lastDst = dstBareDir
	return nil
}

// tenantPushProvider hands out a distinct recordingReverseRunner per tenantID.
type tenantPushProvider struct {
	mu      sync.Mutex
	runners map[string]*recordingReverseRunner
}

func newTenantPushProvider() *tenantPushProvider {
	return &tenantPushProvider{runners: make(map[string]*recordingReverseRunner)}
}

func (p *tenantPushProvider) runnerFor(tenantID string) *recordingReverseRunner {
	p.mu.Lock()
	defer p.mu.Unlock()
	r, ok := p.runners[tenantID]
	if !ok {
		r = &recordingReverseRunner{}
		p.runners[tenantID] = r
	}
	return r
}

func (p *tenantPushProvider) RunnerFor(tenantID string) (cache.Runner, error) {
	return p.runnerFor(tenantID), nil
}

func (p *tenantPushProvider) FingerprintFor(tenantID string) (string, error) {
	return "fp-" + tenantID, nil
}

// newTenantPushCache builds a provider-backed cache for the tenant push tests.
func newTenantPushCache(t *testing.T, provider cache.RunnerProvider) *cache.Cache {
	t.Helper()
	c, err := cache.NewWithProvider(t.TempDir(), time.Hour, &stubReverseRunner{}, "single-fp", provider)
	require.NoError(t, err)
	return c
}

// TestHandlePushEnvelope_TenantRoutesToTenantRunner proves a recorded tenant
// push deanonymizes via that tenant's runner into the tenant-scoped dirs.
func TestHandlePushEnvelope_TenantRoutesToTenantRunner(t *testing.T) {
	provider := newTenantPushProvider()
	c := newTenantPushCache(t, provider)

	const tenantID = "tid-acme"
	upstream := pushTestUpstream(t)

	// Pre-create the tenant-scoped shadow.git so ensureShadow no-ops and the flow
	// reaches RunReverseForTenant. The push is a CREATE (Old==zero) so no ancestry
	// graft is needed and realParent stays "".
	marksDir := c.MarksDirForTenant(tenantID, upstream)
	require.NoError(t, os.MkdirAll(filepath.Join(marksDir, "shadow.git", "objects"), 0700))

	var buf bytes.Buffer
	h := &ReadHandler{
		cache:  c,
		logger: log.New(&buf, "", 0),
		// upstreamSha intentionally EMPTY — a tenant push must NOT resolve via the
		// single-tenant sha index; it resolves via the req_id tenant record.
		upstreamSha: map[string]config.RepoEntry{},
	}
	// Record the tenant push as servePushTenant would.
	h.pendingPushTenant.Store("req-tenant", tenantPushInfo{tenantID: tenantID, upstream: upstream})
	h.pendingPushClients.Store("req-tenant", "alice@acme")

	h.HandlePushEnvelope(context.Background(), pushEnvelope{
		ReqID:       "req-tenant",
		UpstreamSha: "ignored-for-tenant",
		Refs:        []HookRefspec{{Old: zeroOIDPush, New: "deadbeef", Name: "refs/heads/main"}},
	})

	// The point of this test is the ROUTING: the tenant runner's RunReverse must
	// have fired against the TENANT-scoped dirs. (The stubbed RunReverse writes no
	// push marks, so the downstream computeRefspecs verdict is irrelevant here;
	// the happy-path verdict with a REAL runner is covered by the single-tenant
	// TestHandlePushEnvelope_AcceptedHappyPath and the E2E isolation test.)
	acme := provider.runnerFor(tenantID)
	acme.mu.Lock()
	calls, src, dst := acme.calls, acme.lastSrc, acme.lastDst
	acme.mu.Unlock()

	require.Equal(t, 1, calls, "tenant push must invoke the tenant's RunReverse exactly once")
	assert.Equal(t, c.RepoDirForTenant(tenantID, upstream), src,
		"RunReverse src must be the TENANT-scoped bare repo dir")
	assert.Equal(t, filepath.Join(marksDir, "shadow.git"), dst,
		"RunReverse dst must be the TENANT-scoped shadow dir")

	// The pending tenant record was consumed.
	_, stillThere := h.pendingPushTenant.Load("req-tenant")
	assert.False(t, stillThere, "tenant push record must be load+deleted")
}

// TestHandlePushEnvelope_NoCrossSubstitution proves two tenants pushing to the
// same upstream each hit ONLY their own runner — no cross-substitution.
func TestHandlePushEnvelope_NoCrossSubstitution(t *testing.T) {
	provider := newTenantPushProvider()
	c := newTenantPushCache(t, provider)
	upstream := pushTestUpstream(t)

	push := func(tenantID, reqID string) {
		marksDir := c.MarksDirForTenant(tenantID, upstream)
		require.NoError(t, os.MkdirAll(filepath.Join(marksDir, "shadow.git", "objects"), 0700))
		var buf bytes.Buffer
		h := &ReadHandler{
			cache:       c,
			logger:      log.New(&buf, "", 0),
			upstreamSha: map[string]config.RepoEntry{},
		}
		h.pendingPushTenant.Store(reqID, tenantPushInfo{tenantID: tenantID, upstream: upstream})
		h.pendingPushClients.Store(reqID, "user")
		h.HandlePushEnvelope(context.Background(), pushEnvelope{
			ReqID: reqID,
			Refs:  []HookRefspec{{Old: zeroOIDPush, New: "deadbeef", Name: "refs/heads/main"}},
		})
	}

	push("tid-acme", "req-a")
	push("tid-globex", "req-b")

	a := provider.runnerFor("tid-acme")
	b := provider.runnerFor("tid-globex")
	a.mu.Lock()
	defer a.mu.Unlock()
	b.mu.Lock()
	defer b.mu.Unlock()

	assert.Equal(t, 1, a.calls, "acme runner runs exactly once (its own push only)")
	assert.Equal(t, 1, b.calls, "globex runner runs exactly once (its own push only)")
	assert.Equal(t, c.RepoDirForTenant("tid-acme", upstream), a.lastSrc)
	assert.Equal(t, c.RepoDirForTenant("tid-globex", upstream), b.lastSrc)
	assert.NotEqual(t, a.lastSrc, b.lastSrc, "the two tenants' reverse passes target distinct bare repos")
}

// TestHandlePushEnvelope_SingleTenantUnaffectedByTenantMap proves that with no
// tenant record for the req_id, HandlePushEnvelope takes the single-tenant path
// (resolving via upstreamSha) unchanged.
func TestHandlePushEnvelope_SingleTenantUnaffectedByTenantMap(t *testing.T) {
	provider := newTenantPushProvider()
	c := newTenantPushCache(t, provider)

	var buf bytes.Buffer
	h := &ReadHandler{
		cache:       c,
		logger:      log.New(&buf, "", 0),
		upstreamSha: map[string]config.RepoEntry{}, // empty → single-tenant unknown verdict
	}
	// No pendingPushTenant entry for this req_id → single-tenant path runs.
	resp := h.HandlePushEnvelope(context.Background(), pushEnvelope{
		ReqID:       "req-single",
		UpstreamSha: "unknown-sha",
		Refs:        []HookRefspec{{Old: zeroOIDPush, New: "abc", Name: "refs/heads/main"}},
	})
	assert.Equal(t, "unknown", resp.Category, "single-tenant path with empty index → unknown verdict")
	// No tenant runner was ever consulted.
	for id, r := range provider.runners {
		t.Fatalf("tenant runner %s unexpectedly used on single-tenant path (calls=%d)", id, r.calls)
	}
}

// TestWithTenantData_FlagAndNilIgnored proves the Option flips the data-path on
// for a non-nil registry and is a no-op for nil (so callers can pass a maybe-nil
// registry uniformly).
func TestWithTenantData_FlagAndNilIgnored(t *testing.T) {
	h := &ReadHandler{}
	WithTenantData(nil)(h)
	assert.False(t, h.tenantDataPath, "WithTenantData(nil) must leave the data-path off")

	reg := tenantTestRegistry(t)
	WithTenantData(reg)(h)
	assert.True(t, h.tenantDataPath, "WithTenantData(registry) must enable the tenant data-path")
	assert.Same(t, reg, h.tenantRegistry, "the registry reference is retained")
}
