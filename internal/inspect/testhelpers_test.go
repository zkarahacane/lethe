package inspect

import (
	"context"
	"flag"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// update is the -update flag that triggers golden-fixture rewrites.
// This establishes the repo's first golden-fixture convention (RESEARCH
// §"Golden-file testing — no existing convention").
//
// Usage: go test ./internal/inspect/ -update
// to regenerate all files under testdata/ from current output.
var update = flag.Bool("update", false, "rewrite golden fixtures")

// assertGolden compares got against the contents of testdata/<name>.
// When -update is set, it writes got to testdata/<name> first.
// The message on failure instructs the developer how to refresh the fixture.
func assertGolden(t *testing.T, got []byte, name string) {
	t.Helper()
	golden := filepath.Join("testdata", name)
	if *update {
		require.NoError(t, os.WriteFile(golden, got, 0o644), "writing golden fixture %s", name)
		t.Logf("golden: wrote %d bytes to %s", len(got), golden)
		return
	}
	want, err := os.ReadFile(golden)
	require.NoError(t, err, "reading golden fixture %s (run `go test ./internal/inspect/ -update` to create it)", name)
	assert.Equal(t, string(want), string(got),
		"golden mismatch: run `go test ./internal/inspect/ -update` to refresh %s", name)
}

// buildFixtureRepo creates a temporary git repository populated with the given
// files and returns the repository path. It uses exec.CommandContext to run
// git commands, mirroring the runner.go:121 idiom (explicit []string argv,
// never a shell string — T-02-05).
//
// The repository has a single commit on the default branch, making it suitable
// for HEAD-scan tests (go test ./internal/inspect/ -run ...).
//
// The returned path is inside t.TempDir() and is cleaned up automatically
// when the test ends.
func buildFixtureRepo(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()

	// Write all files into the temp directory.
	for name, content := range files {
		path := filepath.Join(dir, name)
		// Create parent directories if needed.
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatalf("buildFixtureRepo: mkdir %s: %v", filepath.Dir(path), err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatalf("buildFixtureRepo: write %s: %v", name, err)
		}
	}

	// Run git commands using exec.CommandContext (runner.go:121 idiom).
	// Always use explicit []string argv — never a shell string.
	ctx := context.Background()

	run := func(args ...string) {
		t.Helper()
		cmd := exec.CommandContext(ctx, "git", args...)
		cmd.Dir = dir
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("buildFixtureRepo: git %v: %v\noutput: %s", args, err, out)
		}
	}

	run("init")
	run("add", "-A")
	// Use deterministic identity so the fixture commit hash is stable across
	// machines (the hash itself is never tested, but consistent config avoids
	// CI surprises).
	run("-c", "user.email=t@t", "-c", "user.name=t", "commit", "-m", "fixture")

	return dir
}
