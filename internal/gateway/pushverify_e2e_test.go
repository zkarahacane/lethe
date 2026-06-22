// pushverify_e2e_test.go — the Phase 29 acceptance journey (plan 29-04):
// LOW hold → approve forward (byte-identical) → reject untouched → HIGH
// transparent → stale-stage refusal → audit completeness, all in ONE
// in-process test over REAL git fixtures (no mocked git).
//
// Unlike the per-surface 29-02 tests (pushverify_hold_test.go drives handlePush
// over the SINGLE-TENANT cache keys; pushverify_forward_test.go hand-stages a
// shadow for ForwardHeldPush), this journey chains hold AND forward on the SAME
// repo state — which forces the PER-REPO cache surfaces (MarksDirForRepo /
// RepoDirForRepo / AcquirePushLockForRepo / RunReverseForRepo), exactly the
// production pushScope built by handleTenantPushEnvelope's repoID branch,
// because ForwardHeldPush locates shadow.git via MarksDirForRepo. The staged
// shadow content a hold leaves behind is therefore the literal input of the
// approve replay — the previously untested cross-step seam.
//
// Proof discipline mirrors the Phase-28 VERIFY-01 e2e
// (internal/engine/inspect_freeze_e2e_test.go): synthetic tokens ONLY
// (orgcorp/skyhaven vocabulary), local git identity via `git -c`, byte-level
// upstream assertions via real `git` subprocesses, and a non-vacuity mutation
// check performed before commit (documented in 29-04-SUMMARY.md).
//
// Test-only file: zero production change (plan 29-04 lock).
package gateway

import (
	"bytes"
	"context"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zkarahacane/lethe/internal/audit"
	"github.com/zkarahacane/lethe/internal/cache"
	"github.com/zkarahacane/lethe/internal/engine"
	"github.com/zkarahacane/lethe/internal/mapping"
	"github.com/zkarahacane/lethe/internal/pipeline"
	"github.com/zkarahacane/lethe/internal/pushverify"
)

// Synthetic mapping pair for the journey: the real (upstream-side) value and
// the fake (developer-side) value a clone would have substituted. Synthetic
// tokens only — never a real client identifier (blocking grep gate).
const (
	e2eTenant = "tid-e2e"
	e2eRepo   = "rid-e2e"
	e2eReal   = "db.orgcorp.internal"
	e2eFake   = "lake.skyhaven.local"
)

// e2eHeldLine pins the exact client-facing held verdict line (subtest 1
// asserts the literal, not the production constant — a constant drift is a
// contract break, not a test refactor).
const e2eHeldLine = "remote: lethe: push held for review — approve in the console"

// e2eRunnerProvider satisfies cache.RunnerProvider AND cache.RepoRunnerProvider
// with ONE real pipeline runner + one fingerprint for every (tenant, repo):
// the journey needs the per-repo cache keying (GetForRepo primes the bare +
// clone marks at the per-repo dirs ForwardHeldPush reads), not per-repo engine
// isolation (Phase 17 owns that).
type e2eRunnerProvider struct {
	runner cache.Runner
	fp     string
}

func (p *e2eRunnerProvider) RunnerFor(string) (cache.Runner, error)             { return p.runner, nil }
func (p *e2eRunnerProvider) FingerprintFor(string) (string, error)              { return p.fp, nil }
func (p *e2eRunnerProvider) RunnerForRepo(string, string) (cache.Runner, error) { return p.runner, nil }
func (p *e2eRunnerProvider) FingerprintForRepo(string, string) (string, error)  { return p.fp, nil }

// e2eHarness wires the REAL push pipeline end to end on the PER-REPO cache
// surfaces: a temp bare upstream with seeded history, a real engine over a
// seeded bbolt mapping (e2eReal → e2eFake), a real pipeline.Runner behind a
// provider-backed cache (GetForRepo primes bare.git + clone marks), and the
// in-memory fakePushVerifyStore from pushverify_hold_test.go.
type e2eHarness struct {
	h           *ReadHandler
	cache       *cache.Cache
	upstreamDir string
	upstream    string
	bareDir     string
	anonTip     string // anonymized per-repo bare main tip after the prime clone
	realTip     string // REAL upstream main tip after seeding
	fake        *fakePushVerifyStore
	buf         *bytes.Buffer
	stageN      int
}

// newE2EHarness builds one journey fixture. rec is shared across harnesses so
// subtest 6 can assert audit completeness across the whole journey.
func newE2EHarness(t *testing.T, rec *captureRecorder) *e2eHarness {
	t.Helper()
	requireGit(t)

	tmp := t.TempDir()
	upstreamDir, realTip := seedUpstream(t, tmp)
	upstream := "file://" + upstreamDir

	// Real engine over a seeded mapping so the forward clone and the reverse
	// push genuinely substitute e2eReal ↔ e2eFake.
	store, err := mapping.Open(filepath.Join(t.TempDir(), "map.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	require.NoError(t, store.Put(e2eReal, e2eFake, engine.CategoryFQDN))

	eng, err := engine.New([]byte("e2e-secret-1234567890"), store)
	require.NoError(t, err)
	runner := pipeline.NewRunner(eng)

	c, err := cache.NewWithProvider(t.TempDir(), time.Hour, runner, "e2e-fp",
		&e2eRunnerProvider{runner: runner, fp: "e2e-fp"})
	require.NoError(t, err)

	// The maturity gate reads the mapping count through the tenant registry;
	// share the SAME store so mappingCount == 1 (non-empty table).
	reg, err := engine.NewRegistry([]byte("e2e-master-secret"), engine.PatternSet{},
		func(string) (engine.Store, error) { return store, nil })
	require.NoError(t, err)

	buf := &bytes.Buffer{}
	fake := &fakePushVerifyStore{}
	h := &ReadHandler{
		cache:              c,
		logger:             log.New(buf, "", 0),
		audit:              rec,
		tenantRegistry:     reg,
		pushVerify:         fake,
		pushTrustThreshold: 3,
	}

	// Prime the PER-REPO anonymized bare.git + clone-direction marks — the
	// same surfaces the per-repo push path and ForwardHeldPush read.
	bareDir, err := c.GetForRepo(context.Background(), e2eTenant, e2eRepo, upstream)
	require.NoError(t, err)
	anonTip := runGit(t, bareDir, "rev-parse", "refs/heads/main")

	return &e2eHarness{
		h:           h,
		cache:       c,
		upstreamDir: upstreamDir,
		upstream:    upstream,
		bareDir:     bareDir,
		anonTip:     anonTip,
		realTip:     realTip,
		fake:        fake,
		buf:         buf,
	}
}

// scope is the injected pushScope — the EXACT per-repo shape production builds
// in handleTenantPushEnvelope when repoID != "" (Phase 17 branch).
func (eh *e2eHarness) scope() pushScope {
	return pushScope{
		tenantID: e2eTenant,
		repoID:   e2eRepo,
		upstream: eh.upstream,
		marksDir: eh.cache.MarksDirForRepo(e2eTenant, e2eRepo, eh.upstream),
		repoDir:  eh.cache.RepoDirForRepo(e2eTenant, e2eRepo, eh.upstream),
		acquireLock: func() func() {
			return eh.cache.AcquirePushLockForRepo(e2eTenant, e2eRepo, eh.upstream)
		},
		runReverse: func(ctx context.Context, srcBareDir, dstBareDir string, posRevs, negRevs, exportEnv []string, realParent string) error {
			return eh.cache.RunReverseForRepo(ctx, e2eTenant, e2eRepo, srcBareDir, dstBareDir, posRevs, negRevs, exportEnv, realParent)
		},
		markFresh: func() { eh.cache.MarkFreshForRepo(e2eTenant, e2eRepo, eh.upstream) },
	}
}

// stageCommit creates one child commit of the anonymized clone tip in the
// per-repo bare.git via plumbing (no work tree), adding file with content (the
// developer-side FAKE bytes), and pins it under refs/lethe/e2e/stage-<n> so it
// stays ref-reachable without moving refs/heads/main (the push path reads only
// explicit revs + marks). Local git identity via -c (Phase-28 discipline).
func (eh *e2eHarness) stageCommit(t *testing.T, file, content string) string {
	t.Helper()
	blobSHA := strings.TrimSpace(string(mustGitInput(t, eh.bareDir, []byte(content), "hash-object", "-w", "--stdin")))
	baseTree := runGit(t, eh.bareDir, "rev-parse", eh.anonTip+"^{tree}")
	tmpIndex := filepath.Join(t.TempDir(), "tmpindex")
	envIndex := append(os.Environ(), "GIT_INDEX_FILE="+tmpIndex)
	runGitEnv(t, eh.bareDir, envIndex, "read-tree", baseTree)
	runGitEnv(t, eh.bareDir, envIndex, "update-index", "--add", "--cacheinfo", "100644", blobSHA, file)
	newTree := strings.TrimSpace(string(mustGitOutEnv(t, eh.bareDir, envIndex, "write-tree")))
	sha := runGit(t, eh.bareDir,
		"-c", "user.name=lethe-e2e", "-c", "user.email=e2e@skyhaven.local",
		"commit-tree", newTree, "-p", eh.anonTip, "-m", "e2e staged change")
	eh.stageN++
	runGit(t, eh.bareDir, "update-ref", fmt.Sprintf("refs/lethe/e2e/stage-%d", eh.stageN), sha)
	return sha
}

// envelope builds the hook envelope for ONE UPDATE of refs/heads/main from the
// anonymized clone tip to the staged commit — the canonical gated push shape
// (single-boundary, linear, replayable).
func (eh *e2eHarness) envelope(reqID, newSHA string) pushEnvelope {
	return pushEnvelope{
		ReqID: reqID,
		Refs:  []HookRefspec{{Old: eh.anonTip, New: newSHA, Name: "refs/heads/main"}},
	}
}

func (eh *e2eHarness) upstreamMain(t *testing.T) string {
	t.Helper()
	return runGit(t, eh.upstreamDir, "rev-parse", "refs/heads/main")
}

// upstreamRefs snapshots EVERY ref of the real upstream (name + OID) — the
// before/after comparand for the "upstream untouched" assertions.
func (eh *e2eHarness) upstreamRefs(t *testing.T) string {
	t.Helper()
	return string(mustGitOutEnv(t, eh.upstreamDir, nil, "for-each-ref"))
}

func (eh *e2eHarness) shadowDir() string {
	return filepath.Join(eh.cache.MarksDirForRepo(e2eTenant, e2eRepo, eh.upstream), "shadow.git")
}

func (eh *e2eHarness) rowPresent(t *testing.T, pushID string) bool {
	t.Helper()
	_, found, err := eh.fake.GetPending(context.Background(), e2eTenant, e2eRepo, pushID)
	require.NoError(t, err)
	return found
}

// TestPushVerifyE2E is the Phase 29 acceptance journey (ROADMAP success
// criteria 1-3): every subtest asserts against the REAL upstream with `git`
// subprocess output, never internal state alone. Subtests are ORDER-DEPENDENT
// (1→2→3 share one harness — the approve replays the exact hold) and must not
// be run in parallel.
func TestPushVerifyE2E(t *testing.T) {
	requireGit(t)
	ctx := context.Background()

	rec := &captureRecorder{} // shared across harnesses — subtest 6 sweeps it
	eh := newE2EHarness(t, rec)

	// The journey's first push: a new file whose content carries the FAKE
	// value (what a developer would push back after editing a clone).
	f1 := eh.stageCommit(t, "infra.txt", e2eFake+"\n")

	var heldRow pushverify.PendingPush

	// ---- Subtest 1 — LOW holds (PUSH-01 / SC1) -----------------------------
	t.Run("1_low_push_is_held_and_upstream_untouched", func(t *testing.T) {
		refsBefore := eh.upstreamRefs(t)
		require.Equal(t, eh.realTip, eh.upstreamMain(t), "fixture precondition: upstream at seed tip")

		// Zero State from the fake store ⇒ pushverify.Derive ⇒ LOW.
		resp := eh.h.handlePush(ctx, eh.envelope("req-e2e-low", f1),
			"dev@orgcorp.example", time.Now(), eh.scope())

		// (a) Held verdict with the exact fixed line.
		require.Equal(t, "held", resp.Category, "LOW push must be held (log=%s)", eh.buf.String())
		assert.Equal(t, e2eHeldLine, resp.Line)

		// (b) The real upstream is byte-for-byte unchanged — rev-parse + every ref.
		assert.Equal(t, eh.realTip, eh.upstreamMain(t), "held push must not move the upstream tip")
		assert.Equal(t, refsBefore, eh.upstreamRefs(t), "held push must leave every upstream ref unchanged")

		// (c) The pending capture is complete.
		require.Len(t, eh.fake.inserted, 1, "exactly one pending hold must be captured")
		heldRow = eh.fake.inserted[0]
		assert.NotEmpty(t, heldRow.PushID)
		require.NotEmpty(t, heldRow.Refspecs, "captured refspecs must be non-empty")
		assert.True(t, strings.HasSuffix(heldRow.Refspecs[0], ":refs/heads/main"),
			"refspec must target refs/heads/main, got %q", heldRow.Refspecs[0])
		assert.Equal(t, eh.realTip, heldRow.RealParent, "realParent must be the real upstream parent")

		// The rewrite is visible to review (D-10): at least one diff line where
		// Fake != Real, and specifically the e2eFake→e2eReal pair.
		var rewriteSeen, pairSeen bool
		for _, df := range heldRow.Diff.Files {
			for _, l := range df.Lines {
				if l.Fake != l.Real {
					rewriteSeen = true
				}
				if l.Kind == "added" && strings.Contains(l.Fake, e2eFake) && strings.Contains(l.Real, e2eReal) {
					pairSeen = true
				}
			}
		}
		assert.True(t, rewriteSeen, "diff must contain a line where Fake != Real: %+v", heldRow.Diff)
		assert.True(t, pairSeen, "diff must pair fake (%s) with real (%s): %+v", e2eFake, e2eReal, heldRow.Diff)
		assert.False(t, heldRow.Diff.PairingDegraded, "structure-preserving substitution must pair cleanly")

		// Every staged shadow OID resolves in the shadow fixture (the
		// ForwardHeldPush staleness probe input).
		require.NotEmpty(t, heldRow.ShadowNews)
		for _, oid := range heldRow.ShadowNews {
			_, cerr := runGitMayFail(eh.shadowDir(), "cat-file", "-e", oid+"^{commit}")
			assert.NoError(t, cerr, "staged shadow OID %s must resolve in shadow.git", oid)
		}
	})

	// ---- Subtest 2 — approve forwards byte-identical (D-03/D-10 / SC1) -----
	t.Run("2_approve_forwards_byte_identical_original", func(t *testing.T) {
		require.NotEmpty(t, heldRow.PushID, "subtest 1 must have captured a hold")

		verdict, err := eh.h.ForwardHeldPush(ctx, e2eTenant, e2eRepo, eh.upstream,
			"", nil, heldRow.PushID)

		// (a) Accepted — the out-of-band replay reached the real upstream.
		require.NoError(t, err, "log=%s", eh.buf.String())
		assert.Equal(t, "accepted", verdict.Category)

		// (b) The upstream branch points at the staged shadow commit, and the
		// FILE CONTENT at the upstream equals the expected deanonymized
		// original bytes exactly (round-trip byte-identity at the destination).
		require.Len(t, heldRow.ShadowNews, 1)
		assert.Equal(t, heldRow.ShadowNews[0], eh.upstreamMain(t),
			"upstream main must be exactly the reviewed staged commit")
		raw := mustGitOutEnv(t, eh.upstreamDir, nil, "show", "refs/heads/main:infra.txt")
		assert.Equal(t, []byte(e2eReal+"\n"), raw,
			"the upstream must land the byte-identical deanonymized original")

		// (c) The pending row was deleted.
		assert.False(t, eh.rowPresent(t, heldRow.PushID), "approved hold must delete the pending row")

		// (d) RecordCleanPush fired exactly once (the D-01 track-record signal).
		assert.Len(t, eh.fake.cleanPushes, 1, "RecordCleanPush must fire exactly once")
	})

	// ---- Subtest 3 — reject leaves the upstream untouched (SC1) ------------
	t.Run("3_reject_leaves_upstream_untouched", func(t *testing.T) {
		require.NotEmpty(t, heldRow.PushID, "subtest 1 must have captured a hold")

		// Hold a SECOND push (a sibling change off the same clone tip — the
		// hold never contacts the upstream, so the moved tip is irrelevant).
		f2 := eh.stageCommit(t, "endpoints.txt", "primary endpoint: "+e2eFake+"\n")
		refsBefore := eh.upstreamRefs(t)

		resp := eh.h.handlePush(ctx, eh.envelope("req-e2e-reject", f2),
			"dev@orgcorp.example", time.Now(), eh.scope())
		require.Equal(t, "held", resp.Category, "second LOW push must be held (log=%s)", eh.buf.String())
		require.Len(t, eh.fake.inserted, 2, "the second hold must be captured")
		row2 := eh.fake.inserted[1]
		assert.Equal(t, refsBefore, eh.upstreamRefs(t), "the hold itself must not touch the upstream")

		require.NoError(t, eh.h.RejectHeldPush(ctx, e2eTenant, e2eRepo, eh.upstream, row2.PushID))

		// Upstream refs identical before/after — NO pushUpstream effect.
		assert.Equal(t, refsBefore, eh.upstreamRefs(t), "reject must leave every upstream ref unchanged")
		// Row cleared; the clean-push counter did NOT move (reject is not clean).
		assert.False(t, eh.rowPresent(t, row2.PushID), "reject must delete the pending row")
		assert.Len(t, eh.fake.cleanPushes, 1, "reject must not increment the clean-push counter")
	})

	// ---- Subtest 4 — HIGH flows transparently (PUSH-02 / SC2, PUSH-03 / SC3)
	t.Run("4_high_push_flows_transparently", func(t *testing.T) {
		// A fresh harness (same builder — no duplicated scaffolding) so "the
		// same push" — an UPDATE of refs/heads/main from the clone tip — can
		// genuinely advance the upstream: subtest 2's approve moved the shared
		// harness's main, which would make this replay non-fast-forward.
		eh2 := newE2EHarness(t, rec)

		// A State satisfying EVERY Derive predicate, boundaries included:
		// counter ≥ threshold, RoundtripVerifiedAt == LastFreezeAt (the >=
		// boundary counts), LastCleanPushAt strictly AFTER LastFreezeAt
		// (freeze-quiet). mappingCount is 1 via the shared seeded store.
		freezeAt := time.Now().UTC().Add(-time.Hour)
		cleanAt := freezeAt.Add(time.Minute)
		eh2.fake.state = pushverify.State{
			CleanPushCount:      3,
			LastFreezeAt:        &freezeAt,
			RoundtripVerifiedAt: &freezeAt,
			LastCleanPushAt:     &cleanAt,
		}
		require.Equal(t, pushverify.LevelHigh,
			pushverify.Derive(eh2.fake.state, 1, eh2.h.pushTrustThreshold),
			"fixture precondition: the configured state must derive HIGH")

		g1 := eh2.stageCommit(t, "infra.txt", e2eFake+"\n")
		before := eh2.upstreamMain(t)
		eventsBefore := len(rec.events)

		resp := eh2.h.handlePush(ctx, eh2.envelope("req-e2e-high", g1),
			"dev@orgcorp.example", time.Now(), eh2.scope())

		// Accepted — standard git UX, no hold, no human gate.
		require.Equal(t, "accepted", resp.Category, "HIGH push must forward transparently (log=%s)", eh2.buf.String())
		assert.Equal(t, "", resp.Line)

		// The upstream branch ADVANCED and carries the deanonymized original.
		after := eh2.upstreamMain(t)
		assert.NotEqual(t, before, after, "HIGH push must advance the upstream branch")
		raw := mustGitOutEnv(t, eh2.upstreamDir, nil, "show", "refs/heads/main:infra.txt")
		assert.Equal(t, []byte(e2eReal+"\n"), raw,
			"the transparent forward must land the deanonymized original bytes")

		// NO hold was captured.
		assert.Empty(t, eh2.fake.inserted, "HIGH must never call InsertPending")

		// The git.push event audits the maturity level (PUSH-03 / SC3).
		require.Greater(t, len(rec.events), eventsBefore, "the gated forward must record a git.push event")
		ev := rec.events[len(rec.events)-1]
		assert.Equal(t, "git.push", ev.Action)
		assert.Equal(t, audit.ResultOK, ev.Result)
		assert.Contains(t, string(ev.Detail), "HIGH")
		assert.JSONEq(t, `{"maturity":"HIGH"}`, string(ev.Detail))
	})

	// ---- Subtest 5 — stale stage refused (29-RESEARCH Pitfall 1) -----------
	t.Run("5_stale_stage_is_refused", func(t *testing.T) {
		// Fresh harness: hold a push, then DESTROY the staged shadow exactly
		// the way the verified wipe vector does (REST freeze → InvalidateRepo
		// → os.RemoveAll of the per-repo subtree including shadow.git).
		eh3 := newE2EHarness(t, rec)
		s1 := eh3.stageCommit(t, "infra.txt", e2eFake+"\n")

		resp := eh3.h.handlePush(ctx, eh3.envelope("req-e2e-stale", s1),
			"dev@orgcorp.example", time.Now(), eh3.scope())
		require.Equal(t, "held", resp.Category, "fixture precondition: the push must be held (log=%s)", eh3.buf.String())
		require.Len(t, eh3.fake.inserted, 1)
		row := eh3.fake.inserted[0]

		require.NoError(t, os.RemoveAll(eh3.cache.MarksDirForRepo(e2eTenant, e2eRepo, eh3.upstream)),
			"simulate the freeze→InvalidateRepo wipe of the per-repo tree")

		_, err := eh3.h.ForwardHeldPush(ctx, e2eTenant, e2eRepo, eh3.upstream,
			"", nil, row.PushID)

		// ErrStale — never forwards wrong bytes; the upstream is unchanged.
		require.Error(t, err)
		assert.ErrorIs(t, err, pushverify.ErrStale, "a wiped stage must surface pushverify.ErrStale")
		assert.Equal(t, eh3.realTip, eh3.upstreamMain(t), "a stale forward must not touch the upstream")

		// The pending row SURVIVES — the admin can still reject per the UI copy.
		assert.True(t, eh3.rowPresent(t, row.PushID), "stale stage must leave the pending row INTACT")
		assert.Empty(t, eh3.fake.cleanPushes, "no counter increment without an accepted forward")
	})

	// ---- Subtest 6 — audit completeness (PUSH-03 / SC3) --------------------
	t.Run("6_audit_covers_held_and_auto_decisions", func(t *testing.T) {
		// Across the whole journey (shared recorder), the gateway-side half of
		// PUSH-03 must be present: git.push.held (ResultDenied, maturity LOW)
		// for the holds, git.push (ResultOK, maturity HIGH) for the gated
		// transparent forward. The api-side approved/rejected half is covered
		// by plan 29-03's tests.
		var sawHeldLow, sawAutoHigh bool
		for _, ev := range rec.events {
			if ev.Action == "git.push.held" && ev.Result == audit.ResultDenied &&
				strings.Contains(string(ev.Detail), `"maturity":"LOW"`) {
				sawHeldLow = true
			}
			if ev.Action == "git.push" && ev.Result == audit.ResultOK &&
				strings.Contains(string(ev.Detail), `"maturity":"HIGH"`) {
				sawAutoHigh = true
			}
		}
		assert.True(t, sawHeldLow, "a git.push.held event with ResultDenied + maturity LOW must be recorded")
		assert.True(t, sawAutoHigh, "a git.push event with ResultOK + maturity HIGH must be recorded")
	})
}
