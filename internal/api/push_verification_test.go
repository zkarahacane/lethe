// push_verification_test.go — handler tests for the held-push review loop
// (Phase 29 Plan 03: PUSH-01/02/03 + API-01).
//
// A fake PushVerificationService (the fakeSuggest idiom) drives the four
// routes through the REAL wired handler so the guard chain, the sentinel→HTTP
// mapping, the audit hooks and the DTO reveal/leak discipline are all
// exercised over genuine HTTP requests:
//
//   - RBAC: member → 403 on all four; cross-tenant repo id → 404 on all four;
//     suspended tenant → 403 on the two POSTs but the GETs pass (A7).
//   - Nil seam → 503 on all four; NewServer with a nil PushVerification does
//     not panic (the api-standalone build shape, T-29-03-04).
//   - Approve/reject success → git.push.approved / git.push.rejected with the
//     HUMAN actor (admin email) and maturity in the Detail JSONB (PUSH-03).
//   - Approve sentinels → 404/409/502/503 with sanitized, value-free bodies
//     (T-29-03-06): the 409 body is the EXACT staged-content-changed copy and
//     carries no fixture fake/real value.
//   - List reveals the diff payload VERBATIM (fake AND real in clear — the
//     deliberate admin-gated inversion, D-05/D-10) while the server-side
//     fields (refspecs, shadow OIDs, real parent, req id) never serialize.
//   - Malformed {pushId} → 400 BEFORE any seam call (T-29-03-07).
package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zkarahacane/lethe/internal/audit"
	"github.com/zkarahacane/lethe/internal/pushverify"
	"github.com/zkarahacane/lethe/internal/tenancy"
	"github.com/zkarahacane/lethe/internal/types"
)

// ---------------------------------------------------------------------------
// fakePushVerify — an in-memory PushVerificationService for the handler tests.
// ---------------------------------------------------------------------------

type fakePushVerify struct {
	mu sync.Mutex

	// level is what Maturity returns; maturityErr forces the 500 path.
	level       pushverify.Level
	maturityErr error

	// pending is what ListPending returns; listErr forces the 500 path.
	pending []pushverify.PendingPush
	listErr error

	// approveErr / rejectErr are returned verbatim (sentinel-wrap tests).
	approveErr error
	rejectErr  error

	// call records: push ids approve/reject were invoked with, and the
	// (tenantID, repoID) pairs the freeze signal hooks were invoked with.
	approved        []string
	rejected        []string
	freezeRecorded  []string
	roundtripMarked []string

	// recordFreezeErr / markErr exercise the fail-open signal posture.
	recordFreezeErr error
	markErr         error
}

func newFakePushVerify() *fakePushVerify {
	return &fakePushVerify{level: pushverify.LevelLow}
}

func (f *fakePushVerify) Maturity(_ context.Context, _, _ string) (pushverify.Level, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.maturityErr != nil {
		return "", f.maturityErr
	}
	return f.level, nil
}

func (f *fakePushVerify) ListPending(_ context.Context, _, _ string) ([]pushverify.PendingPush, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.listErr != nil {
		return nil, f.listErr
	}
	out := make([]pushverify.PendingPush, len(f.pending))
	copy(out, f.pending)
	return out, nil
}

func (f *fakePushVerify) Approve(_ context.Context, _, _, pushID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.approveErr != nil {
		return f.approveErr
	}
	f.approved = append(f.approved, pushID)
	return nil
}

func (f *fakePushVerify) Reject(_ context.Context, _, _, pushID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.rejectErr != nil {
		return f.rejectErr
	}
	f.rejected = append(f.rejected, pushID)
	return nil
}

func (f *fakePushVerify) RecordFreeze(_ context.Context, tenantID, repoID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.freezeRecorded = append(f.freezeRecorded, tenantID+"/"+repoID)
	return f.recordFreezeErr
}

func (f *fakePushVerify) MarkRoundtripVerified(_ context.Context, tenantID, repoID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.roundtripMarked = append(f.roundtripMarked, tenantID+"/"+repoID)
	return f.markErr
}

// withPushVerify injects a fake PushVerificationService into the test Deps.
func withPushVerify(svc PushVerificationService) envOption {
	return func(d *Deps) { d.PushVerification = svc }
}

// newPushVerifyEnv wires a test env with the fake push-verification seam + a
// fake audit service, plus a repo in tenant A and one in tenant B for the
// cross-tenant case (mirrors newSuggestEnv).
func newPushVerifyEnv(t *testing.T) (*testEnv, *fakePushVerify, *fakeAudit, string, string) {
	t.Helper()
	fp := newFakePushVerify()
	fa := newFakeAudit()
	env := newTestEnv(t, withPushVerify(fp), withAudit(fa))

	ctx := context.Background()
	repoA, err := env.repos.Create(ctx, tenancy.Repo{TenantID: env.tenantA.ID, Path: "team/app", Upstream: "https://git.acme/app.git"})
	require.NoError(t, err)
	repoB, err := env.repos.Create(ctx, tenancy.Repo{TenantID: env.tenantB.ID, Path: "team/app", Upstream: "https://git.globex/app.git"})
	require.NoError(t, err)
	return env, fp, fa, repoA.ID, repoB.ID
}

// ---------------------------------------------------------------------------
// Fixtures
// ---------------------------------------------------------------------------

// fixturePushID is a canonical-form UUID, the only accepted {pushId} shape.
const fixturePushID = "1b4e28ba-2fa1-41d2-883f-0016d3cca427"

// Fixture values for the reveal/leak assertions. The fake/real pair MUST
// appear in clear in the list body (the deliberate reveal); every server-side
// value below it must NEVER serialize.
const (
	fixtureFakeValue = "atlas.north.horizon.internal"
	fixtureRealValue = "app.prod.acme.internal"

	fixtureRefspec    = "refs/heads/feature:refs/heads/feature"
	fixtureShadowOID  = "fedcba9876543210fedcba9876543210fedcba98"
	fixtureRealParent = "9f8e7d6c5b4a39281706f5e4d3c2b1a098765432"
	fixtureReqID      = "req-fixture-77001"
)

// fixturePendingPush is one fully-populated held push: a revealed two-line
// diff plus every server-side field the DTO must structurally omit.
func fixturePendingPush() pushverify.PendingPush {
	return pushverify.PendingPush{
		PushID:         fixturePushID,
		TenantID:       "tenant-a",
		RepoID:         "repo-a",
		ReqID:          fixtureReqID,
		ClientIdentity: "dev@acme",
		Refspecs:       []string{fixtureRefspec},
		RefTuples: []pushverify.RefTuple{{
			Name: "refs/heads/feature",
			Old:  "1111111aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
			New:  "2222222bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
		}},
		ShadowNews: []string{fixtureShadowOID},
		RealParent: fixtureRealParent,
		Diff: pushverify.DiffPayload{
			Files: []pushverify.DiffFile{{
				File: "cmd/app/main.go",
				Lines: []pushverify.DiffLine{
					{Kind: "removed", Fake: fixtureFakeValue, Real: fixtureRealValue},
					{Kind: "added", Fake: "river-cascade-staging", Real: "payment-service-prod"},
				},
			}},
			CapHit:          true,
			TotalFiles:      3,
			TotalLines:      42,
			PairingDegraded: true,
		},
		HeldAt: time.Date(2026, 6, 11, 8, 30, 0, 0, time.UTC),
	}
}

// pushRoutes enumerates the four routes for a given repo + push id, so the
// RBAC/nil-seam tests sweep all of them.
func pushRoutes(repoID, pushID string) []struct {
	method string
	path   string
} {
	base := "/api/v1/repos/" + repoID + "/push"
	return []struct {
		method string
		path   string
	}{
		{http.MethodGet, base + "/maturity"},
		{http.MethodGet, base + "/pending"},
		{http.MethodPost, base + "/pending/" + pushID + "/approve"},
		{http.MethodPost, base + "/pending/" + pushID + "/reject"},
	}
}

// ---------------------------------------------------------------------------
// RBAC + seam guards (T-29-03-01 / T-29-03-04)
// ---------------------------------------------------------------------------

func TestPushVerification_RBAC_MemberForbidden_CrossTenant404(t *testing.T) {
	env, fp, _, repoA, repoB := newPushVerifyEnv(t)

	t.Run("member is forbidden 403 on all four", func(t *testing.T) {
		for _, rt := range pushRoutes(repoA, fixturePushID) {
			rec := env.do(t, rt.method, rt.path, env.memberTok, nil)
			assert.Equal(t, 403, rec.Code, "%s %s: %s", rt.method, rt.path, rec.Body.String())
		}
	})

	t.Run("cross-tenant repo id 404 on all four", func(t *testing.T) {
		// tenant A admin targets tenant B's repo.
		for _, rt := range pushRoutes(repoB, fixturePushID) {
			rec := env.do(t, rt.method, rt.path, env.adminTok, nil)
			assert.Equal(t, 404, rec.Code, "%s %s: %s", rt.method, rt.path, rec.Body.String())
		}
	})

	// Neither sweep may have reached the seam.
	assert.Empty(t, fp.approved, "no approve must reach the seam")
	assert.Empty(t, fp.rejected, "no reject must reach the seam")
}

func TestPushVerification_NilSeam_503_NoPanic(t *testing.T) {
	// No withPushVerify → Deps.PushVerification nil: the api-standalone build
	// shape. NewServer must not panic (the seam is NOT in the nil-panic guard)
	// and all four routes must answer a clean 503.
	var env *testEnv
	require.NotPanics(t, func() { env = newTestEnv(t) })

	repoA, err := env.repos.Create(context.Background(),
		tenancy.Repo{TenantID: env.tenantA.ID, Path: "p", Upstream: "u"})
	require.NoError(t, err)

	for _, rt := range pushRoutes(repoA.ID, fixturePushID) {
		rec := env.do(t, rt.method, rt.path, env.adminTok, nil)
		assert.Equal(t, 503, rec.Code, "%s %s: %s", rt.method, rt.path, rec.Body.String())
		assert.Contains(t, rec.Body.String(), "push verification service is not configured")
		assert.NotContains(t, rec.Body.String(), "panic")
	}
}

func TestPushVerification_SuspendedTenant_GETsPass_POSTs403(t *testing.T) {
	env, fp, _, repoA, _ := newPushVerifyEnv(t)
	fp.pending = []pushverify.PendingPush{fixturePendingPush()}
	env.suspendTenantA(t)

	t.Run("GET maturity passes (read-handler precedent A7)", func(t *testing.T) {
		rec := env.do(t, http.MethodGet, "/api/v1/repos/"+repoA+"/push/maturity", env.adminTok, nil)
		assert.Equal(t, 200, rec.Code, rec.Body.String())
	})

	t.Run("GET pending passes", func(t *testing.T) {
		rec := env.do(t, http.MethodGet, "/api/v1/repos/"+repoA+"/push/pending", env.adminTok, nil)
		assert.Equal(t, 200, rec.Code, rec.Body.String())
	})

	t.Run("POST approve 403", func(t *testing.T) {
		rec := env.do(t, http.MethodPost, "/api/v1/repos/"+repoA+"/push/pending/"+fixturePushID+"/approve", env.adminTok, nil)
		assert.Equal(t, 403, rec.Code, rec.Body.String())
	})

	t.Run("POST reject 403", func(t *testing.T) {
		rec := env.do(t, http.MethodPost, "/api/v1/repos/"+repoA+"/push/pending/"+fixturePushID+"/reject", env.adminTok, nil)
		assert.Equal(t, 403, rec.Code, rec.Body.String())
	})

	assert.Empty(t, fp.approved, "suspended-tenant approve must not reach the seam")
	assert.Empty(t, fp.rejected, "suspended-tenant reject must not reach the seam")
}

// ---------------------------------------------------------------------------
// Maturity (D-01 read surface)
// ---------------------------------------------------------------------------

func TestPushMaturity_ReturnsDerivedLevel(t *testing.T) {
	env, fp, _, repoA, _ := newPushVerifyEnv(t)
	fp.level = pushverify.LevelHigh

	rec := env.do(t, http.MethodGet, "/api/v1/repos/"+repoA+"/push/maturity", env.adminTok, nil)
	require.Equal(t, 200, rec.Code, rec.Body.String())
	got := decodeBody[pushMaturityResponse](t, rec)
	assert.Equal(t, "HIGH", got.Level)

	fp.level = pushverify.LevelLow
	rec = env.do(t, http.MethodGet, "/api/v1/repos/"+repoA+"/push/maturity", env.adminTok, nil)
	require.Equal(t, 200, rec.Code, rec.Body.String())
	assert.Equal(t, "LOW", decodeBody[pushMaturityResponse](t, rec).Level)
}

// ---------------------------------------------------------------------------
// List pending — the revealed diff + the structural leak guard (T-29-03-02)
// ---------------------------------------------------------------------------

func TestListPendingPushes_RevealsDiffVerbatim_NoServerFieldLeak(t *testing.T) {
	env, fp, _, repoA, _ := newPushVerifyEnv(t)
	fp.pending = []pushverify.PendingPush{fixturePendingPush()}

	rec := env.do(t, http.MethodGet, "/api/v1/repos/"+repoA+"/push/pending", env.adminTok, nil)
	require.Equal(t, 200, rec.Code, rec.Body.String())
	body := rec.Body.String()

	// The DELIBERATE reveal (D-05/D-10): both fake and real in clear.
	assert.Contains(t, body, fixtureFakeValue, "the fake side must be revealed in clear")
	assert.Contains(t, body, fixtureRealValue, "the real side must be revealed in clear")

	// Structural leak guard: server-side fields never serialize (T-29-03-02).
	assert.NotContains(t, body, fixtureRefspec, "refspecs must not serialize")
	assert.NotContains(t, body, fixtureShadowOID, "shadow OIDs must not serialize")
	assert.NotContains(t, body, fixtureRealParent, "the real parent OID must not serialize")
	assert.NotContains(t, body, fixtureReqID, "the req id must not serialize")

	got := decodeBody[listPendingResponse](t, rec)
	require.Len(t, got.Pending, 1)
	item := got.Pending[0]

	assert.Equal(t, fixturePushID, item.PushID)
	assert.Equal(t, "2026-06-11T08:30:00Z", item.HeldAt, "held_at must be RFC3339 UTC")
	assert.Equal(t, "dev@acme", item.ClientIdentity)
	assert.Equal(t, "refs/heads/feature (1111111 → 2222222)", item.RefSummary,
		"ref_summary must be the server-derived short-OID clause")
	assert.Equal(t, 3, item.ChangeCount, "change_count must equal diff total_files")

	// The diff payload rides VERBATIM (the SPA contract, D-08).
	assert.Equal(t, fixturePendingPush().Diff, item.Diff)
	assert.True(t, item.Diff.CapHit)
	assert.Equal(t, 42, item.Diff.TotalLines)
	assert.True(t, item.Diff.PairingDegraded)
	require.Len(t, item.Diff.Files, 1)
	assert.Equal(t, "cmd/app/main.go", item.Diff.Files[0].File,
		"file paths must be repo-relative logical paths")
}

// ---------------------------------------------------------------------------
// Approve / reject — audit with the HUMAN actor (PUSH-03 / T-29-03-03)
// ---------------------------------------------------------------------------

func TestApprovePush_Success_AuditedWithHumanActor(t *testing.T) {
	env, fp, fa, repoA, _ := newPushVerifyEnv(t)

	rec := env.do(t, http.MethodPost, "/api/v1/repos/"+repoA+"/push/pending/"+fixturePushID+"/approve", env.adminTok, nil)
	require.Equal(t, 200, rec.Code, rec.Body.String())

	got := decodeBody[pushDecisionResponse](t, rec)
	assert.Equal(t, fixturePushID, got.PushID)
	assert.Equal(t, "approved", got.Result)
	assert.True(t, got.Forwarded)

	require.Equal(t, []string{fixturePushID}, fp.approved, "the seam must be invoked once with the push id")

	// The HUMAN decision is audited: git.push.approved, actor = admin email,
	// ResultOK, maturity in the Detail JSONB (D-06).
	require.Len(t, fa.recorded, 1)
	ev := fa.recorded[0]
	assert.Equal(t, "git.push.approved", ev.Action)
	assert.Equal(t, "admin@acme", ev.Actor, "the actor must be the HUMAN admin, not the pusher")
	assert.Equal(t, audit.ResultOK, ev.Result)
	assert.Contains(t, string(ev.Detail), `"maturity":"LOW"`)
	assert.Contains(t, string(ev.Detail), fixturePushID)
}

func TestRejectPush_Success_AuditedDenied(t *testing.T) {
	env, fp, fa, repoA, _ := newPushVerifyEnv(t)

	rec := env.do(t, http.MethodPost, "/api/v1/repos/"+repoA+"/push/pending/"+fixturePushID+"/reject", env.adminTok, nil)
	require.Equal(t, 200, rec.Code, rec.Body.String())

	got := decodeBody[pushDecisionResponse](t, rec)
	assert.Equal(t, fixturePushID, got.PushID)
	assert.Equal(t, "rejected", got.Result)
	assert.False(t, got.Forwarded)

	require.Equal(t, []string{fixturePushID}, fp.rejected)

	require.Len(t, fa.recorded, 1)
	ev := fa.recorded[0]
	assert.Equal(t, "git.push.rejected", ev.Action)
	assert.Equal(t, "admin@acme", ev.Actor)
	assert.Equal(t, audit.ResultDenied, ev.Result)
	assert.Contains(t, string(ev.Detail), `"maturity":"LOW"`)
}

// ---------------------------------------------------------------------------
// Sentinel → HTTP mapping with sanitized bodies (T-29-03-06)
// ---------------------------------------------------------------------------

func TestApprovePush_SentinelMapping_SanitizedBodies(t *testing.T) {
	cases := []struct {
		name         string
		err          error
		wantStatus   int
		wantBody     string
		wantCategory string
	}{
		{"ErrNotFound 404", pushverify.ErrNotFound, 404, "not found", "not_found"},
		{"ErrStale 409 fixed copy", pushverify.ErrStale, 409, pushStaleCopy, "stale"},
		{"ErrUpstream 502 held-safe", pushverify.ErrUpstream, 502, "remains held", "upstream"},
		{"ErrBusy 503", pushverify.ErrBusy, 503, "busy", "busy"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env, fp, fa, repoA, _ := newPushVerifyEnv(t)
			// Wrap the sentinel to prove errors.Is matching through wraps (the
			// gateway always wraps with context).
			fp.approveErr = fmt.Errorf("gateway: forward held push: %w", tc.err)

			rec := env.do(t, http.MethodPost, "/api/v1/repos/"+repoA+"/push/pending/"+fixturePushID+"/approve", env.adminTok, nil)
			assert.Equal(t, tc.wantStatus, rec.Code, rec.Body.String())
			body := rec.Body.String()
			assert.Contains(t, body, tc.wantBody)

			// Sanitized: no fixture fake/real value in any error body.
			assert.NotContains(t, body, fixtureFakeValue)
			assert.NotContains(t, body, fixtureRealValue)

			// WR-08: a failed approve IS audited — as a denied
			// git.push.approve_failed with the sentinel category in Detail
			// (the upstream may already have been contacted) — and is never
			// recorded as git.push.approved.
			require.Equal(t, []string{"git.push.approve_failed"}, fa.recordedActions(),
				"a failed approve must record exactly one approve_failed event")
			ev := fa.recorded[0]
			assert.Equal(t, "admin@acme", ev.Actor, "the actor must be the HUMAN admin")
			assert.Equal(t, audit.ResultDenied, ev.Result)
			assert.Contains(t, string(ev.Detail), `"error":"`+tc.wantCategory+`"`)
			assert.Contains(t, string(ev.Detail), fixturePushID)
			assert.Contains(t, string(ev.Detail), `"maturity":"LOW"`)
			// The Detail is fixed-vocabulary — never raw error text.
			assert.NotContains(t, string(ev.Detail), "forward held push")
		})
	}
}

// ---------------------------------------------------------------------------
// {pushId} validation (T-29-03-07 / V5)
// ---------------------------------------------------------------------------

func TestPushVerification_MalformedPushID_400_BeforeSeam(t *testing.T) {
	env, fp, _, repoA, _ := newPushVerifyEnv(t)

	bad := []string{
		"not-a-uuid",
		"zzzzzzzz-zzzz-zzzz-zzzz-zzzzzzzzzzzz",                  // 36 chars, not hex
		"1b4e28ba-2fa1-41d2-883f-0016d3cca427-extra",            // overlong
		"%2e%2e%2f%2e%2e%2f%2e%2e%2fetc%2fpasswd-aaaaaaaaaaaaa", // traversal-shaped
	}
	for _, id := range bad {
		for _, verb := range []string{"approve", "reject"} {
			rec := env.do(t, http.MethodPost, "/api/v1/repos/"+repoA+"/push/pending/"+id+"/"+verb, env.adminTok, nil)
			assert.Equal(t, 400, rec.Code, "%s %q: %s", verb, id, rec.Body.String())
			assert.Contains(t, rec.Body.String(), "invalid push id")
			// The raw value is never echoed.
			assert.NotContains(t, rec.Body.String(), id)
		}
	}

	assert.Empty(t, fp.approved, "a malformed push id must never reach the seam")
	assert.Empty(t, fp.rejected, "a malformed push id must never reach the seam")
}

// ---------------------------------------------------------------------------
// Freeze-side maturity signals (Task 2: D-01 signals 1+2 at the post-freeze
// chokepoint in handleFreezeMapping)
// ---------------------------------------------------------------------------

// newFreezeSignalEnv wires a test env with BOTH the suggest seam (the real
// inspect freeze path) and the fake push-verification seam, plus a repo in
// tenant A.
func newFreezeSignalEnv(t *testing.T) (*testEnv, *fakeSuggest, *fakePushVerify, string) {
	t.Helper()
	fs := newFakeSuggest()
	fp := newFakePushVerify()
	env := newTestEnv(t, withSuggest(fs), withPushVerify(fp), withAudit(newFakeAudit()))

	repoA, err := env.repos.Create(context.Background(),
		tenancy.Repo{TenantID: env.tenantA.ID, Path: "team/app", Upstream: "https://git.acme/app.git"})
	require.NoError(t, err)
	return env, fs, fp, repoA.ID
}

func TestFreeze_RecordsMaturitySignals_RoundtripVerified(t *testing.T) {
	env, fs, fp, repoA := newFreezeSignalEnv(t)

	p := suggestThenProposal(t, env, env.adminTok, repoA)
	rec := env.do(t, http.MethodPost, "/api/v1/repos/"+repoA+"/mapping/freeze", env.adminTok, p)
	require.Equal(t, 200, rec.Code, rec.Body.String())
	resp := decodeBody[freezeResponse](t, rec)
	require.GreaterOrEqual(t, resp.Frozen, 1, "the freeze must have written rows for the proof to be meaningful")

	// Exactly ONE RecordFreeze and — the table round-trips — ONE
	// MarkRoundtripVerified, both scoped to (tenant A, repo A).
	want := env.tenantA.ID + "/" + repoA
	assert.Equal(t, []string{want}, fp.freezeRecorded, "exactly one RecordFreeze")
	assert.Equal(t, []string{want}, fp.roundtripMarked, "exactly one MarkRoundtripVerified after a byte-identical round-trip")

	// The proof is READ-ONLY on the production store (T-28B-04): the store holds
	// exactly the frozen rows — the throwaway sweep added nothing.
	entries, err := fs.store.List()
	require.NoError(t, err)
	assert.Len(t, entries, resp.Frozen, "the round-trip proof must not write to the production store")
}

func TestFreeze_NilPushVerification_ResponseByteIdentical(t *testing.T) {
	// Two envs over IDENTICAL fixture content: one with the seam wired, one
	// without. The freeze response must be byte-identical — the signal hook
	// never changes the wire shape (Phase-28 D-04/D-06 locks).
	envWired, _, fpWired, repoWired := newFreezeSignalEnv(t)
	envNil, _, _, repoNil, _ := newSuggestEnv(t) // no PushVerification in Deps

	pWired := suggestThenProposal(t, envWired, envWired.adminTok, repoWired)
	pNil := suggestThenProposal(t, envNil, envNil.adminTok, repoNil)

	recWired := envWired.do(t, http.MethodPost, "/api/v1/repos/"+repoWired+"/mapping/freeze", envWired.adminTok, pWired)
	recNil := envNil.do(t, http.MethodPost, "/api/v1/repos/"+repoNil+"/mapping/freeze", envNil.adminTok, pNil)

	require.Equal(t, 200, recWired.Code, recWired.Body.String())
	require.Equal(t, 200, recNil.Code, recNil.Body.String())
	assert.Equal(t, recWired.Body.String(), recNil.Body.String(),
		"a nil PushVerification freeze must be byte-identical to the wired one")

	// And the wired env did record its signals while the nil env (no fake at
	// all) by construction could not.
	assert.Len(t, fpWired.freezeRecorded, 1)
}

func TestFreeze_SignalErrors_DoNotChangeFreezeResponse(t *testing.T) {
	env, _, fp, repoA := newFreezeSignalEnv(t)
	fp.recordFreezeErr = errors.New("push_maturity upsert failed")
	fp.markErr = errors.New("roundtrip mark failed")

	p := suggestThenProposal(t, env, env.adminTok, repoA)
	rec := env.do(t, http.MethodPost, "/api/v1/repos/"+repoA+"/mapping/freeze", env.adminTok, p)

	// Fail-open: both signal errors are logged + swallowed; the freeze is 200
	// with the normal body.
	require.Equal(t, 200, rec.Code, rec.Body.String())
	resp := decodeBody[freezeResponse](t, rec)
	assert.GreaterOrEqual(t, resp.Frozen, 1)

	// Both signal calls were attempted despite their errors.
	assert.Len(t, fp.freezeRecorded, 1, "RecordFreeze attempted")
	assert.Len(t, fp.roundtripMarked, 1, "MarkRoundtripVerified attempted (the proof itself passed)")
}

func TestFreeze_EmptyTable_RecordsFreezeButNotRoundtrip(t *testing.T) {
	env, fs, fp, repoA := newFreezeSignalEnv(t)

	// An empty (no-entity) proposal freezes successfully but writes nothing —
	// the vacuous round-trip proof must be refused (conservative): RecordFreeze
	// fires, MarkRoundtripVerified does not.
	p := suggestThenProposal(t, env, env.adminTok, repoA)
	p.Entities = nil

	rec := env.do(t, http.MethodPost, "/api/v1/repos/"+repoA+"/mapping/freeze", env.adminTok, p)
	require.Equal(t, 200, rec.Code, rec.Body.String())
	resp := decodeBody[freezeResponse](t, rec)
	assert.Equal(t, 0, resp.Frozen)

	entries, err := fs.store.List()
	require.NoError(t, err)
	require.Empty(t, entries, "precondition: the table is empty")

	assert.Len(t, fp.freezeRecorded, 1, "last_freeze_at is stamped on EVERY successful freeze")
	assert.Empty(t, fp.roundtripMarked, "an empty table must never be marked roundtrip-verified")
}

// ---------------------------------------------------------------------------
// freezeRoundtripProof — direct unit tests (MarkRoundtripVerified gating)
// ---------------------------------------------------------------------------

// failListStore wraps memStore with a failing List, so the proof's read error
// path is exercisable.
type failListStore struct{ *memStore }

func (f *failListStore) List() ([]types.Entry, error) {
	return nil, errors.New("synthetic list failure")
}

func TestFreezeRoundtripProof_Direct(t *testing.T) {
	env := newTestEnv(t)
	srv := env.server()

	t.Run("empty table refuses the vacuous proof", func(t *testing.T) {
		ok, err := srv.freezeRoundtripProof("tenant-a", newMemStore())
		require.NoError(t, err)
		assert.False(t, ok, "an empty table must not verify")
	})

	t.Run("bijective frozen table verifies byte-identically and is read-only", func(t *testing.T) {
		store := newMemStore()
		require.NoError(t, store.Put("app.prod.orgcorp.internal", "atlas.north.horizon.internal", types.CategoryTerm))
		require.NoError(t, store.Put("Orgcorp.Billing", "skyhaven.ledger", types.CategoryTerm))
		require.NoError(t, store.Put("orgcorp", "skyhaven", types.CategoryTerm))

		before, err := store.List()
		require.NoError(t, err)

		ok, err := srv.freezeRoundtripProof("tenant-a", store)
		require.NoError(t, err)
		assert.True(t, ok, "a bijective frozen table must round-trip byte-identically")

		after, err := store.List()
		require.NoError(t, err)
		assert.Len(t, after, len(before), "the production store must be READ-ONLY for the proof")
	})

	t.Run("store list error propagates (mark is skipped upstream)", func(t *testing.T) {
		ok, err := srv.freezeRoundtripProof("tenant-a", &failListStore{newMemStore()})
		require.Error(t, err)
		assert.False(t, ok)
	})
}
