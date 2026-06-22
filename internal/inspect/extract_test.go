package inspect

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zkarahacane/lethe/internal/engine"
	"github.com/zkarahacane/lethe/internal/mapping"
)

// newTestEngine creates an engine backed by a fresh temporary bbolt store for
// use in inspect package tests. Engine.Detect is read-only so we just need a
// valid (non-nil) Engine; no Store mutations occur.
func newTestEngine(t *testing.T) *engine.Engine {
	t.Helper()
	dir := t.TempDir()
	store, err := mapping.Open(filepath.Join(dir, "inspect-test.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	eng, err := engine.New([]byte("inspect-test-secret"), store)
	require.NoError(t, err)
	return eng
}

// TestExtract_TextFiles verifies that extractOccurrences returns occurrences
// from HEAD-tracked text files, tagged with their source file path.
func TestExtract_TextFiles(t *testing.T) {
	eng := newTestEngine(t)
	repo := buildFixtureRepo(t, map[string]string{
		"a.yaml": "endpoint: app.prod.company.internal\nip: 10.42.3.15\n",
		"b.yaml": "namespace: payment-service-prod\nhost: worker-node-03.dc2\n",
	})

	occs, err := extractOccurrences(context.Background(), repo, eng, nil)
	require.NoError(t, err, "extractOccurrences must not error on a valid repo")
	assert.NotEmpty(t, occs, "expected at least one occurrence from infra-identifier files")

	// Each occurrence must carry a non-empty file path.
	for _, o := range occs {
		assert.NotEmpty(t, o.File, "each occurrence must have a file path set")
	}

	// Verify we get occurrences from both files (file paths are set).
	var files []string
	for _, o := range occs {
		files = append(files, o.File)
	}
	assert.True(t, containsAny(files, "a.yaml"), "expected occurrence from a.yaml")
	assert.True(t, containsAny(files, "b.yaml"), "expected occurrence from b.yaml")
}

// TestExtract_BinarySkip verifies that a binary file (one containing a NUL
// byte) contributes zero occurrences and does NOT abort the walk.
func TestExtract_BinarySkip(t *testing.T) {
	eng := newTestEngine(t)
	repo := buildFixtureRepo(t, map[string]string{
		"text.yaml":  "endpoint: app.prod.company.internal\n",
		"binary.bin": "data\x00with\x00nul",
	})

	occs, err := extractOccurrences(context.Background(), repo, eng, nil)
	require.NoError(t, err, "binary file must not abort the walk")

	// The binary file must contribute zero occurrences.
	for _, o := range occs {
		assert.NotContains(t, o.File, "binary.bin",
			"binary file must contribute zero occurrences")
	}
	// But the text file must contribute at least one.
	assert.NotEmpty(t, occs, "text file occurrences must still be returned")
}

// TestExtract_NonRepoError verifies that pointing extractOccurrences at a
// directory that is not a git work tree returns a clear error.
func TestExtract_NonRepoError(t *testing.T) {
	eng := newTestEngine(t)
	notARepo := t.TempDir() // plain directory, no git init

	_, err := extractOccurrences(context.Background(), notARepo, eng, nil)
	require.Error(t, err, "non-git directory must produce an error")
	assert.True(t,
		strings.Contains(err.Error(), "not a git work tree") ||
			strings.Contains(err.Error(), "is not a git"),
		"error message must mention 'not a git work tree' or 'is not a git'; got: %v", err)
}

// TestExtract_SameValueTwoFiles verifies that the same value appearing in two
// files produces two distinct occurrences with different file paths. This is
// what enables aggregate to compute file-spread correctly.
func TestExtract_SameValueTwoFiles(t *testing.T) {
	eng := newTestEngine(t)
	// Same FQDN appears in both files.
	repo := buildFixtureRepo(t, map[string]string{
		"alpha.yaml": "endpoint: app.prod.company.internal\n",
		"beta.yaml":  "target: app.prod.company.internal\n",
	})

	occs, err := extractOccurrences(context.Background(), repo, eng, nil)
	require.NoError(t, err)

	// Count distinct files for the value "app.prod.company.internal".
	fileSet := map[string]struct{}{}
	for _, o := range occs {
		if o.Value == "app.prod.company.internal" {
			fileSet[o.File] = struct{}{}
		}
	}
	assert.GreaterOrEqual(t, len(fileSet), 2,
		"same value in two files must yield two occurrences with distinct file paths")
}

// containsAny returns true if any element of strs contains the substring sub.
func containsAny(strs []string, sub string) bool {
	for _, s := range strs {
		if strings.Contains(s, sub) {
			return true
		}
	}
	return false
}
