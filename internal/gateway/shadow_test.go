// shadow_test.go — Phase 4 Plan 04-04 shadow.git lifecycle tests.
//
// Covers:
//   - D-02 lazy init (ensureShadow): first push clones the bare mirror;
//     subsequent calls are idempotent no-ops.
//   - D-09 per-ref refspec computation (computeRefspecs): force flag
//     (Landmine 4), all-deletes (Landmine 5), create (oldrev all-zeroes).
//   - pushUpstream: `git push --atomic` argv + stderr classification wiring.
//   - parsePushImportMarks: bare-side SHA → shadow-side SHA composition over
//     the two fast-export/fast-import marks files (Landmine: missing files are
//     not an error).
//
// These are white-box tests (package gateway) so they can exercise the
// unexported ensureShadow / computeRefspecs / pushUpstream / parsePushImportMarks
// directly. Integration sub-tests that shell out to `git` skip when git is not on
// PATH.
package gateway

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const zeroTestOID = "0000000000000000000000000000000000000000"

// runGit runs git with the given args in dir and returns trimmed stdout,
// failing the test on error. dir="" inherits the process working directory.
func runGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	if dir != "" {
		cmd.Dir = dir
	}
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "git %v\n%s", args, out)
	return strings.TrimSpace(string(out))
}

// requireGit skips the test if git is not on PATH.
func requireGit(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not on PATH")
	}
}

// seedUpstream creates a bare upstream repo at <tmp>/upstream.git, pushes one
// commit on refs/heads/main into it via a transient working clone, and returns
// the upstream dir path plus the commit SHA.
func seedUpstream(t *testing.T, tmp string) (upstreamDir, commitSHA string) {
	t.Helper()
	upstreamDir = filepath.Join(tmp, "upstream.git")
	runGit(t, "", "init", "--bare", upstreamDir)

	work := filepath.Join(tmp, "work")
	runGit(t, "", "init", work)
	runGit(t, work, "config", "user.email", "test@lethe.local")
	runGit(t, work, "config", "user.name", "Lethe Test")
	require.NoError(t, os.WriteFile(filepath.Join(work, "file.txt"), []byte("hello\n"), 0644))
	runGit(t, work, "add", "file.txt")
	runGit(t, work, "commit", "-m", "seed")
	runGit(t, work, "branch", "-M", "main")
	runGit(t, work, "push", upstreamDir, "main:refs/heads/main")
	commitSHA = runGit(t, work, "rev-parse", "HEAD")
	return upstreamDir, commitSHA
}

// TestEnsureShadow_LazyInit verifies D-02: first call clones a bare mirror of
// upstream into <marksDir>/shadow.git; the second call is an idempotent no-op.
func TestEnsureShadow_LazyInit(t *testing.T) {
	requireGit(t)
	tmp := t.TempDir()
	upstreamDir, _ := seedUpstream(t, tmp)
	marksDir := filepath.Join(tmp, "marks")
	require.NoError(t, os.MkdirAll(marksDir, 0700))

	ctx := context.Background()
	shadowDir, err := ensureShadow(ctx, "file://"+upstreamDir, marksDir)
	require.NoError(t, err)
	assert.Equal(t, filepath.Join(marksDir, "shadow.git"), shadowDir)

	// objects/ proves the bare mirror was materialised.
	_, statErr := os.Stat(filepath.Join(shadowDir, "objects"))
	require.NoError(t, statErr, "shadow.git/objects must exist after lazy init")

	// Record the mtime of the objects dir so we can prove the second call does
	// NOT re-clone (a re-clone would replace the directory).
	infoBefore, err := os.Stat(filepath.Join(shadowDir, "objects"))
	require.NoError(t, err)

	shadowDir2, err := ensureShadow(ctx, "file://"+upstreamDir, marksDir)
	require.NoError(t, err, "second ensureShadow must be a no-op, not an error")
	assert.Equal(t, shadowDir, shadowDir2)

	infoAfter, err := os.Stat(filepath.Join(shadowDir, "objects"))
	require.NoError(t, err)
	assert.Equal(t, infoBefore.ModTime(), infoAfter.ModTime(),
		"second ensureShadow must not re-clone (objects mtime unchanged)")
}

// setupShadowWithCommits initialises a shadow bare repo with a linear or
// divergent history and returns the shadowDir plus the relevant SHAs. When
// diverge is true, newSHA is NOT a descendant of oldSHA (force scenario);
// otherwise newSHA descends from oldSHA (fast-forward scenario).
func setupShadowWithCommits(t *testing.T, tmp string, diverge bool) (shadowDir, oldSHA, newSHA string) {
	t.Helper()
	work := filepath.Join(tmp, "shadow-work")
	runGit(t, "", "init", work)
	runGit(t, work, "config", "user.email", "test@lethe.local")
	runGit(t, work, "config", "user.name", "Lethe Test")

	require.NoError(t, os.WriteFile(filepath.Join(work, "a.txt"), []byte("base\n"), 0644))
	runGit(t, work, "add", "a.txt")
	runGit(t, work, "commit", "-m", "base")
	runGit(t, work, "branch", "-M", "main")
	oldSHA = runGit(t, work, "rev-parse", "HEAD")

	if diverge {
		// Make newSHA an unrelated root commit so it is NOT a descendant of oldSHA.
		runGit(t, work, "checkout", "--orphan", "other")
		runGit(t, work, "rm", "-rf", ".")
		require.NoError(t, os.WriteFile(filepath.Join(work, "b.txt"), []byte("divergent\n"), 0644))
		runGit(t, work, "add", "b.txt")
		runGit(t, work, "commit", "-m", "divergent")
		newSHA = runGit(t, work, "rev-parse", "HEAD")
	} else {
		require.NoError(t, os.WriteFile(filepath.Join(work, "a.txt"), []byte("base\nmore\n"), 0644))
		runGit(t, work, "add", "a.txt")
		runGit(t, work, "commit", "-m", "follow-up")
		newSHA = runGit(t, work, "rev-parse", "HEAD")
	}

	// Build a bare shadow.git that contains both commits.
	shadowDir = filepath.Join(tmp, "shadow.git")
	runGit(t, "", "init", "--bare", shadowDir)
	runGit(t, work, "push", shadowDir, oldSHA+":refs/heads/old")
	runGit(t, work, "push", shadowDir, newSHA+":refs/heads/new")
	return shadowDir, oldSHA, newSHA
}

// writeMarks writes a fast-export/fast-import-style marks file mapping the given
// mark IDs to SHAs (":<mark> <sha>\n" per line).
func writeMarks(t *testing.T, path string, marks map[string]string) {
	t.Helper()
	var b strings.Builder
	for mark, sha := range marks {
		b.WriteString(":" + mark + " " + sha + "\n")
	}
	require.NoError(t, os.WriteFile(path, []byte(b.String()), 0644))
}

// TestComputeRefspecs_ForceFlag verifies Landmine 4: an UPDATE whose new tip is
// NOT a descendant of the old tip yields a force ("+") refspec; the
// fast-forward control case yields a plain refspec.
func TestComputeRefspecs_ForceFlag(t *testing.T) {
	requireGit(t)
	ctx := context.Background()

	t.Run("force when new is not a descendant of old", func(t *testing.T) {
		tmp := t.TempDir()
		shadowDir, oldSHA, newSHA := setupShadowWithCommits(t, tmp, true)

		// Synthetic marks: hook reports anonymized bare SHAs; the marks files map
		// them to the shadow SHAs. Use the same value for bare and shadow so the
		// composition is exercised end-to-end.
		bareOld, bareNew := "bareold", "barenew"
		exportPath := filepath.Join(tmp, "push-export-marks.txt")
		importPath := filepath.Join(tmp, "push-import-marks.txt")
		writeMarks(t, exportPath, map[string]string{"1": bareOld, "2": bareNew})
		writeMarks(t, importPath, map[string]string{"1": oldSHA, "2": newSHA})

		tuples := []HookTuple{{Old: bareOld, New: bareNew, Refname: "refs/heads/main"}}
		pos, neg, refspecs, err := computeRefspecs(ctx, shadowDir, exportPath, importPath, tuples)
		require.NoError(t, err)
		assert.Equal(t, []string{bareNew}, pos)
		assert.Equal(t, []string{bareOld}, neg)
		require.Len(t, refspecs, 1)
		assert.True(t, strings.HasPrefix(refspecs[0], "+"),
			"force refspec must start with + (got %q)", refspecs[0])
		assert.Equal(t, "+"+newSHA+":refs/heads/main", refspecs[0])
	})

	t.Run("fast-forward when new descends from old", func(t *testing.T) {
		tmp := t.TempDir()
		shadowDir, oldSHA, newSHA := setupShadowWithCommits(t, tmp, false)

		bareOld, bareNew := "bareold", "barenew"
		exportPath := filepath.Join(tmp, "push-export-marks.txt")
		importPath := filepath.Join(tmp, "push-import-marks.txt")
		writeMarks(t, exportPath, map[string]string{"1": bareOld, "2": bareNew})
		writeMarks(t, importPath, map[string]string{"1": oldSHA, "2": newSHA})

		tuples := []HookTuple{{Old: bareOld, New: bareNew, Refname: "refs/heads/main"}}
		_, _, refspecs, err := computeRefspecs(ctx, shadowDir, exportPath, importPath, tuples)
		require.NoError(t, err)
		require.Len(t, refspecs, 1)
		assert.False(t, strings.HasPrefix(refspecs[0], "+"),
			"fast-forward refspec must NOT start with + (got %q)", refspecs[0])
		assert.Equal(t, newSHA+":refs/heads/main", refspecs[0])
	})
}

// TestComputeRefspecs_AllDeletes verifies Landmine 5: when every tuple is a
// delete (newrev all-zeroes), no positive/negative revs are produced and each
// refspec is a delete (":<refname>").
func TestComputeRefspecs_AllDeletes(t *testing.T) {
	requireGit(t)
	ctx := context.Background()
	tmp := t.TempDir()
	shadowDir := filepath.Join(tmp, "shadow.git")
	runGit(t, "", "init", "--bare", shadowDir)

	tuples := []HookTuple{
		{Old: "aaa", New: zeroTestOID, Refname: "refs/heads/a"},
		{Old: "bbb", New: zeroTestOID, Refname: "refs/heads/b"},
		{Old: "ccc", New: zeroTestOID, Refname: "refs/tags/c"},
	}
	// Marks files intentionally absent — deletes never consult the map.
	pos, neg, refspecs, err := computeRefspecs(ctx, shadowDir,
		filepath.Join(tmp, "missing-export.txt"), filepath.Join(tmp, "missing-import.txt"), tuples)
	require.NoError(t, err)
	assert.Nil(t, pos, "all-deletes: positiveRevs must be nil")
	assert.Nil(t, neg, "all-deletes: negativeRevs must be nil")
	assert.Equal(t, []string{
		":refs/heads/a",
		":refs/heads/b",
		":refs/tags/c",
	}, refspecs)
}

// TestComputeRefspecs_OldrevZeroes verifies the CREATE case (oldrev all-zeroes):
// the new rev is a positive rev, there is no negative rev, and the refspec has no
// force prefix (nothing to overwrite on a create).
func TestComputeRefspecs_OldrevZeroes(t *testing.T) {
	requireGit(t)
	ctx := context.Background()
	tmp := t.TempDir()
	shadowDir, _, newSHA := setupShadowWithCommits(t, tmp, false)

	bareNew := "barenew"
	exportPath := filepath.Join(tmp, "push-export-marks.txt")
	importPath := filepath.Join(tmp, "push-import-marks.txt")
	writeMarks(t, exportPath, map[string]string{"2": bareNew})
	writeMarks(t, importPath, map[string]string{"2": newSHA})

	tuples := []HookTuple{{Old: zeroTestOID, New: bareNew, Refname: "refs/heads/feature"}}
	pos, neg, refspecs, err := computeRefspecs(ctx, shadowDir, exportPath, importPath, tuples)
	require.NoError(t, err)
	assert.Equal(t, []string{bareNew}, pos, "create: new rev is a positive rev")
	assert.Nil(t, neg, "create: no negative rev")
	require.Len(t, refspecs, 1)
	assert.False(t, strings.HasPrefix(refspecs[0], "+"), "create: no force prefix")
	assert.Equal(t, newSHA+":refs/heads/feature", refspecs[0])
}

// TestResolveShadowOld_LeakOpacity is the CR-06 regression guard for the
// resolveShadowOld rev-parse failure path. When the anon old SHA is neither in
// the marks map nor resolvable in shadow.git, the function wraps the
// `git rev-parse` failure — and that wrapped error propagates into shipped
// operator logs. The full 40-char anonymized SHA must NOT appear there; only
// its 7-char shortOID form may.
func TestResolveShadowOld_LeakOpacity(t *testing.T) {
	requireGit(t)
	ctx := context.Background()
	tmp := t.TempDir()

	// An empty bare shadow.git: nothing resolves there.
	shadowDir := filepath.Join(tmp, "shadow.git")
	runGit(t, "", "init", "--bare", shadowDir)

	// A 40-char anonymized old SHA absent from the (empty) marks map. Note:
	// `git rev-parse <full-valid-hex>` echoes the input with exit 0 EVEN when the
	// object does not exist (git validates full SHAs syntactically without an
	// existence check), so to deterministically drive the rev-parse FAILURE path
	// we use a SHA-shaped value with non-hex leading chars — git rejects it
	// ("unknown revision"), which is the exact branch where the leak lived.
	bareOld := "zzzzbeefcafe1234567890abcdef0123456789ab"
	require.Len(t, bareOld, 40)

	_, err := resolveShadowOld(ctx, shadowDir, map[string]string{}, bareOld)
	require.Error(t, err, "an unresolvable old SHA must surface a rev-parse error")

	assert.NotContains(t, err.Error(), bareOld,
		"the full 40-char anon SHA must NOT leak into the error (CR-06)")
	assert.Contains(t, err.Error(), shortOID(bareOld),
		"the error must carry the 7-char opaque short form")
}

// TestComputeRefspecs_LeakOpacity is the CR-06 guard for the two
// "deanonymized SHA missing" wraps in computeRefspecs. When the new anon SHA
// has no mark mapping, the wrap must carry only the short form of t.New.
func TestComputeRefspecs_LeakOpacity(t *testing.T) {
	requireGit(t)
	ctx := context.Background()
	tmp := t.TempDir()
	shadowDir := filepath.Join(tmp, "shadow.git")
	runGit(t, "", "init", "--bare", shadowDir)

	// Empty marks files → markMap is empty → the new SHA misses → "deanonymized
	// SHA missing" error. Use a full 40-char anon new SHA.
	exportPath := filepath.Join(tmp, "push-export-marks.txt")
	importPath := filepath.Join(tmp, "push-import-marks.txt")
	writeMarks(t, exportPath, map[string]string{})
	writeMarks(t, importPath, map[string]string{})

	bareNew := "feedface00112233445566778899aabbccddeeff"
	require.Len(t, bareNew, 40)

	t.Run("create branch", func(t *testing.T) {
		tuples := []HookTuple{{Old: zeroTestOID, New: bareNew, Refname: "refs/heads/feature"}}
		_, _, _, err := computeRefspecs(ctx, shadowDir, exportPath, importPath, tuples)
		require.Error(t, err)
		assert.NotContains(t, err.Error(), bareNew,
			"the full anon new SHA must NOT leak (CR-06, CREATE branch)")
		assert.Contains(t, err.Error(), shortOID(bareNew))
	})

	t.Run("update branch", func(t *testing.T) {
		tuples := []HookTuple{{Old: "00aabbccddeeff00112233445566778899aabbcc", New: bareNew, Refname: "refs/heads/main"}}
		_, _, _, err := computeRefspecs(ctx, shadowDir, exportPath, importPath, tuples)
		require.Error(t, err)
		assert.NotContains(t, err.Error(), bareNew,
			"the full anon new SHA must NOT leak (CR-06, UPDATE branch)")
		assert.Contains(t, err.Error(), shortOID(bareNew))
	})
}

// TestPushUpstream_AtomicRefspecs verifies the happy path: pushUpstream runs
// `git push --atomic <upstream> <refspec>` from inside shadowDir and classifies
// the success as "accepted"; the upstream receives the commit.
func TestPushUpstream_AtomicRefspecs(t *testing.T) {
	requireGit(t)
	ctx := context.Background()
	tmp := t.TempDir()

	// Empty bare upstream to receive the push.
	upstreamDir := filepath.Join(tmp, "upstream.git")
	runGit(t, "", "init", "--bare", upstreamDir)

	// Shadow bare repo with one commit on refs/heads/main.
	shadowDir, _, _ := setupShadowWithCommits(t, tmp, false)
	runGit(t, shadowDir, "update-ref", "refs/heads/main", runGit(t, shadowDir, "rev-parse", "refs/heads/new"))

	verdict, err := pushUpstream(ctx, shadowDir, "file://"+upstreamDir,
		[]string{"refs/heads/main:refs/heads/main"}, upstreamAuth{})
	require.NoError(t, err)
	assert.Equal(t, "accepted", verdict.Category)

	// Upstream now has refs/heads/main.
	got := runGit(t, upstreamDir, "rev-parse", "refs/heads/main")
	want := runGit(t, shadowDir, "rev-parse", "refs/heads/main")
	assert.Equal(t, want, got, "upstream must hold the pushed commit")
}

// TestPushUpstream_NonFastForwardClassifies verifies the end-to-end wiring of
// stderr capture → ClassifyPushStderr: a non-fast-forward push (no + prefix)
// against a divergent upstream is classified "non-fast-forward" with err != nil.
func TestPushUpstream_NonFastForwardClassifies(t *testing.T) {
	requireGit(t)
	ctx := context.Background()
	tmp := t.TempDir()

	// Upstream with a commit on main.
	upstreamDir, _ := seedUpstream(t, tmp)

	// Shadow with a divergent (unrelated) commit on main.
	shadowDir, _, newSHA := setupShadowWithCommits(t, tmp, true)
	runGit(t, shadowDir, "update-ref", "refs/heads/main", newSHA)

	verdict, err := pushUpstream(ctx, shadowDir, "file://"+upstreamDir,
		[]string{"refs/heads/main:refs/heads/main"}, upstreamAuth{})
	require.Error(t, err, "non-fast-forward push must fail")
	assert.Equal(t, "non-fast-forward", verdict.Category)
}

// TestParsePushImportMarks verifies the bare→shadow SHA composition over the two
// marks files, comment/blank-line skipping, and the missing-file → empty-map
// contract.
func TestParsePushImportMarks(t *testing.T) {
	tmp := t.TempDir()

	t.Run("composes bare→shadow on shared mark IDs", func(t *testing.T) {
		exportPath := filepath.Join(tmp, "export.txt")
		importPath := filepath.Join(tmp, "import.txt")
		require.NoError(t, os.WriteFile(exportPath,
			[]byte(":1 bare1\n:2 bare2\n# comment\n\n:3 bare3\n"), 0644))
		require.NoError(t, os.WriteFile(importPath,
			[]byte(":1 shadow1\n:2 shadow2\n:3 shadow3\n"), 0644))

		got, err := parsePushImportMarks(exportPath, importPath)
		require.NoError(t, err)
		assert.Equal(t, map[string]string{
			"bare1": "shadow1",
			"bare2": "shadow2",
			"bare3": "shadow3",
		}, got)
	})

	t.Run("missing export file returns nil map without error", func(t *testing.T) {
		importPath := filepath.Join(tmp, "import2.txt")
		require.NoError(t, os.WriteFile(importPath, []byte(":1 shadow1\n"), 0644))
		got, err := parsePushImportMarks(filepath.Join(tmp, "does-not-exist.txt"), importPath)
		require.NoError(t, err)
		assert.Nil(t, got)
	})

	t.Run("missing import file returns nil map without error", func(t *testing.T) {
		exportPath := filepath.Join(tmp, "export3.txt")
		require.NoError(t, os.WriteFile(exportPath, []byte(":1 bare1\n"), 0644))
		got, err := parsePushImportMarks(exportPath, filepath.Join(tmp, "does-not-exist.txt"))
		require.NoError(t, err)
		assert.Nil(t, got)
	})

	t.Run("only marks present in BOTH files are emitted", func(t *testing.T) {
		exportPath := filepath.Join(tmp, "export4.txt")
		importPath := filepath.Join(tmp, "import4.txt")
		require.NoError(t, os.WriteFile(exportPath, []byte(":1 bare1\n:2 bare2\n"), 0644))
		require.NoError(t, os.WriteFile(importPath, []byte(":1 shadow1\n"), 0644)) // no mark 2
		got, err := parsePushImportMarks(exportPath, importPath)
		require.NoError(t, err)
		assert.Equal(t, map[string]string{"bare1": "shadow1"}, got)
	})
}

// TestRunGitWithEnv_LeakOpacity is the LO-02 guard for the runGitWithEnv error
// wrap. The error string is built from the git argv (%v) plus git's stderr, both
// of which carry full anon object SHAs on the rev-list merge-boundary path, and
// it propagates into shipped operator logs. A failing SHA-bearing command must
// NOT echo any full 40-hex SHA — only its 7-char shortOID form (the discipline
// CR-06 codified, applied to this sibling call site).
func TestRunGitWithEnv_LeakOpacity(t *testing.T) {
	requireGit(t)
	ctx := context.Background()
	tmp := t.TempDir()

	// An empty bare repo: rev-list over a syntactically-valid-but-absent full SHA
	// fails ("bad revision" / "unknown revision"), and the full SHA lands in the
	// argv the error renders.
	bareDir := filepath.Join(tmp, "bare.git")
	runGit(t, "", "init", "--bare", bareDir)

	full := "deadbeefdeadbeefdeadbeefdeadbeefdeadbeef"
	require.Len(t, full, 40)

	_, err := runGitWithEnv(ctx, bareDir, nil, "rev-list", "--parents", full, "--not", full)
	require.Error(t, err, "rev-list over an absent full SHA must fail")

	assert.NotContains(t, err.Error(), full,
		"the full 40-char anon SHA must NOT leak into the runGitWithEnv error (LO-02)")
	assert.Contains(t, err.Error(), shortOID(full),
		"the error must carry the 7-char opaque short form (reuses shortOID)")
}

// TestSanitizeOIDs verifies the LO-02 helper directly: full 40-hex and 64-hex
// object ids are reduced to their shortOID form; non-OID hex (short runs, paths,
// surrounding words) is left untouched. Ordering matters — a 64-hex SHA-256 id
// must be shortened as a whole, not as its 40-char prefix plus a 24-char tail.
func TestSanitizeOIDs(t *testing.T) {
	sha1 := "deadbeefdeadbeefdeadbeefdeadbeefdeadbeef" // 40
	sha256 := "a1b2c3d4e5f6071829304152637485960718293a4b5c6d7e8f90a1b2c3d4e5f6"
	require.Len(t, sha1, 40)
	require.Len(t, sha256, 64)

	t.Run("shortens a 40-hex SHA-1", func(t *testing.T) {
		out := sanitizeOIDs("rev-list --parents " + sha1 + " --not " + sha1)
		assert.NotContains(t, out, sha1)
		assert.Contains(t, out, shortOID(sha1))
	})

	t.Run("shortens a 64-hex SHA-256 as a whole", func(t *testing.T) {
		out := sanitizeOIDs("object " + sha256)
		assert.NotContains(t, out, sha256)
		assert.Contains(t, out, shortOID(sha256))
		// The 40-char prefix of the SHA-256 must NOT survive as a stray token —
		// the 64-hex alternative is matched first.
		assert.NotContains(t, out, sha256[:40])
	})

	t.Run("leaves short hex and surrounding text untouched", func(t *testing.T) {
		in := "fatal: ambiguous argument 'abc123' refs/heads/main"
		assert.Equal(t, in, sanitizeOIDs(in),
			"short hex runs and ref names are not object ids — must pass through")
	})
}

// TestShadowSource_NoShellExpansion is a source-level grep gate proving shadow.go
// never shells out and never uses exec.Command (only exec.CommandContext).
func TestShadowSource_NoShellExpansion(t *testing.T) {
	src := stripCommentLines(readSource(t, "shadow.go"))
	assert.NotContains(t, src, "exec.Command(", "shadow.go must use exec.CommandContext, never exec.Command")
	assert.NotContains(t, src, `"sh", "-c"`, "shadow.go must not shell out (T-02-05)")
	assert.NotContains(t, src, `"/bin/sh"`, "shadow.go must not shell out (T-02-05)")
}
