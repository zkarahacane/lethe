package api

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zkarahacane/lethe/internal/inspect"
	"github.com/zkarahacane/lethe/internal/tenancy"
)

// errInvalidate is a sentinel returned by the fake invalidator to exercise the
// fail-open cleanup path (the freeze 200 must survive an invalidation error).
var errInvalidate = errors.New("freeze test: simulated invalidate failure")

// freeze_invalidation_test.go — Phase 26 Plan 02, Task 2. Proves the REST freeze
// handler (POST /repos/{id}/mapping/freeze) invalidates the repo cache AFTER a
// successful store write so the next clone rebuilds from the new table — closing
// FRONT 1 end-to-end on the management REST API (API-01), tenant/repo-scoped,
// admin-only, with a nil seam degrading cleanly.

// fakeInvalidator records every InvalidateRepo call so a test can assert the
// exact (tenantID, repoID) pair invalidated (and that a non-admin / cross-tenant
// caller never reaches it). It is concurrency-safe for parallel handler tests.
type fakeInvalidator struct {
	mu    sync.Mutex
	calls []invalidateCall
	err   error // optional: InvalidateRepo returns this (to exercise the fail-open path)
}

type invalidateCall struct {
	tenantID string
	repoID   string
}

func (f *fakeInvalidator) InvalidateRepo(_ context.Context, tenantID, repoID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, invalidateCall{tenantID: tenantID, repoID: repoID})
	return f.err
}

func (f *fakeInvalidator) recordedCalls() []invalidateCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]invalidateCall, len(f.calls))
	copy(out, f.calls)
	return out
}

// withInvalidator injects a fake MappingInvalidator into the test server's Deps.
func withInvalidator(inv MappingInvalidator) envOption {
	return func(d *Deps) { d.MappingInvalidator = inv }
}

// TestFreeze_InvalidatesRepoCache_ScopedToTenantRepo proves a successful REST
// freeze records EXACTLY ONE InvalidateRepo call for the frozen repo, scoped to
// the caller's tenant + the target repo (never cross-tenant, T-26.2-03).
func TestFreeze_InvalidatesRepoCache_ScopedToTenantRepo(t *testing.T) {
	fs := newFakeSuggest()
	fa := newFakeAudit()
	inv := &fakeInvalidator{}
	env := newTestEnv(t, withSuggest(fs), withAudit(fa), withInvalidator(inv))

	ctx := context.Background()
	repoA, err := env.repos.Create(ctx, tenancy.Repo{TenantID: env.tenantA.ID, Path: "team/app", Upstream: "https://git.acme/app.git"})
	require.NoError(t, err)

	p := suggestThenProposal(t, env, env.adminTok, repoA.ID)

	rec := env.do(t, "POST", "/api/v1/repos/"+repoA.ID+"/mapping/freeze", env.adminTok, p)
	require.Equal(t, 200, rec.Code, rec.Body.String())
	resp := decodeBody[freezeResponse](t, rec)
	require.GreaterOrEqual(t, resp.Frozen, 1, "at least one candidate must be frozen")

	calls := inv.recordedCalls()
	require.Len(t, calls, 1, "a successful freeze must invalidate the repo cache exactly once")
	assert.Equal(t, env.tenantA.ID, calls[0].tenantID, "invalidation must be scoped to the caller's tenant")
	assert.Equal(t, repoA.ID, calls[0].repoID, "invalidation must target the frozen repo")

	// The freeze is still audited as approved (the invalidation runs after audit).
	assert.Contains(t, fa.recordedActions(), "mapping.suggest.approved")
}

// TestFreeze_NilInvalidator_Still200 proves a nil MappingInvalidator seam does
// not break the freeze: the 200 response still returns (no panic), because the
// store-content-tag fingerprint rotation (Task 1) already covers correctness.
func TestFreeze_NilInvalidator_Still200(t *testing.T) {
	fs := newFakeSuggest()
	// No withInvalidator → Deps.MappingInvalidator is nil.
	env := newTestEnv(t, withSuggest(fs))

	ctx := context.Background()
	repoA, err := env.repos.Create(ctx, tenancy.Repo{TenantID: env.tenantA.ID, Path: "team/app", Upstream: "https://git.acme/app.git"})
	require.NoError(t, err)

	p := suggestThenProposal(t, env, env.adminTok, repoA.ID)

	rec := env.do(t, "POST", "/api/v1/repos/"+repoA.ID+"/mapping/freeze", env.adminTok, p)
	require.Equal(t, 200, rec.Code, rec.Body.String())
	assert.False(t, strings.Contains(rec.Body.String(), "panic"))
}

// TestFreeze_InvalidatorErrorIsFailOpen proves an InvalidateRepo error is logged
// and swallowed — the freeze write is authoritative, so a cleanup failure must
// never fail the 200 freeze response (T-26.2-05 fail-open on the cleanup path).
func TestFreeze_InvalidatorErrorIsFailOpen(t *testing.T) {
	fs := newFakeSuggest()
	inv := &fakeInvalidator{err: errInvalidate}
	env := newTestEnv(t, withSuggest(fs), withInvalidator(inv))

	ctx := context.Background()
	repoA, err := env.repos.Create(ctx, tenancy.Repo{TenantID: env.tenantA.ID, Path: "team/app", Upstream: "https://git.acme/app.git"})
	require.NoError(t, err)

	p := suggestThenProposal(t, env, env.adminTok, repoA.ID)

	rec := env.do(t, "POST", "/api/v1/repos/"+repoA.ID+"/mapping/freeze", env.adminTok, p)
	require.Equal(t, 200, rec.Code, rec.Body.String())
	require.Len(t, inv.recordedCalls(), 1, "InvalidateRepo is still called (and its error swallowed)")
}

// TestFreeze_GuardsBeforeInvalidate proves the admin → active-tenant →
// tenant-scope guard chain is UNCHANGED: a non-admin (403) and a cross-tenant
// caller (404) never reach InvalidateRepo (T-26.2-02).
func TestFreeze_GuardsBeforeInvalidate(t *testing.T) {
	fs := newFakeSuggest()
	inv := &fakeInvalidator{}
	env := newTestEnv(t, withSuggest(fs), withInvalidator(inv))

	ctx := context.Background()
	repoA, err := env.repos.Create(ctx, tenancy.Repo{TenantID: env.tenantA.ID, Path: "team/app", Upstream: "https://git.acme/app.git"})
	require.NoError(t, err)
	repoB, err := env.repos.Create(ctx, tenancy.Repo{TenantID: env.tenantB.ID, Path: "team/app", Upstream: "https://git.globex/app.git"})
	require.NoError(t, err)

	// A minimal valid proposal — the gates fire before Freeze, so content is moot.
	p := inspect.Proposal{Version: inspect.ProposalVersion, Repo: "team/app", Entities: []inspect.Entity{}}

	t.Run("member 403 never invalidates", func(t *testing.T) {
		rec := env.do(t, "POST", "/api/v1/repos/"+repoA.ID+"/mapping/freeze", env.memberTok, p)
		assert.Equal(t, 403, rec.Code, rec.Body.String())
	})

	t.Run("cross-tenant 404 never invalidates", func(t *testing.T) {
		rec := env.do(t, "POST", "/api/v1/repos/"+repoB.ID+"/mapping/freeze", env.adminTok, p)
		assert.Equal(t, 404, rec.Code, rec.Body.String())
	})

	assert.Empty(t, inv.recordedCalls(),
		"a non-admin or cross-tenant caller must NEVER reach InvalidateRepo (guards unchanged)")
}
