// pushverify_forward_test.go — tests for the out-of-band held-push replay
// (plan 29-02 Task 3): ForwardHeldPush happy path / stale stage / unknown id /
// unreachable upstream / lock contention / double-approve race, and
// RejectHeldPush's no-upstream-contact guarantee. Real temp git fixtures
// (bare upstream + staged shadow.git) over the fake PushVerifyStore from
// pushverify_hold_test.go.
package gateway

import (
	"bytes"
	"context"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zkarahacane/lethe/internal/cache"
	"github.com/zkarahacane/lethe/internal/pushverify"
)

// runGitMayFail runs git and returns (combinedOutput, err) without failing the
// test — for assertions that EXPECT a non-zero exit (e.g. a deleted pin). The
// in-package sibling of gateway_test's runGitAllowErr.
func runGitMayFail(dir string, args ...string) ([]byte, error) {
	cmd := exec.Command("git", args...)
	if dir != "" {
		cmd.Dir = dir
	}
	return cmd.CombinedOutput()
}

const (
	fwdTenant = "tid-fwd"
	fwdRepo   = "rid-fwd"
	fwdPushID = "11111111-2222-3333-4444-555555555555"
)

// forwardHarness stages exactly what a LOW hold leaves behind: a shadow.git
// (mirror of the real upstream + ONE staged commit, pinned under
// refs/lethe/held/<pushID>/0) at the per-(tenant,repo,upstream) marks dir, and
// a pending row in the fake store capturing the replay set.
type forwardHarness struct {
	h           *ReadHandler
	cache       *cache.Cache
	upstreamDir string
	upstream    string
	shadowDir   string
	seedSHA     string // real upstream main tip before any forward
	stagedSHA   string // the staged (held) shadow-side commit
	fake        *fakePushVerifyStore
	buf         *bytes.Buffer
}

// stageShadowCommit creates one child commit of refs/heads/main inside the
// bare shadowDir via plumbing (no work tree) and returns its SHA. The commit
// is deliberately NOT attached to refs/heads/main — like a fast-import staged
// hold, it is reachable only via the pin the caller writes.
func stageShadowCommit(t *testing.T, shadowDir string) string {
	t.Helper()
	oldSHA := runGit(t, shadowDir, "rev-parse", "refs/heads/main")
	blobSHA := strings.TrimSpace(string(mustGitInput(t, shadowDir, []byte("internal.corp.example\n"), "hash-object", "-w", "--stdin")))
	baseTree := runGit(t, shadowDir, "rev-parse", "refs/heads/main^{tree}")
	tmpIndex := filepath.Join(t.TempDir(), "tmpindex")
	envIndex := append(os.Environ(), "GIT_INDEX_FILE="+tmpIndex)
	runGitEnv(t, shadowDir, envIndex, "read-tree", baseTree)
	runGitEnv(t, shadowDir, envIndex, "update-index", "--add", "--cacheinfo", "100644", blobSHA, "infra.txt")
	newTree := strings.TrimSpace(string(mustGitOutEnv(t, shadowDir, envIndex, "write-tree")))
	return runGit(t, shadowDir,
		"-c", "user.name=t", "-c", "user.email=t@t",
		"commit-tree", newTree, "-p", oldSHA, "-m", "held content")
}

// newForwardHarnessFor stages the hold for `upstream` (the URL ForwardHeldPush
// will be called with — it keys the shadow location) with shadow content
// mirrored from cloneSource (a real repo). Splitting the two lets the
// unreachable-upstream test stage a valid shadow under a bogus upstream key.
func newForwardHarnessFor(t *testing.T, upstream, cloneSource, upstreamDir, seedSHA string) *forwardHarness {
	t.Helper()
	requireGit(t)

	c, err := cache.New(t.TempDir(), time.Hour, &stubReverseRunner{}, "test-fp")
	require.NoError(t, err)

	marksDir := c.MarksDirForRepo(fwdTenant, fwdRepo, upstream)
	require.NoError(t, os.MkdirAll(marksDir, 0700))
	shadowDir := filepath.Join(marksDir, "shadow.git")
	runGit(t, "", "clone", "--bare", "--mirror", cloneSource, shadowDir)

	stagedSHA := stageShadowCommit(t, shadowDir)
	oldSHA := runGit(t, shadowDir, "rev-parse", "refs/heads/main")
	// Pin exactly as captureHeldPush does at hold time.
	runGit(t, shadowDir, "update-ref", "refs/lethe/held/"+fwdPushID+"/0", stagedSHA)

	fake := &fakePushVerifyStore{
		rows: map[string]pushverify.PendingPush{
			fwdPushID: {
				PushID:         fwdPushID,
				TenantID:       fwdTenant,
				RepoID:         fwdRepo,
				ReqID:          "req-fwd",
				ClientIdentity: "alice@test",
				Refspecs:       []string{stagedSHA + ":refs/heads/main"},
				RefTuples:      []pushverify.RefTuple{{Name: "refs/heads/main", Old: oldSHA, New: stagedSHA}},
				ShadowNews:     []string{stagedSHA},
				RealParent:     seedSHA,
				HeldAt:         time.Now().UTC(),
			},
		},
	}

	buf := &bytes.Buffer{}
	h := &ReadHandler{
		cache:      c,
		logger:     log.New(buf, "", 0),
		pushVerify: fake,
	}

	return &forwardHarness{
		h:           h,
		cache:       c,
		upstreamDir: upstreamDir,
		upstream:    upstream,
		shadowDir:   shadowDir,
		seedSHA:     seedSHA,
		stagedSHA:   stagedSHA,
		fake:        fake,
		buf:         buf,
	}
}

func newForwardHarness(t *testing.T) *forwardHarness {
	t.Helper()
	requireGit(t)
	tmp := t.TempDir()
	upstreamDir, seedSHA := seedUpstream(t, tmp)
	upstream := "file://" + upstreamDir
	return newForwardHarnessFor(t, upstream, upstream, upstreamDir, seedSHA)
}

func (fh *forwardHarness) rowPresent(t *testing.T) bool {
	t.Helper()
	_, found, err := fh.fake.GetPending(context.Background(), fwdTenant, fwdRepo, fwdPushID)
	require.NoError(t, err)
	return found
}

func (fh *forwardHarness) upstreamMain(t *testing.T) string {
	t.Helper()
	return runGit(t, fh.upstreamDir, "rev-parse", "refs/heads/main")
}

// TestForwardHeldPush_HappyPath proves (a): an approved hold staged in a real
// temp shadow.git replays to the real upstream — refs advance to the staged
// commit, the row is deleted, the pin is removed, and RecordCleanPush fires
// exactly once.
func TestForwardHeldPush_HappyPath(t *testing.T) {
	fh := newForwardHarness(t)

	verdict, err := fh.h.ForwardHeldPush(context.Background(),
		fwdTenant, fwdRepo, fh.upstream, "", nil, fwdPushID)

	require.NoError(t, err, "log=%s", fh.buf.String())
	assert.Equal(t, "accepted", verdict.Category)

	// The real upstream advanced to exactly the reviewed staged commit.
	assert.Equal(t, fh.stagedSHA, fh.upstreamMain(t), "upstream main must be the staged commit")

	// Row deleted (a retried approve sees ErrNotFound — test below).
	assert.False(t, fh.rowPresent(t), "pending row must be deleted after an accepted forward")

	// The D-01 counter incremented exactly once, tied to upstream-ACCEPTED.
	assert.Len(t, fh.fake.cleanPushes, 1, "RecordCleanPush must fire exactly once")

	// The pin was removed.
	_, pinErr := runGitMayFail(fh.shadowDir, "rev-parse", "--verify", "refs/lethe/held/"+fwdPushID+"/0")
	assert.Error(t, pinErr, "held pin must be deleted after an accepted forward")
}

// TestForwardHeldPush_StaleStage proves (b): removing the per-repo tree
// (simulating InvalidateForRepo's os.RemoveAll — the freeze wipe vector)
// between hold and forward yields pushverify.ErrStale, the row SURVIVES, and
// nothing reaches the upstream.
func TestForwardHeldPush_StaleStage(t *testing.T) {
	fh := newForwardHarness(t)
	require.NoError(t, os.RemoveAll(fh.cache.MarksDirForRepo(fwdTenant, fwdRepo, fh.upstream)))

	_, err := fh.h.ForwardHeldPush(context.Background(),
		fwdTenant, fwdRepo, fh.upstream, "", nil, fwdPushID)

	require.Error(t, err)
	assert.ErrorIs(t, err, pushverify.ErrStale)
	assert.True(t, fh.rowPresent(t), "stale stage must leave the pending row INTACT")
	assert.Equal(t, fh.seedSHA, fh.upstreamMain(t), "stale stage must not touch the upstream")
	assert.Empty(t, fh.fake.cleanPushes, "no counter increment without an accepted forward")
}

// TestForwardHeldPush_MissingStagedCommit proves the second staleness vector:
// the shadow tree exists but a staged OID no longer resolves → ErrStale, row
// intact.
func TestForwardHeldPush_MissingStagedCommit(t *testing.T) {
	fh := newForwardHarness(t)

	// Corrupt the capture: point the row at an OID that does not exist.
	row := fh.fake.rows[fwdPushID]
	row.ShadowNews = []string{strings.Repeat("ab", 20)} // valid-shape, absent
	fh.fake.rows[fwdPushID] = row

	_, err := fh.h.ForwardHeldPush(context.Background(),
		fwdTenant, fwdRepo, fh.upstream, "", nil, fwdPushID)

	assert.ErrorIs(t, err, pushverify.ErrStale)
	assert.True(t, fh.rowPresent(t))
	assert.Equal(t, fh.seedSHA, fh.upstreamMain(t))
}

// TestForwardHeldPush_UnknownPushID proves (c): a pushID with no pending row
// maps to pushverify.ErrNotFound.
func TestForwardHeldPush_UnknownPushID(t *testing.T) {
	fh := newForwardHarness(t)

	_, err := fh.h.ForwardHeldPush(context.Background(),
		fwdTenant, fwdRepo, fh.upstream, "", nil, "00000000-aaaa-bbbb-cccc-dddddddddddd")

	assert.ErrorIs(t, err, pushverify.ErrNotFound)
}

// TestForwardHeldPush_UpstreamUnreachable proves (d): a replay against an
// unreachable upstream yields pushverify.ErrUpstream and the row stays INTACT
// (held-safe, retryable).
func TestForwardHeldPush_UpstreamUnreachable(t *testing.T) {
	requireGit(t)
	tmp := t.TempDir()
	upstreamDir, seedSHA := seedUpstream(t, tmp)
	// The shadow is staged under the BOGUS upstream key (the URL the forward
	// targets); its content is mirrored from the real seeded repo.
	bogus := "file://" + filepath.Join(tmp, "gone", "upstream.git")
	fh := newForwardHarnessFor(t, bogus, "file://"+upstreamDir, upstreamDir, seedSHA)

	_, err := fh.h.ForwardHeldPush(context.Background(),
		fwdTenant, fwdRepo, bogus, "", nil, fwdPushID)

	require.Error(t, err)
	assert.ErrorIs(t, err, pushverify.ErrUpstream)
	assert.True(t, fh.rowPresent(t), "upstream failure must leave the pending row INTACT")
	assert.Empty(t, fh.fake.cleanPushes)
}

// TestForwardHeldPush_LockContention_ErrBusy proves the bounded-lock path: a
// held per-repo push lock (an in-flight clone/push) makes ForwardHeldPush give
// up with pushverify.ErrBusy instead of blocking indefinitely. The ctx
// deadline shortens the wait so the test is fast; the hard bound is
// forwardLockTimeout (~5s).
func TestForwardHeldPush_LockContention_ErrBusy(t *testing.T) {
	fh := newForwardHarness(t)

	release := fh.cache.AcquirePushLockForRepo(fwdTenant, fwdRepo, fh.upstream)
	defer release()

	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := fh.h.ForwardHeldPush(ctx, fwdTenant, fwdRepo, fh.upstream, "", nil, fwdPushID)

	assert.ErrorIs(t, err, pushverify.ErrBusy)
	assert.Less(t, time.Since(start), 6*time.Second, "must give up within the bounded window")
	assert.True(t, fh.rowPresent(t), "busy must leave the pending row INTACT")
	assert.Equal(t, fh.seedSHA, fh.upstreamMain(t))
}

// TestForwardHeldPush_DoubleApprove proves (f): the second of two approves
// sees no row after the first deletes it — ErrNotFound, no double-forward, no
// double-increment.
func TestForwardHeldPush_DoubleApprove(t *testing.T) {
	fh := newForwardHarness(t)
	ctx := context.Background()

	_, err := fh.h.ForwardHeldPush(ctx, fwdTenant, fwdRepo, fh.upstream, "", nil, fwdPushID)
	require.NoError(t, err)

	_, err = fh.h.ForwardHeldPush(ctx, fwdTenant, fwdRepo, fh.upstream, "", nil, fwdPushID)
	assert.ErrorIs(t, err, pushverify.ErrNotFound, "second approve must see no row")

	assert.Len(t, fh.fake.cleanPushes, 1, "counter must not double-increment")
	assert.Equal(t, fh.stagedSHA, fh.upstreamMain(t), "upstream state unchanged by the second approve")
}

// TestRejectHeldPush proves (e): reject deletes the row and the pin WITHOUT
// any upstream interaction — the upstream tip never moves — and a second
// reject of the same id is ErrNotFound (idempotent-safe).
func TestRejectHeldPush(t *testing.T) {
	fh := newForwardHarness(t)
	ctx := context.Background()

	err := fh.h.RejectHeldPush(ctx, fwdTenant, fwdRepo, fh.upstream, fwdPushID)
	require.NoError(t, err)

	// Row gone; upstream untouched; counter untouched.
	assert.False(t, fh.rowPresent(t), "reject must delete the pending row")
	assert.Equal(t, fh.seedSHA, fh.upstreamMain(t), "reject must never invoke pushUpstream (upstream refs unchanged)")
	assert.Empty(t, fh.fake.cleanPushes, "reject must not increment the clean-push counter")

	// Pin removed best-effort.
	_, pinErr := runGitMayFail(fh.shadowDir, "rev-parse", "--verify", "refs/lethe/held/"+fwdPushID+"/0")
	assert.Error(t, pinErr, "held pin must be deleted on reject")

	// Idempotent-safe: the row is already gone.
	assert.ErrorIs(t,
		fh.h.RejectHeldPush(ctx, fwdTenant, fwdRepo, fh.upstream, fwdPushID),
		pushverify.ErrNotFound)
}

// advanceUpstreamMain creates one out-of-band child commit of main directly
// in the bare upstream (simulating a push that bypassed Lethe between hold
// and approval) and returns the new tip.
func advanceUpstreamMain(t *testing.T, upstreamDir string) string {
	t.Helper()
	tip := runGit(t, upstreamDir, "rev-parse", "refs/heads/main")
	tree := runGit(t, upstreamDir, "rev-parse", "refs/heads/main^{tree}")
	sha := runGit(t, upstreamDir,
		"-c", "user.name=t", "-c", "user.email=t@t",
		"commit-tree", tree, "-p", tip, "-m", "out-of-band push")
	runGit(t, upstreamDir, "update-ref", "refs/heads/main", sha)
	return sha
}

// TestForwardHeldPush_ForceRefspec_UpstreamMoved_ErrStale pins WR-07: a
// refspec captured with the '+' force prefix must NOT clobber upstream
// movement that happened between hold and approval. The probe compares the
// upstream's current tip against the hold-time expectation (RealParent) and
// surfaces ErrStale with the row INTACT — the out-of-band commit survives.
func TestForwardHeldPush_ForceRefspec_UpstreamMoved_ErrStale(t *testing.T) {
	fh := newForwardHarness(t)
	row := fh.fake.rows[fwdPushID]
	row.Refspecs = []string{"+" + fh.stagedSHA + ":refs/heads/main"}
	fh.fake.rows[fwdPushID] = row

	moved := advanceUpstreamMain(t, fh.upstreamDir)

	_, err := fh.h.ForwardHeldPush(context.Background(),
		fwdTenant, fwdRepo, fh.upstream, "", nil, fwdPushID)

	require.Error(t, err)
	assert.ErrorIs(t, err, pushverify.ErrStale,
		"a moved upstream under a force refspec must surface ErrStale, never a clobber")
	assert.True(t, fh.rowPresent(t), "the pending row must survive (the admin re-reviews)")
	assert.Equal(t, moved, fh.upstreamMain(t), "the out-of-band commit must NOT be clobbered")
	assert.Empty(t, fh.fake.cleanPushes)
}

// TestForwardHeldPush_ForceRefspec_UpstreamUnmoved_Forwards proves the WR-07
// probe is not over-eager: an unmoved upstream (current tip == the hold-time
// RealParent) lets the force replay proceed and accept normally.
func TestForwardHeldPush_ForceRefspec_UpstreamUnmoved_Forwards(t *testing.T) {
	fh := newForwardHarness(t)
	row := fh.fake.rows[fwdPushID]
	row.Refspecs = []string{"+" + fh.stagedSHA + ":refs/heads/main"}
	fh.fake.rows[fwdPushID] = row

	verdict, err := fh.h.ForwardHeldPush(context.Background(),
		fwdTenant, fwdRepo, fh.upstream, "", nil, fwdPushID)

	require.NoError(t, err, "log=%s", fh.buf.String())
	assert.Equal(t, "accepted", verdict.Category)
	assert.Equal(t, fh.stagedSHA, fh.upstreamMain(t), "the unmoved upstream must receive the replay")
	assert.False(t, fh.rowPresent(t))
}

// TestRejectHeldPush_LockContention_ErrBusy pins WR-06: reject takes the SAME
// bounded per-repo push lock as approve, so a reject can never interleave
// with an in-flight approve's replay (the "upstream left untouched" response
// and the git.push.rejected audit event stay factual). A held lock makes
// RejectHeldPush give up with pushverify.ErrBusy, row INTACT.
func TestRejectHeldPush_LockContention_ErrBusy(t *testing.T) {
	fh := newForwardHarness(t)

	release := fh.cache.AcquirePushLockForRepo(fwdTenant, fwdRepo, fh.upstream)
	defer release()

	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	start := time.Now()
	err := fh.h.RejectHeldPush(ctx, fwdTenant, fwdRepo, fh.upstream, fwdPushID)

	assert.ErrorIs(t, err, pushverify.ErrBusy)
	assert.Less(t, time.Since(start), 6*time.Second, "must give up within the bounded window")
	assert.True(t, fh.rowPresent(t), "a busy reject must leave the pending row INTACT")
	assert.Equal(t, fh.seedSHA, fh.upstreamMain(t), "a busy reject must not touch anything")
}

// TestRejectHeldPush_ShadowAlreadyWiped proves the pin removal is best-effort:
// rejecting a hold whose shadow tree is already gone (Pitfall 1) still deletes
// the row and returns nil.
func TestRejectHeldPush_ShadowAlreadyWiped(t *testing.T) {
	fh := newForwardHarness(t)
	require.NoError(t, os.RemoveAll(fh.cache.MarksDirForRepo(fwdTenant, fwdRepo, fh.upstream)))

	err := fh.h.RejectHeldPush(context.Background(), fwdTenant, fwdRepo, fh.upstream, fwdPushID)
	require.NoError(t, err, "reject must succeed even when the shadow tree is gone")
	assert.False(t, fh.rowPresent(t))
}
