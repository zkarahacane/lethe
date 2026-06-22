// testhelper_test.go provides fixtures shared by all pipeline_test files.
// Helpers are package-scoped (NOT exported) and only compiled in the test
// build (Go _test.go convention). buildTestRepo creates a real git repo on
// disk with deterministic author/committer env so commit SHAs are
// reproducible within a single test run.
package pipeline_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// helperTB captures the intersection of *testing.T and *rapid.T that the
// test helpers in this package consume. Mirrors the helperTB shape from
// internal/engine/engine_test.go (the analog for this package) so rapid.T
// can drive per-iteration fixtures inside rapid.Check closures if needed.
//
// Note: *testing.T satisfies this interface; rapid.T does not expose TempDir,
// so tempDir(tb) falls back to os.MkdirTemp for portability across both.
type helperTB interface {
	Cleanup(func())
	Errorf(format string, args ...any)
	FailNow()
	Fatalf(format string, args ...any)
}

// tempDir creates a fresh temporary directory and registers its removal via
// tb.Cleanup. *testing.T.TempDir does this natively; helperTB does not
// expose TempDir (to remain compatible with rapid.T), so this shim is the
// portable equivalent across both types.
func tempDir(tb helperTB) string {
	dir, err := os.MkdirTemp("", "lethe-pipeline-test-*")
	if err != nil {
		tb.Fatalf("create temp dir: %v", err)
	}
	tb.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

// CommitSpec describes a single git commit to be created by buildTestRepo.
// Files maps relative paths (relative to the repo root) to byte content.
// Message is the commit message; it defaults to "commit" when empty.
type CommitSpec struct {
	Files   map[string][]byte
	Message string
}

// buildTestRepo creates a git repo in a fresh temporary directory and
// populates it with the given commits in order. Each CommitSpec produces
// exactly one commit.
//
// Deterministic env vars are injected into every git subprocess so that
// commit SHAs are reproducible within a single test run — essential for
// the round-trip assertions in 02-07 integration tests.
//
// Returns the repo directory path.
func buildTestRepo(t *testing.T, commits []CommitSpec) string {
	t.Helper()
	dir := t.TempDir()

	run := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Test",
			"GIT_AUTHOR_EMAIL=test@test.com",
			"GIT_COMMITTER_NAME=Test",
			"GIT_COMMITTER_EMAIL=test@test.com",
			"GIT_AUTHOR_DATE=2024-01-01T00:00:00Z",
			"GIT_COMMITTER_DATE=2024-01-01T00:00:00Z",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}

	run("init", "-q")
	run("config", "user.email", "test@test.com")
	run("config", "user.name", "Test")

	for _, c := range commits {
		msg := c.Message
		if msg == "" {
			msg = "commit"
		}
		for name, content := range c.Files {
			path := filepath.Join(dir, name)
			if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
				t.Fatalf("mkdir %s: %v", filepath.Dir(path), err)
			}
			if err := os.WriteFile(path, content, 0600); err != nil {
				t.Fatalf("write file %s: %v", path, err)
			}
			run("add", name)
		}
		run("commit", "-q", "-m", msg)
	}

	return dir
}

// buildTestRepoWithBinary creates a single-commit repo containing a binary
// blob. Used by SC1-C and SC3-A tests to verify that NUL-containing payloads
// (e.g., PNG headers) survive the pipeline byte-for-byte.
func buildTestRepoWithBinary(t *testing.T, blobName string, payload []byte) string {
	t.Helper()
	return buildTestRepo(t, []CommitSpec{
		{Files: map[string][]byte{blobName: payload}, Message: "add binary"},
	})
}

// buildTestRepoWithTag creates a repo from the given commits and then adds an
// annotated tag at HEAD. Used by SC1-D to verify that annotated tags pass
// git fsck cleanly after the pipeline rewrites the history.
func buildTestRepoWithTag(t *testing.T, commits []CommitSpec, tagName, tagMessage string) string {
	t.Helper()
	repoDir := buildTestRepo(t, commits)

	run := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = repoDir
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Test",
			"GIT_AUTHOR_EMAIL=test@test.com",
			"GIT_COMMITTER_NAME=Test",
			"GIT_COMMITTER_EMAIL=test@test.com",
			"GIT_AUTHOR_DATE=2024-01-01T00:00:00Z",
			"GIT_COMMITTER_DATE=2024-01-01T00:00:00Z",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}

	run("tag", "-a", tagName, "-m", tagMessage)
	return repoDir
}

// ---------------------------------------------------------------------------
// Smoke test — exercises all three repo-builder helpers at execution time.
// ---------------------------------------------------------------------------

// TestBuildTestRepo_Smoke verifies that buildTestRepo, buildTestRepoWithBinary,
// and buildTestRepoWithTag produce valid git repositories.
func TestBuildTestRepo_Smoke(t *testing.T) {
	t.Helper()

	// 1. Basic single-commit repo.
	dir := buildTestRepo(t, []CommitSpec{
		{Files: map[string][]byte{"hello.txt": []byte("world")}, Message: "first"},
	})

	// Query HEAD — must be a 40-char lowercase hex SHA-1.
	cmd := exec.Command("git", "-C", dir, "rev-parse", "HEAD")
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("git rev-parse HEAD: %v", err)
	}
	sha := strings.TrimSpace(string(out))
	matched, _ := regexp.MatchString(`^[0-9a-f]{40}$`, sha)
	if !matched {
		t.Errorf("expected 40-char lowercase hex SHA, got %q", sha)
	}

	// 2. Binary blob repo — directory and blob file must exist.
	binaryDir := buildTestRepoWithBinary(t, "logo.png", []byte{0x89, 'P', 'N', 'G', 0x00, 0x00})
	if _, err := os.Stat(binaryDir); err != nil {
		t.Errorf("binary repo directory missing: %v", err)
	}
	if _, err := os.Stat(filepath.Join(binaryDir, "logo.png")); err != nil {
		t.Errorf("logo.png missing in binary repo: %v", err)
	}

	// 3. Tagged repo — git tag -l must list the tag.
	tagDir := buildTestRepoWithTag(
		t,
		[]CommitSpec{{Files: map[string][]byte{"main.go": []byte("package main")}, Message: "init"}},
		"v1.0",
		"release",
	)
	tagCmd := exec.Command("git", "-C", tagDir, "tag", "-l")
	tagOut, err := tagCmd.Output()
	if err != nil {
		t.Fatalf("git tag -l: %v", err)
	}
	tags := strings.TrimSpace(string(tagOut))
	if tags != "v1.0" {
		t.Errorf("expected tag list %q, got %q", "v1.0", tags)
	}
}
