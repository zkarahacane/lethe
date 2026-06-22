// pushverify_capture_test.go — tests for the capture-at-hold diff plumbing
// fixes from the Phase 29 code review (REVIEW.md CR-01/WR-01): the diff parser
// must NEVER silently truncate (a parse error fails the capture closed), and a
// mixed CREATE+UPDATE push must diff each CREATE against the empty tree, not
// the UPDATE's real parent.
package gateway

import (
	"bufio"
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

	"github.com/zkarahacane/lethe/internal/cache"
)

// TestParseUnifiedDiff_OverlongLine_FailsClosed pins CR-01: a single line
// longer than the 4 MiB scanner buffer must surface bufio.ErrTooLong instead
// of silently dropping everything after it (the pre-fix behaviour let an
// attacker hide arbitrary changes behind a >4 MiB line and have an admin
// approve them unseen).
func TestParseUnifiedDiff_OverlongLine_FailsClosed(t *testing.T) {
	long := strings.Repeat("x", 4*1024*1024+16)
	diff := "diff --git a/bundle.min.js b/bundle.min.js\n" +
		"index 0000000..1111111 100644\n" +
		"--- a/bundle.min.js\n" +
		"+++ b/bundle.min.js\n" +
		"@@ -0,0 +1,2 @@\n" +
		"+" + long + "\n" +
		"+hidden-after-the-long-line\n"

	_, _, err := parseUnifiedDiffReader(strings.NewReader(diff), maxHeldDiffFiles, maxHeldDiffLines)
	require.Error(t, err, "a >4 MiB line must surface a parse error, never silent truncation")
	assert.ErrorIs(t, err, bufio.ErrTooLong)
}

// TestParseUnifiedDiff_WellFormed_StillParses guards the happy path around the
// CR-01 signature change: a normal diff parses to the same shape as before.
func TestParseUnifiedDiff_WellFormed_StillParses(t *testing.T) {
	diff := "diff --git a/a.txt b/a.txt\n" +
		"index 1111111..2222222 100644\n" +
		"--- a/a.txt\n" +
		"+++ b/a.txt\n" +
		"@@ -1 +1 @@\n" +
		"-old\n" +
		"+new\n"

	files, truncated, err := parseUnifiedDiffReader(strings.NewReader(diff), maxHeldDiffFiles, maxHeldDiffLines)
	require.NoError(t, err)
	assert.False(t, truncated)
	require.Len(t, files, 1)
	assert.Equal(t, "a.txt", files[0].file)
	require.Len(t, files[0].lines, 2)
	assert.Equal(t, "removed", files[0].lines[0].kind)
	assert.Equal(t, "added", files[0].lines[1].kind)
}

// TestParseUnifiedDiffReader_Budgets pins the WR-03 streaming bounds: the
// parse stops (truncated=true) at the line and file budgets instead of
// materializing the whole diff.
func TestParseUnifiedDiffReader_Budgets(t *testing.T) {
	twoFiles := "diff --git a/a.txt b/a.txt\n" +
		"--- a/a.txt\n+++ b/a.txt\n@@ -0,0 +1,3 @@\n+l1\n+l2\n+l3\n" +
		"diff --git a/b.txt b/b.txt\n" +
		"--- a/b.txt\n+++ b/b.txt\n@@ -0,0 +1 @@\n+l4\n"

	t.Run("line budget truncates mid-file", func(t *testing.T) {
		files, truncated, err := parseUnifiedDiffReader(strings.NewReader(twoFiles), maxHeldDiffFiles, 2)
		require.NoError(t, err)
		assert.True(t, truncated, "exceeding the line budget must flag truncation")
		require.Len(t, files, 1)
		assert.Len(t, files[0].lines, 2, "exactly the budgeted lines are kept")
	})

	t.Run("file budget truncates at the next header", func(t *testing.T) {
		files, truncated, err := parseUnifiedDiffReader(strings.NewReader(twoFiles), 1, maxHeldDiffLines)
		require.NoError(t, err)
		assert.True(t, truncated, "exceeding the file budget must flag truncation")
		require.Len(t, files, 1)
		assert.Equal(t, "a.txt", files[0].file)
	})

	t.Run("exhausted budgets truncate immediately", func(t *testing.T) {
		files, truncated, err := parseUnifiedDiffReader(strings.NewReader(twoFiles), 0, 0)
		require.NoError(t, err)
		assert.True(t, truncated)
		assert.Empty(t, files)
	})
}

// TestParseShortStat covers the --shortstat true-totals parser (WR-03).
func TestParseShortStat(t *testing.T) {
	f, l := parseShortStat(" 3 files changed, 10 insertions(+), 2 deletions(-)\n")
	assert.Equal(t, 3, f)
	assert.Equal(t, 12, l)

	f, l = parseShortStat(" 1 file changed, 5 deletions(-)\n")
	assert.Equal(t, 1, f)
	assert.Equal(t, 5, l)

	f, l = parseShortStat("")
	assert.Equal(t, 0, f)
	assert.Equal(t, 0, l)
}

// stageBareChild creates one child commit of parent in hh.bareDir via plumbing
// (no work tree), adding file with content, pins it test-side so it stays
// ref-reachable, and returns its SHA. Sibling of holdHarness's inline staging.
func stageBareChild(t *testing.T, hh *holdHarness, parent, pin, file, content string) string {
	t.Helper()
	blobSHA := strings.TrimSpace(string(mustGitInput(t, hh.bareDir, []byte(content), "hash-object", "-w", "--stdin")))
	baseTree := runGit(t, hh.bareDir, "rev-parse", parent+"^{tree}")
	tmpIndex := filepath.Join(t.TempDir(), "tmpindex")
	envIndex := append(os.Environ(), "GIT_INDEX_FILE="+tmpIndex)
	runGitEnv(t, hh.bareDir, envIndex, "read-tree", baseTree)
	runGitEnv(t, hh.bareDir, envIndex, "update-index", "--add", "--cacheinfo", "100644", blobSHA, file)
	newTree := strings.TrimSpace(string(mustGitOutEnv(t, hh.bareDir, envIndex, "write-tree")))
	sha := runGit(t, hh.bareDir,
		"-c", "user.name=t", "-c", "user.email=t@t",
		"commit-tree", newTree, "-p", parent, "-m", "staged test content")
	runGit(t, hh.bareDir, "update-ref", pin, sha)
	return sha
}

// TestHandlePush_LowHold_OverlongDiffLine_FailsClosed is the behavioural pin
// for CR-01 on the genuine code path: a LOW push whose content carries a
// >4 MiB single line (a minified bundle shape) must REJECT with the unknown
// verdict — nothing captured, nothing persisted, upstream untouched — instead
// of staging a hold with a silently truncated review payload.
func TestHandlePush_LowHold_OverlongDiffLine_FailsClosed(t *testing.T) {
	hh := newHoldHarness(t)
	fake := &fakePushVerifyStore{} // zero State ⇒ Derive ⇒ LOW
	hh.h.pushVerify = fake
	hh.h.pushTrustThreshold = 3

	longLine := strings.Repeat("a", 4*1024*1024+64) + "\n"
	longSHA := stageBareChild(t, hh, hh.oldSHA, "refs/lethe/test/longline", "bundle.min.js", longLine)

	env := pushEnvelope{
		ReqID: "req-longline",
		Refs:  []HookRefspec{{Old: hh.oldSHA, New: longSHA, Name: "refs/heads/main"}},
	}
	resp := hh.h.handlePush(context.Background(), env,
		"alice@test", time.Now(), hh.scope("tid-1", "rid-1"))

	require.Equal(t, "unknown", resp.Category,
		"a hold whose review payload cannot be fully parsed must fail CLOSED (log=%s)", hh.buf.String())
	assert.Contains(t, hh.buf.String(), "verdict=rejected:unknown")
	assert.Contains(t, hh.buf.String(), "diff parse", "the failure must come from the diff parse step")
	assert.Empty(t, fake.inserted, "no pending hold may be persisted for an unparseable diff")
	assert.Equal(t, hh.realMainSHA, hh.upstreamMain(t), "the fail-closed push must not reach the upstream")
}

// TestHandlePush_LowHold_CapExceeded_HonestTotals pins the WR-03 capture
// bound end to end on the genuine code path: a push whose diff exceeds
// maxHeldDiffLines stores a payload truncated AT the cap with CapHit=true and
// TRUE totals from the --shortstat pass — never a silently complete-looking
// payload, and never an unbounded in-memory materialization.
func TestHandlePush_LowHold_CapExceeded_HonestTotals(t *testing.T) {
	hh := newHoldHarness(t)
	fake := &fakePushVerifyStore{} // zero State ⇒ Derive ⇒ LOW
	hh.h.pushVerify = fake
	hh.h.pushTrustThreshold = 3

	const totalLines = maxHeldDiffLines + 1000
	var sb strings.Builder
	for i := 0; i < totalLines; i++ {
		fmt.Fprintf(&sb, "line %06d\n", i)
	}
	bigSHA := stageBareChild(t, hh, hh.oldSHA, "refs/lethe/test/big", "big.txt", sb.String())

	env := pushEnvelope{
		ReqID: "req-cap",
		Refs:  []HookRefspec{{Old: hh.oldSHA, New: bigSHA, Name: "refs/heads/main"}},
	}
	resp := hh.h.handlePush(context.Background(), env,
		"alice@test", time.Now(), hh.scope("tid-1", "rid-1"))

	require.Equal(t, "held", resp.Category, "the oversized LOW push must still be held (log=%s)", hh.buf.String())
	require.Len(t, fake.inserted, 1)
	row := fake.inserted[0]

	assert.True(t, row.Diff.CapHit, "a capture that exceeded the line cap must flag CapHit")
	stored := 0
	for _, f := range row.Diff.Files {
		stored += len(f.Lines)
	}
	assert.LessOrEqual(t, stored, maxHeldDiffLines, "the stored payload must stay within the cap")
	assert.Equal(t, totalLines, row.Diff.TotalLines,
		"total_lines must carry the TRUE changed-line total from the shortstat pass")
	assert.Equal(t, 1, row.Diff.TotalFiles)
	assert.False(t, row.Diff.PairingDegraded,
		"aligned sides truncate at the same structural point and still pair cleanly")
}

// TestHandlePush_LowHold_MultiCommitCount pins WR-02: the captured payload
// records how many commits the push introduces, so the review UI can flag
// that the endpoints diff summarizes a multi-commit range (intermediate
// commit states are not shown).
func TestHandlePush_LowHold_MultiCommitCount(t *testing.T) {
	hh := newHoldHarness(t)
	fake := &fakePushVerifyStore{} // zero State ⇒ Derive ⇒ LOW
	hh.h.pushVerify = fake
	hh.h.pushTrustThreshold = 3

	a := stageBareChild(t, hh, hh.oldSHA, "refs/lethe/test/mc-a", "one.txt", "first\n")
	b := stageBareChild(t, hh, a, "refs/lethe/test/mc-b", "two.txt", "second\n")

	env := pushEnvelope{
		ReqID: "req-multicommit",
		Refs:  []HookRefspec{{Old: hh.oldSHA, New: b, Name: "refs/heads/main"}},
	}
	resp := hh.h.handlePush(context.Background(), env,
		"alice@test", time.Now(), hh.scope("tid-1", "rid-1"))

	require.Equal(t, "held", resp.Category, "the two-commit LOW push must be held (log=%s)", hh.buf.String())
	require.Len(t, fake.inserted, 1)
	assert.Equal(t, 2, fake.inserted[0].Diff.CommitCount,
		"a two-commit range must record commit_count=2 (WR-02)")
}

// stageChildCommit creates one child commit of parent in dir via plumbing,
// adding file with content, and returns its SHA (no ref is moved).
func stageChildCommit(t *testing.T, dir, parent, file, content string) string {
	t.Helper()
	blobSHA := strings.TrimSpace(string(mustGitInput(t, dir, []byte(content), "hash-object", "-w", "--stdin")))
	baseTree := runGit(t, dir, "rev-parse", parent+"^{tree}")
	tmpIndex := filepath.Join(t.TempDir(), "tmpindex")
	envIndex := append(os.Environ(), "GIT_INDEX_FILE="+tmpIndex)
	runGitEnv(t, dir, envIndex, "read-tree", baseTree)
	runGitEnv(t, dir, envIndex, "update-index", "--add", "--cacheinfo", "100644", blobSHA, file)
	newTree := strings.TrimSpace(string(mustGitOutEnv(t, dir, envIndex, "write-tree")))
	return runGit(t, dir,
		"-c", "user.name=t", "-c", "user.email=t@t",
		"commit-tree", newTree, "-p", parent, "-m", "staged child")
}

// stageOrphanCommit creates one parentless commit in dir whose tree holds a
// single file — the CREATE-side fixture (a new root, exactly what a pushed
// orphan branch stages).
func stageOrphanCommit(t *testing.T, dir, file, content string) string {
	t.Helper()
	blobSHA := strings.TrimSpace(string(mustGitInput(t, dir, []byte(content), "hash-object", "-w", "--stdin")))
	tmpIndex := filepath.Join(t.TempDir(), "tmpindex")
	envIndex := append(os.Environ(), "GIT_INDEX_FILE="+tmpIndex)
	runGitEnv(t, dir, envIndex, "update-index", "--add", "--cacheinfo", "100644", blobSHA, file)
	tree := strings.TrimSpace(string(mustGitOutEnv(t, dir, envIndex, "write-tree")))
	return runGit(t, dir,
		"-c", "user.name=t", "-c", "user.email=t@t",
		"commit-tree", tree, "-m", "orphan create")
}

// TestCaptureHeldPush_MixedCreateUpdate_CreateDiffsAgainstEmptyTree pins WR-01:
// in a MIXED CREATE+UPDATE push (legal — only UPDATEs count toward the
// boundary floor), the CREATE ref's real-side diff must be computed against
// the EMPTY TREE, not against the UPDATE's realParent. Pre-fix, the CREATE's
// real diff used the unrelated UPDATE base, mismatched the fake side's shape
// and forced PairingDegraded=true on the whole payload.
func TestCaptureHeldPush_MixedCreateUpdate_CreateDiffsAgainstEmptyTree(t *testing.T) {
	requireGit(t)
	tmp := t.TempDir()
	upstreamDir, seedSHA := seedUpstream(t, tmp)
	upstream := "file://" + upstreamDir

	c, err := cache.New(t.TempDir(), time.Hour, &stubReverseRunner{}, "test-fp")
	require.NoError(t, err)

	const tenant, repo = "tid-mixed", "rid-mixed"
	marksDir := c.MarksDirForRepo(tenant, repo, upstream)
	require.NoError(t, os.MkdirAll(marksDir, 0700))
	shadowDir := filepath.Join(marksDir, "shadow.git")
	runGit(t, "", "clone", "--bare", "--mirror", upstream, shadowDir)

	// The "anonymized" bare the developer pushed into (structure parity with
	// the shadow is what the pairing compares; identical content is fine here).
	bareDir := filepath.Join(tmp, "bare.git")
	runGit(t, "", "clone", "--bare", "--mirror", upstream, bareDir)

	// UPDATE: a child of main on both sides. CREATE: an orphan root on both
	// sides (a pushed new branch with its own history).
	updShadow := stageChildCommit(t, shadowDir, seedSHA, "u.txt", "update-side\n")
	updBare := stageChildCommit(t, bareDir, seedSHA, "u.txt", "update-side\n")
	creShadow := stageOrphanCommit(t, shadowDir, "c.txt", "create-side\n")
	creBare := stageOrphanCommit(t, bareDir, "c.txt", "create-side\n")

	fake := &fakePushVerifyStore{}
	buf := &bytes.Buffer{}
	h := &ReadHandler{cache: c, logger: log.New(buf, "", 0), pushVerify: fake}

	env := pushEnvelope{
		ReqID: "req-mixed",
		Refs: []HookRefspec{
			{Old: seedSHA, New: updBare, Name: "refs/heads/main"},     // the one UPDATE
			{Old: zeroOIDPush, New: creBare, Name: "refs/heads/feat"}, // the CREATE
		},
	}
	refspecs := []string{updShadow + ":refs/heads/main", creShadow + ":refs/heads/feat"}
	ps := pushScope{tenantID: tenant, repoID: repo, upstream: upstream, marksDir: marksDir, repoDir: bareDir}

	resp := h.captureHeldPush(context.Background(), env, "alice@test", time.Now(),
		ps, shadowDir, refspecs, seedSHA /* the UPDATE's realParent */, nil)

	require.Equal(t, "held", resp.Category, "the mixed push must be held (log=%s)", buf.String())
	require.Len(t, fake.inserted, 1)
	row := fake.inserted[0]

	// THE WR-01 pin: both sides pair cleanly — the CREATE diffed against the
	// empty tree on BOTH sides, so the shapes align.
	assert.False(t, row.Diff.PairingDegraded,
		"a mixed CREATE+UPDATE push must pair cleanly (the CREATE must diff against the empty tree): %+v", row.Diff)

	// The CREATE's entry shows exactly its own content — never a delta against
	// the UPDATE's base (which would surface seed-file removals).
	var createFile *struct {
		lines int
		added bool
	}
	for _, f := range row.Diff.Files {
		if f.File != "c.txt" {
			continue
		}
		entry := struct {
			lines int
			added bool
		}{lines: len(f.Lines)}
		for _, l := range f.Lines {
			if l.Kind == "added" && strings.Contains(l.Real, "create-side") {
				entry.added = true
			}
			assert.NotEqual(t, "removed", l.Kind,
				"the CREATE diff must not contain removals from an unrelated base: %+v", f)
		}
		createFile = &entry
	}
	require.NotNil(t, createFile, "the CREATE's file must appear in the captured diff: %+v", row.Diff)
	assert.True(t, createFile.added, "the CREATE's own content must be the diff body")
	assert.Equal(t, 1, createFile.lines, "the CREATE diff vs the empty tree holds exactly its own line")
}
