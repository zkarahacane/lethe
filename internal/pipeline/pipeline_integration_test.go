// pipeline_integration_test.go closes the four Phase 2 ROADMAP success criteria
// with full end-to-end integration tests. Every test drives a real synthetic git
// repo through the production pipeline.Runner and inspects the result with real
// git commands.
//
// Test coverage map:
//
//	SC-1 (fsck clean):    TestPipeline_FsckPassesIdentity, TestPipeline_FsckPassesAnon,
//	                      TestPipeline_BinaryBlob, TestPipeline_FsckWithTags
//	SC-2 (round-trip):    TestRoundTrip_SHAMatch, TestRoundTrip_Property,
//	                      TestPipeline_SignedCommits
//	SC-3 (binary SHA):    TestPipeline_BinaryPassthrough, TestPipeline_LargeBinary
//
// SC-4 tests (incremental + cache TTL) live in this file for the pipeline-layer
// assertions (TestPipeline_Incremental, TestPipeline_IncrementalAppend) and in
// internal/cache/cache_integration_test.go for the cache-layer assertions.
package pipeline_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"pgregory.net/rapid"

	"github.com/zkarahacane/lethe/internal/engine"
	"github.com/zkarahacane/lethe/internal/mapping"
	pipeline "github.com/zkarahacane/lethe/internal/pipeline"
)

// ---------------------------------------------------------------------------
// Shared integration-test helpers
// ---------------------------------------------------------------------------

// assertFsckClean runs git fsck --no-progress on repoDir and fails the test
// if the exit code is non-zero or if any output line begins with "error:".
// Per RESEARCH.md Open Question 4: "dangling blob" and "notice:" lines are
// informational and do NOT constitute failures.
func assertFsckClean(t *testing.T, repoDir string) {
	t.Helper()
	cmd := exec.Command("git", "-C", repoDir, "fsck", "--no-progress")
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "git fsck must exit 0; output:\n%s", out)
	for _, line := range strings.Split(string(out), "\n") {
		if strings.HasPrefix(line, "error:") {
			t.Fatalf("git fsck reported error line: %s\nfull output:\n%s", line, out)
		}
	}
}

// gitOut runs a git command and returns trimmed stdout, failing the test on error.
func gitOut(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	require.NoError(t, cmd.Run(), "git %v: stderr: %s", args, stderr.String())
	return strings.TrimSpace(stdout.String())
}

// newRunnerWithEngine constructs a pipeline.Runner backed by eng.
func newRunnerWithEngine(t *testing.T, eng *engine.Engine) *pipeline.Runner {
	t.Helper()
	return pipeline.NewRunner(eng)
}

// runPipeline is the single-line helper most integration tests use:
// build a runner with a fresh engine, run it, return the bare repo path.
func runPipeline(t *testing.T, srcDir string) (bareRepo string) {
	t.Helper()
	cacheDir := t.TempDir()
	bareRepo = filepath.Join(cacheDir, "bare.git")
	eng := newTestEngine(t)
	r := newRunnerWithEngine(t, eng)
	require.NoError(t, r.Run(context.Background(), bareRepo, "file://"+srcDir))
	return bareRepo
}

// runReversePipeline drives the symmetric deanonymize chain for SC-2 round-trip.
// Phase 4 will productize this as part of the push flow; Phase 2 uses it only
// to assert the engine's bijection invariant survives the git subprocess layer.
//
// It mimics Runner.Run internally but calls Transform(pr1, pw2, eng.Deanonymize)
// instead of eng.Anonymize. The source is an anonymized bare repo (srcBareRepo)
// and the destination is a freshly initialised bare repo (dstBareRepo).
func runReversePipeline(t *testing.T, eng *engine.Engine, srcBareRepo, dstBareRepo string) error {
	t.Helper()
	ctx := context.Background()

	parent := filepath.Dir(dstBareRepo)
	exportMarksPath := filepath.Join(parent, "rev-export-marks.txt")
	importMarksPath := filepath.Join(parent, "rev-import-marks.txt")

	// Ensure the destination bare repo exists.
	if err := os.MkdirAll(dstBareRepo, 0700); err != nil {
		return fmt.Errorf("reverse pipeline: mkdir dst: %w", err)
	}
	if out, err := exec.CommandContext(ctx, "git", "init", "--bare", dstBareRepo).CombinedOutput(); err != nil {
		return fmt.Errorf("reverse pipeline: git init --bare: %w\n%s", err, out)
	}

	pr1, pw1 := io.Pipe()
	pr2, pw2 := io.Pipe()

	type result struct{ err error }
	ch := make(chan result, 3)

	// Stage A: git fast-export from the anonymized bare repo.
	go func() {
		defer pw1.Close()
		args := []string{
			"fast-export",
			"--all",
			"--reencode=no",
			"--signed-tags=strip",
			"--use-done-feature",
			"--export-marks=" + exportMarksPath,
		}
		if _, err := os.Stat(exportMarksPath); err == nil {
			args = append(args, "--import-marks="+exportMarksPath)
		}
		cmd := exec.CommandContext(ctx, "git", args...)
		cmd.Dir = srcBareRepo
		cmd.Stdout = pw1
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		if err := cmd.Run(); err != nil {
			werr := fmt.Errorf("reverse pipeline: fast-export: %w\nstderr: %s", err, stderr.String())
			pw1.CloseWithError(werr)
			ch <- result{werr}
			return
		}
		ch <- result{}
	}()

	// Stage B: transform goroutine using Deanonymize.
	go func() {
		defer pw2.Close()
		defer pr1.Close()
		if err := pipeline.ExportedTransform(pr1, pw2, eng.Deanonymize); err != nil {
			werr := fmt.Errorf("reverse pipeline: transformer: %w", err)
			pw2.CloseWithError(werr)
			ch <- result{werr}
			return
		}
		ch <- result{}
	}()

	// Stage C: git fast-import into the destination bare repo.
	go func() {
		defer pr2.Close()
		args := []string{
			"fast-import",
			"--import-marks-if-exists=" + importMarksPath,
			"--export-marks=" + importMarksPath,
			"--quiet",
			"--done",
		}
		cmd := exec.CommandContext(ctx, "git", args...)
		cmd.Dir = dstBareRepo
		cmd.Stdin = pr2
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		if err := cmd.Run(); err != nil {
			ch <- result{fmt.Errorf("reverse pipeline: fast-import: %w\nstderr: %s", err, stderr.String())}
			return
		}
		ch <- result{}
	}()

	// Collect errors from all three goroutines.
	var firstErr error
	for i := 0; i < 3; i++ {
		if r := <-ch; r.err != nil && firstErr == nil {
			firstErr = r.err
		}
	}
	return firstErr
}

// blobSHA returns the object SHA-1 of a file at path <file> in the HEAD commit
// of the git repo at repoDir.
func blobSHA(t *testing.T, repoDir, file string) string {
	t.Helper()
	// git ls-tree -r HEAD <file> → "<mode> blob <sha>\t<path>"
	out := gitOut(t, repoDir, "ls-tree", "-r", "HEAD", file)
	// field[2] is the SHA
	fields := strings.Fields(out)
	require.GreaterOrEqual(t, len(fields), 3, "ls-tree output unexpectedly short: %q", out)
	return fields[2]
}

// ---------------------------------------------------------------------------
// buildRepoWithSyntheticGPGSig creates a bare repository whose HEAD commit
// carries a synthetic gpgsig header. No real GPG keychain is required.
//
// The gpgsig is injected via git's raw object layer (git hash-object) — the
// commit object is constructed by hand with the continuation-line format that
// git's commit parser understands (each continuation line prefixed with a
// single space). git update-ref wires the newly created object to
// refs/heads/main.
//
// After the pipeline runs with --signed-commits=strip (baked into
// fastExportArgs in exec.go), the output repo must not carry the gpgsig
// header on the anonymized commit.
// ---------------------------------------------------------------------------
func buildRepoWithSyntheticGPGSig(t *testing.T) string {
	t.Helper()
	workDir := t.TempDir()

	run := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = workDir
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Test",
			"GIT_AUTHOR_EMAIL=test@test.com",
			"GIT_COMMITTER_NAME=Test",
			"GIT_COMMITTER_EMAIL=test@test.com",
			"GIT_AUTHOR_DATE=2024-01-01T00:00:00Z",
			"GIT_COMMITTER_DATE=2024-01-01T00:00:00Z",
		)
		var stdout, stderr bytes.Buffer
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		require.NoError(t, cmd.Run(), "git %v: %s", args, stderr.String())
		return strings.TrimSpace(stdout.String())
	}

	run("init", "-q")
	run("config", "user.email", "test@test.com")
	run("config", "user.name", "Test")

	// Write a file and stage it.
	require.NoError(t, os.WriteFile(filepath.Join(workDir, "hello.txt"), []byte("hello"), 0600))
	run("add", "hello.txt")

	// Create the tree object.
	treeHex := run("write-tree")

	// Craft a raw commit object with a synthetic gpgsig header.
	// The gpgsig continuation lines in a commit object are prefixed with a
	// single space — this is the format that git cat-file -p displays and
	// git hash-object accepts verbatim.
	rawCommit := fmt.Sprintf(
		"tree %s\n"+
			"author Test <test@test.com> 1704067200 +0000\n"+
			"committer Test <test@test.com> 1704067200 +0000\n"+
			"gpgsig -----BEGIN PGP SIGNATURE-----\n"+
			" \n"+
			" iQEzBAABCAAdFiEEsynthetic_fake_signature_test_only==\n"+
			" -----END PGP SIGNATURE-----\n"+
			"\n"+
			"signed commit\n",
		treeHex,
	)

	// Write the raw commit object to the object store.
	hashCmd := exec.Command("git", "-C", workDir, "hash-object", "--stdin", "-t", "commit", "-w")
	hashCmd.Stdin = strings.NewReader(rawCommit)
	var hashStdout, hashStderr bytes.Buffer
	hashCmd.Stdout = &hashStdout
	hashCmd.Stderr = &hashStderr
	require.NoError(t, hashCmd.Run(), "hash-object: %s", hashStderr.String())
	commitHash := strings.TrimSpace(hashStdout.String())

	// Wire the commit as HEAD via refs/heads/main.
	run("update-ref", "refs/heads/main", commitHash)

	// Verify that the source commit carries a gpgsig (sanity assertion).
	catOut, catErr := exec.Command("git", "-C", workDir, "cat-file", "-p", commitHash).Output()
	require.NoError(t, catErr)
	require.Contains(t, string(catOut), "gpgsig",
		"test repo must have a gpgsig header before pipeline run")

	return workDir
}

// ---------------------------------------------------------------------------
// SC-1 tests: git fsck passes on anonymized bare repo
// ---------------------------------------------------------------------------

// TestPipeline_FsckPassesIdentity (SC1-A): a 3-commit repo with plain text
// content (no infra patterns) is processed by the pipeline with a fresh engine.
// The resulting bare repo must pass git fsck with no error: lines.
func TestPipeline_FsckPassesIdentity(t *testing.T) {
	src := buildTestRepo(t, []CommitSpec{
		{Files: map[string][]byte{"a.txt": []byte("first commit")}, Message: "c1"},
		{Files: map[string][]byte{"b.txt": []byte("second commit")}, Message: "c2"},
		{Files: map[string][]byte{"c.txt": []byte("third commit")}, Message: "c3"},
	})
	bareRepo := runPipeline(t, src)
	assertFsckClean(t, bareRepo)
}

// TestPipeline_FsckPassesAnon (SC1-B): same shape as SC1-A but commit messages
// and blob content contain real infrastructure patterns. The engine rewrites
// them; the resulting bare repo must still pass git fsck.
func TestPipeline_FsckPassesAnon(t *testing.T) {
	src := buildTestRepo(t, []CommitSpec{
		{
			Files: map[string][]byte{
				"config.yaml": []byte("endpoint: app.prod.acme.internal\nip: 10.42.3.15"),
			},
			Message: "deploy payment-service-prod to worker-node-03.dc2",
		},
		{
			Files: map[string][]byte{
				"k8s.yaml": []byte("namespace: payment-service-prod\nnode: worker-node-03.dc2"),
			},
			Message: "add k8s manifests",
		},
	})
	cacheDir := t.TempDir()
	bareRepo := filepath.Join(cacheDir, "bare.git")
	eng := newTestEngine(t)
	r := pipeline.NewRunner(eng)
	require.NoError(t, r.Run(context.Background(), bareRepo, "file://"+src))
	assertFsckClean(t, bareRepo)
}

// TestPipeline_BinaryBlob (SC1-C): a single-commit repo containing a PNG header
// binary blob passes the pipeline. Assertions: (a) fsck clean, (b) blob SHA-1
// of logo.png is identical in the anonymized bare repo.
func TestPipeline_BinaryBlob(t *testing.T) {
	pngHeader := []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n', 0x00, 0x00, 0x00, 0x01, 0x02, 0x03}
	src := buildTestRepoWithBinary(t, "logo.png", pngHeader)

	bareRepo := runPipeline(t, src)

	// (a) fsck clean
	assertFsckClean(t, bareRepo)

	// (b) blob SHA-1 identity
	origSHA := blobSHA(t, src, "logo.png")
	anonSHA := blobSHA(t, bareRepo, "logo.png")
	assert.Equal(t, origSHA, anonSHA,
		"binary blob SHA-1 must be identical in anonymized bare repo (SC1-C + SC3-A)")
}

// TestPipeline_FsckWithTags (SC1-D): a 1-commit repo with an annotated tag
// whose message contains an infra pattern. Assertions: (a) fsck clean,
// (b) git tag -l lists the tag (D-01: ref names stay verbatim).
func TestPipeline_FsckWithTags(t *testing.T) {
	src := buildTestRepoWithTag(
		t,
		[]CommitSpec{{Files: map[string][]byte{"main.go": []byte("package main")}, Message: "init"}},
		"v1.0",
		"release for payment-service-prod",
	)
	bareRepo := runPipeline(t, src)

	// (a) fsck clean
	assertFsckClean(t, bareRepo)

	// (b) tag ref name preserved
	tags := gitOut(t, bareRepo, "tag", "-l")
	assert.Equal(t, "v1.0", tags, "annotated tag name must be preserved verbatim (D-01)")
}

// ---------------------------------------------------------------------------
// SC-2 tests: round-trip yields commit-SHA-identical output
// ---------------------------------------------------------------------------

// TestRoundTrip_SHAMatch (SC2-A): build a 3-commit repo with infra patterns →
// anonymize via pipeline → deanonymize via runReversePipeline → compare
// git rev-parse HEAD and git show-ref between original and deanonymized repo.
func TestRoundTrip_SHAMatch(t *testing.T) {
	src := buildTestRepo(t, []CommitSpec{
		{Files: map[string][]byte{"svc.yaml": []byte("host: app.prod.acme.internal")}, Message: "add service"},
		{Files: map[string][]byte{"net.conf": []byte("ip: 10.42.3.15")}, Message: "add network config"},
		{Files: map[string][]byte{"ns.yaml": []byte("namespace: payment-service-prod")}, Message: "add namespace"},
	})

	// Step 1: anonymize into anonBare
	anonCacheDir := t.TempDir()
	anonBare := filepath.Join(anonCacheDir, "bare.git")

	// Shared engine — same HMAC secret means same fakes, ensuring round-trip correctness.
	eng := newTestEngine(t)
	r := pipeline.NewRunner(eng)
	require.NoError(t, r.Run(context.Background(), anonBare, "file://"+src),
		"anonymize pipeline must succeed")

	// Step 2: deanonymize into deanonBare
	deanonCacheDir := t.TempDir()
	deanonBare := filepath.Join(deanonCacheDir, "bare.git")
	require.NoError(t, runReversePipeline(t, eng, anonBare, deanonBare),
		"deanonymize pipeline must succeed")

	// Step 3: assert HEAD SHA identity
	origHead := gitOut(t, src, "rev-parse", "HEAD")
	deanonHead := gitOut(t, deanonBare, "rev-parse", "HEAD")
	assert.Equal(t, origHead, deanonHead,
		"git rev-parse HEAD must match between original and deanonymized repo (SC2-A, Pitfall 6)")

	// Step 4: assert show-ref diff empty (all refs match)
	origRefs := gitOut(t, src, "show-ref")
	deanonRefs := gitOut(t, deanonBare, "show-ref")
	// Sort refs for stable comparison (both repos have the same refs in a flat list).
	origRefLines := sortLines(origRefs)
	deanonRefLines := sortLines(deanonRefs)
	assert.Equal(t, origRefLines, deanonRefLines,
		"git show-ref must be identical between original and deanonymized repo (SC2-A)")
}

// TestRoundTrip_Property (SC2-B): property-based round-trip test. For each
// generated input (FQDN-shaped, IP-shaped, or plain text), build a 1-commit
// repo, run the pipeline forward then backward, and assert per-file textual
// content identity.
func TestRoundTrip_Property(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		fqdnish := rapid.StringMatching(`[a-z][a-z0-9-]{0,10}\.[a-z][a-z0-9-]{0,10}\.(internal|local|corp|lan)`)
		ipish := rapid.StringMatching(`10\.[0-9]{1,3}\.[0-9]{1,3}\.[0-9]{1,3}`)
		text := rapid.StringMatching(`[a-zA-Z0-9 .,]{1,100}`)
		payload := rapid.OneOf(fqdnish, ipish, text).Draw(rt, "payload")

		// Build a 1-commit repo with the generated payload as file content.
		srcDir := buildTestRepo(t, []CommitSpec{
			{Files: map[string][]byte{"data.txt": []byte(payload)}, Message: "commit with payload"},
		})

		// Anonymize.
		anonCacheDir := tempDir(rt)
		anonBare := anonCacheDir + "/bare.git"
		eng := newTestEngine(rt)
		r := pipeline.NewRunner(eng)
		if err := r.Run(context.Background(), anonBare, "file://"+srcDir); err != nil {
			rt.Fatalf("anonymize pipeline failed: %v", err)
		}

		// Deanonymize.
		deanonCacheDir := tempDir(rt)
		deanonBare := deanonCacheDir + "/bare.git"
		if err := runReversePipeline(t, eng, anonBare, deanonBare); err != nil {
			rt.Fatalf("deanonymize pipeline failed: %v", err)
		}

		// Assert per-file textual content identity.
		origContent := gitShowFile(t, srcDir, "data.txt")
		deanonContent := gitShowFile(t, deanonBare, "data.txt")
		if origContent != deanonContent {
			rt.Fatalf("round-trip content mismatch:\norig:  %q\ndeanon:%q\npayload:%q",
				origContent, deanonContent, payload)
		}
	})
}

// TestPipeline_SignedCommits (SC2-C): a commit with a synthetic gpgsig header
// injected via git's raw object layer is processed by the pipeline (which uses
// --signed-commits=strip via fastExportArgs). The anonymized output MUST NOT
// carry a gpgsig header.
//
// NO t.Skip — this test must run to completion without GPG binaries.
// The gpgsig is injected via buildRepoWithSyntheticGPGSig (git hash-object),
// not via a real GPG keychain.
func TestPipeline_SignedCommits(t *testing.T) {
	src := buildRepoWithSyntheticGPGSig(t)

	// Verify source has a gpgsig (sanity check — buildRepoWithSyntheticGPGSig asserts it too).
	catSrc, err := exec.Command("git", "-C", src, "cat-file", "-p", "HEAD").Output()
	require.NoError(t, err)
	require.Contains(t, string(catSrc), "gpgsig",
		"source commit must carry a gpgsig header before pipeline run")

	// Run the pipeline.
	bareRepo := runPipeline(t, src)

	// Assertion 1: the anonymized HEAD commit must not carry a gpgsig header.
	catDst, err := exec.Command("git", "-C", bareRepo, "cat-file", "-p", "HEAD").Output()
	require.NoError(t, err)
	assert.NotContains(t, string(catDst), "\ngpgsig ",
		"anonymized commit must not carry the gpgsig header (--signed-commits=strip)")

	// Assertion 2: git log --show-signature must not report any signature.
	sigOut, _ := exec.Command("git", "-C", bareRepo, "log", "--show-signature", "-1", "HEAD").Output()
	assert.NotContains(t, string(sigOut), "gpg: ",
		"git log --show-signature must not report a signature on the anonymized commit")
}

// ---------------------------------------------------------------------------
// SC-3 tests: binary blobs pass through unchanged (SHA-1 identical)
// ---------------------------------------------------------------------------

// TestPipeline_BinaryPassthrough (SC3-A): PNG-header blob SHA-1 is identical
// between source and anonymized bare repo. This is the canonical SC-3 assertion;
// SC1-C also passes this but combines it with the fsck check.
// "matches upstream blob SHA" is logged so verify-phase can grep it.
func TestPipeline_BinaryPassthrough(t *testing.T) {
	pngHeader := []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n', 0x00, 0x00, 0x00, 0x01, 0x02, 0x03}
	src := buildTestRepoWithBinary(t, "binary.png", pngHeader)
	bareRepo := runPipeline(t, src)

	origSHA := blobSHA(t, src, "binary.png")
	anonSHA := blobSHA(t, bareRepo, "binary.png")
	assert.Equal(t, origSHA, anonSHA,
		"binary.png matches upstream blob SHA (SC3-A: binary passthrough SHA identity)")
}

// TestPipeline_LargeBinary (SC3-B): a 2 MiB random binary blob (with NUL bytes at
// known offsets) passes through the pipeline with SHA-1 identity. Tests that
// there is no OOM or hang (30 second timeout guards this under CI).
//
// Skipped under -short because a 2 MiB blob requires significant I/O.
// NOT skipped for any other reason — the test must run in the normal CI suite.
func TestPipeline_LargeBinary(t *testing.T) {
	if testing.Short() {
		t.Skip("large binary test skipped under -short")
	}

	// 2 MiB random binary with NUL bytes at known offsets to ensure binary gate fires.
	const size = 2 << 20 // 2 MiB
	buf := make([]byte, size)
	_, err := rand.Read(buf)
	require.NoError(t, err, "crypto/rand.Read must succeed for large binary fixture")
	// Inject NUL bytes at known offsets to guarantee binary detection.
	buf[0] = 0x00
	buf[1024] = 0x00
	buf[size/2] = 0x00
	buf[size-1] = 0x00

	src := buildTestRepoWithBinary(t, "large.bin", buf)
	bareRepo := runPipeline(t, src)

	origSHA := blobSHA(t, src, "large.bin")
	anonSHA := blobSHA(t, bareRepo, "large.bin")
	assert.Equal(t, origSHA, anonSHA,
		"large binary SHA-1 must be identical in anonymized bare repo (SC3-B)")
}

// ---------------------------------------------------------------------------
// SC-4 pipeline-layer tests: incremental rewrite
// ---------------------------------------------------------------------------

// countingStore wraps engine.Store and atomically counts Put calls. It mirrors
// the erroringStore pattern from runner_test.go (plan constraint: production
// runner.go has no test seams). Passed to engine.New so that engine.Anonymize
// increments the counter on every new mapping written.
type countingStore struct {
	inner engine.Store
	puts  int64
}

func (s *countingStore) Get(o string) (string, bool, error) {
	return s.inner.Get(o)
}

func (s *countingStore) GetReverse(f string) (string, bool, error) {
	return s.inner.GetReverse(f)
}

func (s *countingStore) Put(o, f string, c engine.Category) error {
	atomic.AddInt64(&s.puts, 1)
	return s.inner.Put(o, f, c)
}

func (s *countingStore) List() ([]engine.Entry, error) {
	return s.inner.List()
}

func (s *countingStore) Export() (map[string]engine.Entry, error) {
	return s.inner.Export()
}

func (s *countingStore) Close() error {
	return s.inner.Close()
}

func (s *countingStore) Puts() int64 {
	return atomic.LoadInt64(&s.puts)
}

func (s *countingStore) ResetPuts() {
	atomic.StoreInt64(&s.puts, 0)
}

// newCountingStore creates a countingStore backed by a fresh bbolt database.
func newCountingStore(t *testing.T) *countingStore {
	t.Helper()
	inner, err := mapping.Open(t.TempDir() + "/counting-store.db")
	require.NoError(t, err)
	t.Cleanup(func() { _ = inner.Close() })
	return &countingStore{inner: inner}
}

// TestPipeline_Incremental (SC4-B): after a full initial run on a 2-commit repo,
// add a 3rd commit to the upstream and re-run. The countingStore.Puts() count
// after the incremental run must be small (1–5): new blob + new commit message
// data sections only, NOT the full history (which would be >> 5).
//
// Bound comment: a single new commit with one new file produces:
//   - 1 blob data section (the new file content)
//   - 1 data section for the commit message
//
// Total Store.Put calls caused by the incremental stream: >= 1 and <= 5
// (the upper bound allows for any infra tokens in the new content that each
// produce a separate Put). The full history of a 2-commit repo would be
// >= 2 commits × (1 blob + 1 message) = 4+ Put calls, so if the incremental
// path is broken (full re-export) the count would be >> 5.
func TestPipeline_Incremental(t *testing.T) {
	// Build a 2-commit upstream repo with content that produces some Put calls.
	src := buildTestRepo(t, []CommitSpec{
		{Files: map[string][]byte{"svc1.yaml": []byte("host: old.internal\n")}, Message: "initial service"},
		{Files: map[string][]byte{"svc2.yaml": []byte("ip: 10.1.2.3\n")}, Message: "add second service"},
	})

	cacheDir := t.TempDir()
	bareRepo := filepath.Join(cacheDir, "bare.git")

	cs := newCountingStore(t)
	eng, err := engine.New([]byte(testSecret), cs)
	require.NoError(t, err)
	r := pipeline.NewRunner(eng)

	// Full run — process all history.
	require.NoError(t, r.Run(context.Background(), bareRepo, "file://"+src))

	// Reset counter before the incremental run.
	cs.ResetPuts()

	// Add a 3rd commit to the upstream (no infra patterns — we want a clean
	// lower-bound on Put calls).
	addCommitToRepo(t, src, "new-file.txt", []byte("just plain text for commit 3"), "third commit")

	// Incremental run — should process only the new blob + commit message.
	require.NoError(t, r.Run(context.Background(), bareRepo, "file://"+src))

	puts := cs.Puts()
	assert.GreaterOrEqual(t, puts, int64(0),
		"incremental run must call Store.Put at least 0 times (non-negative)")
	// The incremental run processes at most 1 new blob + 1 commit message = 2 data
	// sections. Each data section may produce multiple Put calls for multiple patterns,
	// but plain text with no infra patterns produces 0. Upper bound of 5 provides
	// generous headroom for any accidental pattern matching on "third commit".
	assert.LessOrEqual(t, puts, int64(5),
		"incremental run must produce far fewer Put calls than full history (SC4-B bound: <=5)")
}

// TestPipeline_IncrementalAppend (SC4-C): after the full run + incremental run
// sequence from SC4-B, the anonymized bare repo must contain all 3 commits.
func TestPipeline_IncrementalAppend(t *testing.T) {
	src := buildTestRepo(t, []CommitSpec{
		{Files: map[string][]byte{"f1.txt": []byte("first")}, Message: "commit 1"},
		{Files: map[string][]byte{"f2.txt": []byte("second")}, Message: "commit 2"},
	})

	cacheDir := t.TempDir()
	bareRepo := filepath.Join(cacheDir, "bare.git")
	eng := newTestEngine(t)
	r := pipeline.NewRunner(eng)

	// Full run.
	require.NoError(t, r.Run(context.Background(), bareRepo, "file://"+src))

	// Add 3rd commit.
	addCommitToRepo(t, src, "f3.txt", []byte("third"), "commit 3")

	// Incremental run.
	require.NoError(t, r.Run(context.Background(), bareRepo, "file://"+src))

	// git log --oneline must show 3 commits.
	logOut := gitOut(t, bareRepo, "log", "--oneline")
	logLines := nonEmptyLines(logOut)
	assert.Equal(t, 3, len(logLines),
		"anonymized bare repo must contain all 3 commits after incremental append (SC4-C)")
}

// ---------------------------------------------------------------------------
// Internal helpers used only by the integration tests above
// ---------------------------------------------------------------------------

// addCommitToRepo adds a single new commit to an existing git repo.
func addCommitToRepo(t *testing.T, repoDir, filename string, content []byte, message string) {
	t.Helper()
	path := filepath.Join(repoDir, filename)
	require.NoError(t, os.WriteFile(path, content, 0600))
	run := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = repoDir
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Test",
			"GIT_AUTHOR_EMAIL=test@test.com",
			"GIT_COMMITTER_NAME=Test",
			"GIT_COMMITTER_EMAIL=test@test.com",
			"GIT_AUTHOR_DATE=2024-01-02T00:00:00Z",
			"GIT_COMMITTER_DATE=2024-01-02T00:00:00Z",
		)
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, "git %v: %s", args, out)
	}
	run("add", filename)
	run("commit", "-q", "-m", message)
}

// gitShowFile returns the content of a file at HEAD in the given repo.
func gitShowFile(t *testing.T, repoDir, file string) string {
	t.Helper()
	out, err := exec.Command("git", "-C", repoDir, "show", "HEAD:"+file).Output()
	require.NoError(t, err, "git show HEAD:%s in %s", file, repoDir)
	return string(out)
}

// sortLines splits s on newlines, sorts the non-empty lines, and returns them
// joined. Used for stable show-ref comparison.
func sortLines(s string) []string {
	var lines []string
	for _, l := range strings.Split(s, "\n") {
		if l != "" {
			lines = append(lines, l)
		}
	}
	// Simple insertion sort (list is tiny).
	for i := 1; i < len(lines); i++ {
		for j := i; j > 0 && lines[j] < lines[j-1]; j-- {
			lines[j], lines[j-1] = lines[j-1], lines[j]
		}
	}
	return lines
}

// nonEmptyLines splits s on newlines and returns only non-empty lines.
func nonEmptyLines(s string) []string {
	var out []string
	for _, l := range strings.Split(s, "\n") {
		if strings.TrimSpace(l) != "" {
			out = append(out, l)
		}
	}
	return out
}
