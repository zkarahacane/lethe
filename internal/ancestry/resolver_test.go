// Package ancestry — in-package tests for the marks-join AncestryResolver
// (CLAUDE.md: tests in the same package unless a black-box test is required;
// here we exercise the exported New + the RealParent contract, all of which
// are reachable from the package itself).
//
// The proof points map 1:1 to the F2/D-02..D-04 contract:
//   - successful join: export-marks.txt ∩ import-marks.txt on mark-id yields
//     the real upstream SHA for a known anon SHA (the data the push graft needs).
//   - unknown anon → found=false (the consumer in 06.1-05 REJECTs rather than
//     flattening — D-02 safety floor).
//   - missing marks (cache invalidation wiped them) → found=false cleanly, NOT
//     an error (so the reject path, not a 500, fires — Pitfall 2).
//   - malformed line skipped → the parser never panics and the valid pairs
//     still join (T-06.1-03-T: never trust a partial line).
package ancestry

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Plausible 40-char hex SHAs (the marks-file format is ":<mark> <40-hex>").
const (
	realSHA1 = "1111111111111111111111111111111111111111"
	anonSHA1 = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	realSHA2 = "2222222222222222222222222222222222222222"
	anonSHA2 = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
)

// writeMarks writes export-marks.txt and import-marks.txt into dir with the
// given contents, mirroring the on-disk shape git's fast-export/fast-import
// produce under the per-upstream MarksDir.
func writeMarks(t *testing.T, dir, exportContent, importContent string) {
	t.Helper()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "export-marks.txt"), []byte(exportContent), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "import-marks.txt"), []byte(importContent), 0o600))
}

// TestResolver_RealParent locks the four marks-join behaviors. The sub-tests
// each build a fresh t.TempDir() so they are independent.
func TestResolver_RealParent(t *testing.T) {
	ctx := context.Background()

	t.Run("join correctness — known anon resolves to real", func(t *testing.T) {
		dir := t.TempDir()
		// Two commits share mark-ids across the two files; one malformed line
		// in each file must be skipped without breaking the valid join.
		writeMarks(t,
			dir,
			// export-marks.txt: mark → REAL SHA
			":1 "+realSHA1+"\n"+
				"this-line-is-malformed-no-second-field\n"+
				":2 "+realSHA2+"\n",
			// import-marks.txt: mark → ANON SHA
			"# a comment line is skipped\n"+
				":1 "+anonSHA1+"\n"+
				":2 "+anonSHA2+"\n",
		)

		r, err := New(ctx, dir)
		require.NoError(t, err)
		t.Cleanup(func() { _ = r.Close() })

		got, found, err := r.RealParent(anonSHA1)
		require.NoError(t, err)
		assert.True(t, found, "known anon SHA must be found in the join")
		assert.Equal(t, realSHA1, got, "must return the joined real upstream SHA")

		// The second mark pair must also join (malformed line did not poison it).
		got2, found2, err := r.RealParent(anonSHA2)
		require.NoError(t, err)
		assert.True(t, found2, "second mark pair must still join after a skipped malformed line")
		assert.Equal(t, realSHA2, got2)
	})

	t.Run("unknown anon → found=false, no error", func(t *testing.T) {
		dir := t.TempDir()
		writeMarks(t, dir, ":1 "+realSHA1+"\n", ":1 "+anonSHA1+"\n")

		r, err := New(ctx, dir)
		require.NoError(t, err)
		t.Cleanup(func() { _ = r.Close() })

		got, found, err := r.RealParent("cccccccccccccccccccccccccccccccccccccccc")
		require.NoError(t, err, "an unknown anon SHA is not an error")
		assert.False(t, found, "unknown anon SHA must yield found=false (caller REJECTs — D-02)")
		assert.Empty(t, got)
	})

	t.Run("missing marks files → found=false, no error", func(t *testing.T) {
		// Empty temp dir: neither export-marks.txt nor import-marks.txt exists
		// (e.g. cache invalidation wiped them before the first clone).
		dir := t.TempDir()

		r, err := New(ctx, dir)
		require.NoError(t, err, "New is lazy — missing marks is not a construction error")
		t.Cleanup(func() { _ = r.Close() })

		got, found, err := r.RealParent(anonSHA1)
		require.NoError(t, err, "missing marks (os.IsNotExist) must be a clean found=false, not an error")
		assert.False(t, found, "missing marks must yield found=false so the push handler REJECTs (Pitfall 2)")
		assert.Empty(t, got)
	})

	t.Run("only one marks file present → found=false, no error", func(t *testing.T) {
		// export-marks.txt present, import-marks.txt absent — half a join is no
		// join; must still degrade to a clean found=false.
		dir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(dir, "export-marks.txt"), []byte(":1 "+realSHA1+"\n"), 0o600))

		r, err := New(ctx, dir)
		require.NoError(t, err)
		t.Cleanup(func() { _ = r.Close() })

		got, found, err := r.RealParent(anonSHA1)
		require.NoError(t, err)
		assert.False(t, found, "a missing second marks file must yield found=false cleanly")
		assert.Empty(t, got)
	})
}

// TestNew_EmptyMarksDir locks the fail-fast factory gate: an empty marksDir is
// a programming error and must return an "ancestry:"-prefixed error with no
// partially-constructed resolver (mirrors mapping.New's invalid-config gate).
func TestNew_EmptyMarksDir(t *testing.T) {
	r, err := New(context.Background(), "")
	require.Error(t, err, "empty marksDir must fail fast")
	assert.Nil(t, r, "no partially-constructed resolver on error")
	assert.Contains(t, err.Error(), "ancestry:", "error must carry the package prefix")
}

// TestResolver_RecordIsNoOp + Close confirm the marks-derived backend's no-op
// contract: the marks ARE the record, and Close holds no resources.
func TestResolver_RecordIsNoOp(t *testing.T) {
	r, err := New(context.Background(), t.TempDir())
	require.NoError(t, err)

	require.NoError(t, r.Record(anonSHA1, realSHA1), "Record is a no-op for the marks backend")
	require.NoError(t, r.Close(), "Close releases no resources")
	require.NoError(t, r.Close(), "Close is idempotent (no held resources to double-free)")
}
