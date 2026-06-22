// pushverify_hold_test.go — in-process tests for the Phase 29 maturity gate
// in handlePush (plan 29-02 Task 2). The pushScope closures make handlePush
// fully injectable: each test drives the REAL push pipeline (real local
// upstream, real engine + pipeline.Runner, real cache) against a fake
// PushVerifyStore, so the gate's behaviour is proven on the genuine code path
// without Postgres.
//
// Covered: (a) nil-seam byte-identity, (b) empty-repoID bypass, (c) LOW hold
// with full capture, (d) maturity-read error fails CLOSED, (e) HIGH
// transparent forward with maturity Detail, (f) queue-full cap.
package gateway

import (
	"bytes"
	"context"
	"errors"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zkarahacane/lethe/internal/audit"
	"github.com/zkarahacane/lethe/internal/cache"
	"github.com/zkarahacane/lethe/internal/config"
	"github.com/zkarahacane/lethe/internal/engine"
	"github.com/zkarahacane/lethe/internal/mapping"
	"github.com/zkarahacane/lethe/internal/pipeline"
	"github.com/zkarahacane/lethe/internal/pushverify"
)

// Synthetic mapping pair used across the hold tests: the developer-side (fake)
// value and the upstream-side (real) value. Synthetic tokens only.
const (
	holdTestReal = "internal.corp.example"
	holdTestFake = "atlas.ridge.local"
)

// fakePushVerifyStore is an in-memory PushVerifyStore double. Every method
// increments calls so the bypass tests can assert ZERO store involvement.
type fakePushVerifyStore struct {
	mu    sync.Mutex
	calls int

	state    pushverify.State
	stateErr error

	pendingCount int
	countErr     error

	inserted  []pushverify.PendingPush
	insertErr error

	rows map[string]pushverify.PendingPush

	cleanPushes []time.Time
	deleteErr   error
}

func (f *fakePushVerifyStore) GetState(_ context.Context, _, _ string) (pushverify.State, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	if f.stateErr != nil {
		return pushverify.State{}, false, f.stateErr
	}
	return f.state, true, nil
}

func (f *fakePushVerifyStore) InsertPending(_ context.Context, p pushverify.PendingPush) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	if f.insertErr != nil {
		return f.insertErr
	}
	f.inserted = append(f.inserted, p)
	if f.rows == nil {
		f.rows = map[string]pushverify.PendingPush{}
	}
	f.rows[p.PushID] = p
	return nil
}

func (f *fakePushVerifyStore) GetPending(_ context.Context, _, _, pushID string) (pushverify.PendingPush, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	p, ok := f.rows[pushID]
	return p, ok, nil
}

func (f *fakePushVerifyStore) DeletePending(_ context.Context, _, _, pushID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	if f.deleteErr != nil {
		return f.deleteErr
	}
	delete(f.rows, pushID)
	return nil
}

func (f *fakePushVerifyStore) CountPending(_ context.Context, _, _ string) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	if f.countErr != nil {
		return 0, f.countErr
	}
	return f.pendingCount, nil
}

func (f *fakePushVerifyStore) RecordCleanPush(_ context.Context, _, _ string, at time.Time) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	f.cleanPushes = append(f.cleanPushes, at)
	return nil
}

func (f *fakePushVerifyStore) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

// holdHarness wires a REAL push pipeline end to end: a local bare upstream, a
// real engine over a seeded bbolt mapping (holdTestReal → holdTestFake), a
// real pipeline.Runner + cache, and ONE pending UPDATE push (a new commit in
// the anonymized bare.git whose content carries the FAKE value). Tests call
// h.handlePush directly with an injected pushScope.
type holdHarness struct {
	h           *ReadHandler
	cache       *cache.Cache
	upstreamDir string
	upstream    string
	bareDir     string
	oldSHA      string // anonymized bare-side old tip
	newSHA      string // anonymized bare-side new tip (the pushed commit)
	realMainSHA string // REAL upstream main tip before the push
	buf         *bytes.Buffer
	rec         *captureRecorder
}

func newHoldHarness(t *testing.T) *holdHarness {
	t.Helper()
	requireGit(t)

	tmp := t.TempDir()
	upstreamDir, _ := seedUpstream(t, tmp)
	upstream := "file://" + upstreamDir
	realMainSHA := runGit(t, upstreamDir, "rev-parse", "refs/heads/main")

	// Real engine over a seeded mapping so RunReverse genuinely substitutes
	// fake→real on the push path.
	store, err := mapping.Open(filepath.Join(t.TempDir(), "map.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	require.NoError(t, store.Put(holdTestReal, holdTestFake, engine.CategoryFQDN))

	eng, err := engine.New([]byte("test-secret-1234567890"), store)
	require.NoError(t, err)
	runner := pipeline.NewRunner(eng)

	c, err := cache.New(t.TempDir(), time.Hour, runner, "test-fp")
	require.NoError(t, err)

	// The maturity gate reads the mapping count through the tenant registry;
	// share the SAME store so mappingCount == 1 (non-empty table).
	reg, err := engine.NewRegistry([]byte("hold-test-master-secret"), engine.PatternSet{},
		func(string) (engine.Store, error) { return store, nil })
	require.NoError(t, err)

	buf := &bytes.Buffer{}
	rec := &captureRecorder{}
	h := &ReadHandler{
		cache:          c,
		logger:         log.New(buf, "", 0),
		upstreamSha:    map[string]config.RepoEntry{},
		audit:          rec,
		tenantRegistry: reg,
	}

	// Prime the anonymized bare.git, then stage one new commit carrying the
	// FAKE value (what a developer would push back).
	ctx := context.Background()
	bareDir, err := c.Get(ctx, upstream)
	require.NoError(t, err)

	oldSHA := runGit(t, bareDir, "rev-parse", "refs/heads/main")
	blobSHA := strings.TrimSpace(string(mustGitInput(t, bareDir, []byte(holdTestFake+"\n"), "hash-object", "-w", "--stdin")))
	baseTree := runGit(t, bareDir, "rev-parse", "refs/heads/main^{tree}")
	tmpIndex := filepath.Join(t.TempDir(), "tmpindex")
	envIndex := append(os.Environ(), "GIT_INDEX_FILE="+tmpIndex)
	runGitEnv(t, bareDir, envIndex, "read-tree", baseTree)
	runGitEnv(t, bareDir, envIndex, "update-index", "--add", "--cacheinfo", "100644", blobSHA, "infra.txt")
	newTree := strings.TrimSpace(string(mustGitOutEnv(t, bareDir, envIndex, "write-tree")))
	newSHA := runGit(t, bareDir,
		"-c", "user.name=t", "-c", "user.email=t@t",
		"commit-tree", newTree, "-p", oldSHA, "-m", "add infra value")
	runGit(t, bareDir, "update-ref", "refs/heads/main", newSHA)

	return &holdHarness{
		h:           h,
		cache:       c,
		upstreamDir: upstreamDir,
		upstream:    upstream,
		bareDir:     bareDir,
		oldSHA:      oldSHA,
		newSHA:      newSHA,
		realMainSHA: realMainSHA,
		buf:         buf,
		rec:         rec,
	}
}

// scope builds the injected pushScope: tenant/repo identity per test, the
// single-tenant cache surfaces underneath (handlePush only sees the closures).
func (hh *holdHarness) scope(tenantID, repoID string) pushScope {
	return pushScope{
		tenantID: tenantID,
		repoID:   repoID,
		upstream: hh.upstream,
		marksDir: hh.cache.MarksDir(hh.upstream),
		repoDir:  hh.cache.RepoDir(hh.upstream),
		acquireLock: func() func() {
			return hh.cache.AcquirePushLock(hh.upstream)
		},
		runReverse: func(ctx context.Context, srcBareDir, dstBareDir string, posRevs, negRevs, exportEnv []string, realParent string) error {
			return hh.cache.RunReverse(ctx, srcBareDir, dstBareDir, posRevs, negRevs, exportEnv, realParent)
		},
		markFresh: func() { hh.cache.MarkFresh(hh.upstream) },
	}
}

func (hh *holdHarness) envelope(reqID string) pushEnvelope {
	return pushEnvelope{
		ReqID: reqID,
		Refs:  []HookRefspec{{Old: hh.oldSHA, New: hh.newSHA, Name: "refs/heads/main"}},
	}
}

func (hh *holdHarness) upstreamMain(t *testing.T) string {
	t.Helper()
	return runGit(t, hh.upstreamDir, "rev-parse", "refs/heads/main")
}

func (hh *holdHarness) lastEvent(t *testing.T) audit.Event {
	t.Helper()
	require.NotEmpty(t, hh.rec.events, "expected at least one recorded audit event")
	return hh.rec.events[len(hh.rec.events)-1]
}

// TestHandlePush_NilSeam_ByteIdentical proves (a): with NO PushVerifyStore
// wired, a per-repo push behaves exactly as the ungated build — accepted
// verdict, accepted audit line, upstream advanced, git.push event with NO
// Detail. No store exists, so trivially zero store calls.
func TestHandlePush_NilSeam_ByteIdentical(t *testing.T) {
	hh := newHoldHarness(t)

	resp := hh.h.handlePush(context.Background(), hh.envelope("req-nil-seam"),
		"alice@test", time.Now(), hh.scope("tid-1", "rid-1"))

	require.Equal(t, "accepted", resp.Category, "nil-seam push must be transparent (log=%s)", hh.buf.String())
	assert.Equal(t, "", resp.Line)
	assert.Contains(t, hh.buf.String(), "verdict=accepted")
	assert.NotContains(t, hh.buf.String(), "rejected:held")

	// The push reached the real upstream — the pushed file landed.
	files := runGit(t, hh.upstreamDir, "ls-tree", "--name-only", "refs/heads/main")
	assert.Contains(t, files, "infra.txt")

	// The legacy git.push event is recorded WITHOUT any Detail (byte-identical
	// to the pre-Phase-29 ungated path).
	ev := hh.lastEvent(t)
	assert.Equal(t, "git.push", ev.Action)
	assert.Equal(t, audit.ResultOK, ev.Result)
	assert.Empty(t, ev.Detail, "ungated git.push event must carry no Detail")
}

// TestHandlePush_EmptyRepoID_Bypass proves (b): a wired store with an EMPTY
// repoID (legacy tenant path without per-repo routing) bypasses the gate
// byte-identically — accepted, and ZERO fake-store invocations.
func TestHandlePush_EmptyRepoID_Bypass(t *testing.T) {
	hh := newHoldHarness(t)
	fake := &fakePushVerifyStore{}
	hh.h.pushVerify = fake
	hh.h.pushTrustThreshold = 3

	resp := hh.h.handlePush(context.Background(), hh.envelope("req-no-repo"),
		"alice@test", time.Now(), hh.scope("tid-1", ""))

	require.Equal(t, "accepted", resp.Category, "empty-repoID push must bypass the gate (log=%s)", hh.buf.String())
	assert.Contains(t, hh.buf.String(), "verdict=accepted")
	assert.Equal(t, 0, fake.callCount(), "bypass must make ZERO store calls")

	// Upstream advanced — the pushed file landed.
	files := runGit(t, hh.upstreamDir, "ls-tree", "--name-only", "refs/heads/main")
	assert.Contains(t, files, "infra.txt")
}

// TestHandlePush_LowHoldsWithCapture proves (c): a LOW repo's push is HELD —
// non-accepted verdict with the exact held line, upstream untouched, and the
// fake store received an InsertPending whose refspecs/ref tuples/shadow
// OIDs/realParent/diff are fully populated, with BOTH fake and real line
// values in the materialized diff. The staged commits are pinned in shadow.git.
func TestHandlePush_LowHoldsWithCapture(t *testing.T) {
	hh := newHoldHarness(t)
	fake := &fakePushVerifyStore{} // zero State ⇒ Derive ⇒ LOW
	hh.h.pushVerify = fake
	hh.h.pushTrustThreshold = 3

	resp := hh.h.handlePush(context.Background(), hh.envelope("req-low"),
		"alice@test", time.Now(), hh.scope("tid-1", "rid-1"))

	require.Equal(t, "held", resp.Category, "LOW push must be held (log=%s)", hh.buf.String())
	assert.Equal(t, "remote: lethe: push held for review — approve in the console", resp.Line)

	// Upstream untouched: the real main tip did not move.
	assert.Equal(t, hh.realMainSHA, hh.upstreamMain(t), "held push must not reach the upstream")

	// Audit: the stdout line renders the held category in the locked format.
	assert.Contains(t, hh.buf.String(), "verdict=rejected:held")

	// The full capture was persisted.
	require.Len(t, fake.inserted, 1, "exactly one pending hold must be inserted")
	row := fake.inserted[0]
	assert.NotEmpty(t, row.PushID)
	assert.Equal(t, "tid-1", row.TenantID)
	assert.Equal(t, "rid-1", row.RepoID)
	assert.Equal(t, "req-low", row.ReqID)
	assert.Equal(t, "alice@test", row.ClientIdentity)
	require.Len(t, row.Refspecs, 1)
	assert.True(t, strings.HasSuffix(row.Refspecs[0], ":refs/heads/main"),
		"refspec must target refs/heads/main verbatim, got %q", row.Refspecs[0])
	require.Len(t, row.RefTuples, 1)
	assert.Equal(t, pushverify.RefTuple{Name: "refs/heads/main", Old: hh.oldSHA, New: hh.newSHA}, row.RefTuples[0])
	require.Len(t, row.ShadowNews, 1, "one staged shadow OID per non-delete refspec")
	assert.Equal(t, hh.realMainSHA, row.RealParent, "realParent must be the real upstream parent")

	// The materialized diff carries BOTH sides: the fake value the developer
	// pushed and the real value Lethe would forward.
	foundPair := false
	for _, f := range row.Diff.Files {
		for _, l := range f.Lines {
			if l.Kind == "added" && strings.Contains(l.Fake, holdTestFake) && strings.Contains(l.Real, holdTestReal) {
				foundPair = true
			}
		}
	}
	assert.True(t, foundPair, "diff must pair fake (%s) with real (%s): %+v", holdTestFake, holdTestReal, row.Diff)
	assert.False(t, row.Diff.PairingDegraded, "structure-preserving substitution must pair cleanly")
	assert.False(t, row.Diff.CapHit)
	assert.Equal(t, len(row.Diff.Files), row.Diff.TotalFiles)
	assert.Equal(t, 1, row.Diff.CommitCount, "a single-commit push must record commit_count=1 (WR-02)")

	// The staged commit is pinned + the pin resolves to the captured OID.
	shadowDir := filepath.Join(hh.cache.MarksDir(hh.upstream), "shadow.git")
	pinned := runGit(t, shadowDir, "rev-parse", "refs/lethe/held/"+row.PushID+"/0")
	assert.Equal(t, row.ShadowNews[0], pinned)

	// The queryable audit event: pusher actor, denied, maturity in Detail.
	ev := hh.lastEvent(t)
	assert.Equal(t, "git.push.held", ev.Action)
	assert.Equal(t, audit.ResultDenied, ev.Result)
	assert.Equal(t, "alice@test", ev.Actor)
	assert.JSONEq(t, `{"maturity":"LOW"}`, string(ev.Detail))
}

// TestHandlePush_MaturityReadError_FailsClosed proves (d): a GetState error on
// a GATED repo REJECTS the push (auditUnknown path) — never a transparent
// forward. The gate is a security control (D-10).
func TestHandlePush_MaturityReadError_FailsClosed(t *testing.T) {
	hh := newHoldHarness(t)
	fake := &fakePushVerifyStore{stateErr: errors.New("postgres down")}
	hh.h.pushVerify = fake
	hh.h.pushTrustThreshold = 3

	resp := hh.h.handlePush(context.Background(), hh.envelope("req-err"),
		"alice@test", time.Now(), hh.scope("tid-1", "rid-1"))

	require.Equal(t, "unknown", resp.Category, "maturity-read error must fail CLOSED")
	assert.Contains(t, hh.buf.String(), "verdict=rejected:unknown")
	assert.Equal(t, hh.realMainSHA, hh.upstreamMain(t), "failed-closed push must not reach the upstream")
	assert.Empty(t, fake.inserted, "nothing must be captured on the fail-closed path")
}

// TestHandlePush_HighTransparentForward proves (e): a HIGH repo's push flows
// through pushUpstream transparently and the terminal git.push event carries
// Detail {"maturity":"HIGH"}.
func TestHandlePush_HighTransparentForward(t *testing.T) {
	hh := newHoldHarness(t)
	now := time.Now().UTC()
	fake := &fakePushVerifyStore{
		state: pushverify.State{
			CleanPushCount:      3,
			RoundtripVerifiedAt: &now,
			// LastFreezeAt nil: roundtrip is current + freeze-quiet trivially holds.
		},
	}
	hh.h.pushVerify = fake
	hh.h.pushTrustThreshold = 3

	resp := hh.h.handlePush(context.Background(), hh.envelope("req-high"),
		"alice@test", time.Now(), hh.scope("tid-1", "rid-1"))

	require.Equal(t, "accepted", resp.Category, "HIGH push must forward transparently (log=%s)", hh.buf.String())
	assert.Contains(t, hh.buf.String(), "verdict=accepted")

	// pushUpstream ran: the pushed file landed on the real upstream.
	files := runGit(t, hh.upstreamDir, "ls-tree", "--name-only", "refs/heads/main")
	assert.Contains(t, files, "infra.txt")

	// The gated transparent forward carries the maturity Detail (PUSH-03).
	ev := hh.lastEvent(t)
	assert.Equal(t, "git.push", ev.Action)
	assert.Equal(t, audit.ResultOK, ev.Result)
	assert.JSONEq(t, `{"maturity":"HIGH"}`, string(ev.Detail))

	assert.Empty(t, fake.inserted, "HIGH must not capture a hold")
}

// TestHandlePush_QueueFullCap proves (f): at the pending-holds cap the push is
// still rejected with the queue-full line, but NOTHING new is captured — no
// InsertPending, and the audit Detail flags queue_full.
func TestHandlePush_QueueFullCap(t *testing.T) {
	hh := newHoldHarness(t)
	fake := &fakePushVerifyStore{pendingCount: maxPendingHolds}
	hh.h.pushVerify = fake
	hh.h.pushTrustThreshold = 3

	resp := hh.h.handlePush(context.Background(), hh.envelope("req-full"),
		"alice@test", time.Now(), hh.scope("tid-1", "rid-1"))

	require.Equal(t, "held", resp.Category)
	assert.Equal(t, "remote: lethe: too many held pushes — review pending pushes in the console", resp.Line)
	assert.Contains(t, hh.buf.String(), "verdict=rejected:held")
	assert.Empty(t, fake.inserted, "queue-full must skip capture entirely")
	assert.Equal(t, hh.realMainSHA, hh.upstreamMain(t), "queue-full hold must not reach the upstream")

	ev := hh.lastEvent(t)
	assert.Equal(t, "git.push.held", ev.Action)
	assert.Equal(t, audit.ResultDenied, ev.Result)
	assert.JSONEq(t, `{"maturity":"LOW","queue_full":true}`, string(ev.Detail))
}
