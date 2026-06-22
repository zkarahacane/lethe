// Package pipeline_test contains unit and property tests for the pipeline
// package. It covers the stream parser (Transform) and the subprocess argument
// builders (fastExportArgs, fastImportArgs, gitFetchArgs, GitCloneMirrorArgs,
// initBareRepo, RunGitCommand).
package pipeline_test

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"pgregory.net/rapid"

	"github.com/zkarahacane/lethe/internal/pipeline"
)

// ---------------------------------------------------------------------------
// Stream parser tests (Task 1)
// ---------------------------------------------------------------------------

func identityFn(b []byte) ([]byte, error) { return b, nil }

// buildStream builds a fast-export-shaped stream from alternating header-lines
// and data sections. The caller can insert arbitrary non-data framing lines
// before each data section.
func buildStream(sections []struct {
	prefix  string // non-data header line(s) before the data block (may be empty)
	payload []byte
}) string {
	var b bytes.Buffer
	for _, s := range sections {
		if s.prefix != "" {
			b.WriteString(s.prefix)
			if !strings.HasSuffix(s.prefix, "\n") {
				b.WriteByte('\n')
			}
		}
		fmt.Fprintf(&b, "data %d\n", len(s.payload))
		b.Write(s.payload)
		b.WriteByte('\n')
	}
	return b.String()
}

// TestTransform_Identity verifies that identityFn produces byte-identical
// output for a stream with two text data sections.
func TestTransform_Identity(t *testing.T) {
	input := buildStream([]struct {
		prefix  string
		payload []byte
	}{
		{"blob\nmark :1\n", []byte("hello world")},
		{"blob\nmark :2\n", []byte("second payload")},
	})
	var out bytes.Buffer
	err := pipeline.Transform(strings.NewReader(input), &out, identityFn)
	require.NoError(t, err)
	assert.Equal(t, input, out.String())
}

// TestTransform_Identity_Empty verifies that an empty stream returns nil
// error and empty output.
func TestTransform_Identity_Empty(t *testing.T) {
	var out bytes.Buffer
	err := pipeline.Transform(strings.NewReader(""), &out, identityFn)
	require.NoError(t, err)
	assert.Equal(t, "", out.String())
}

// TestTransform_Identity_Binary verifies that data sections containing NUL
// bytes survive round-trip with identityFn (binary-safe length-prefix framing,
// not line-based parsing).
func TestTransform_Identity_Binary(t *testing.T) {
	pngHeader := []byte("\x89PNG\r\n\x1a\n\x00\x00\x00abcd")
	input := buildStream([]struct {
		prefix  string
		payload []byte
	}{
		{"blob\nmark :1\n", pngHeader},
	})
	var out bytes.Buffer
	err := pipeline.Transform(strings.NewReader(input), &out, identityFn)
	require.NoError(t, err)
	assert.Equal(t, input, out.String())
}

// TestTransform_Resize verifies that the parser re-emits data M where M =
// len(transformed), not the original N (Pitfall 2 mitigation).
func TestTransform_Resize(t *testing.T) {
	expandFn := func(b []byte) ([]byte, error) {
		return bytes.ReplaceAll(b, []byte("foo"), []byte("FOOBAR")), nil
	}
	payload := []byte("foo bar foo")
	input := buildStream([]struct {
		prefix  string
		payload []byte
	}{
		{"blob\nmark :1\n", payload},
	})

	var out bytes.Buffer
	err := pipeline.Transform(strings.NewReader(input), &out, expandFn)
	require.NoError(t, err)

	transformed := bytes.ReplaceAll(payload, []byte("foo"), []byte("FOOBAR"))
	expected := fmt.Sprintf("blob\nmark :1\ndata %d\n%s\n", len(transformed), transformed)
	assert.Equal(t, expected, out.String())
}

// TestTransform_LengthPrefix verifies that the parser does NOT misinterpret
// embedded "data N" tokens inside a data payload as nested headers. A naive
// line-based parser would mistake the inner "data 5\n" for a new data section.
//
// This test is the primary proof of length-prefix discipline.
func TestTransform_LengthPrefix(t *testing.T) {
	// The payload contains the literal bytes "data 5\n\nXXXXX\n" embedded in it.
	// A line-based parser would split on the \n inside the payload and see a
	// "data 5\n" header that does not exist at the framing level.
	innerContent := "data 5\n\nXXXXX\n"
	payload := []byte(innerContent)
	input := buildStream([]struct {
		prefix  string
		payload []byte
	}{
		{"blob\nmark :1\n", payload},
	})

	var out bytes.Buffer
	err := pipeline.Transform(strings.NewReader(input), &out, identityFn)
	require.NoError(t, err)

	// The output must be byte-identical to the input (identity transform).
	assert.Equal(t, input, out.String(),
		"embedded 'data N' inside payload must not be parsed as a nested header")
}

// TestTransform_NonDataLinesPassthrough verifies that lines starting with git
// fast-export keywords (blob, mark, reset, commit, etc.) are passed through
// verbatim without being given to the transform function.
func TestTransform_NonDataLinesPassthrough(t *testing.T) {
	// A stream with only non-data framing lines, no data sections.
	input := "blob\nmark :1\nreset refs/heads/main\ncommit refs/heads/main\nauthor Test <t@t.com> 0 +0000\ncommitter Test <t@t.com> 0 +0000\ndone\n"
	var out bytes.Buffer
	// Use an fn that panics if called — it should not be called for non-data lines.
	fnCalled := false
	fn := func(b []byte) ([]byte, error) {
		fnCalled = true
		return b, nil
	}
	err := pipeline.Transform(strings.NewReader(input), &out, fn)
	require.NoError(t, err)
	assert.Equal(t, input, out.String())
	assert.False(t, fnCalled, "fn must not be called for non-data lines")
}

// TestTransform_NegativeDataLength_NoPanic is the CR-04 regression guard.
//
// A `data -5\n` header parses cleanly via strconv.ParseInt (the value is a
// valid int64), but feeding it to `make([]byte, n)` with n<0 panics the
// transformer goroutine ("makeslice: len out of range"), crashing the whole
// gateway process — a client-triggerable DoS, since the push direction's
// fast-export stream derives from client-quarantined objects.
//
// Post-fix: a negative length is treated as an opaque/invalid line and passed
// through verbatim (matching the existing non-numeric branch); no allocation,
// no panic. The function must return cleanly (no panic recovered) and the
// `data -5` line must survive in the output.
//
// Pre-fix this test PANICS at the `make([]byte, n)` site (a panic is a test
// failure); post-fix it returns nil and asserts opaque passthrough.
func TestTransform_NegativeDataLength_NoPanic(t *testing.T) {
	// A self-contained record: a `data -5` header followed by some trailing
	// framing. The negative length must never reach make([]byte, n).
	input := "blob\nmark :1\ndata -5\ntrailing\n"

	var out bytes.Buffer
	require.NotPanics(t, func() {
		err := pipeline.Transform(strings.NewReader(input), &out, identityFn)
		require.NoError(t, err)
	}, "a negative `data N` length must not panic the transformer (CR-04)")

	// The negative-length line is passed through opaquely (identity), so the
	// full input survives byte-for-byte.
	assert.Equal(t, input, out.String(),
		"a negative `data N` line must be passed through verbatim, not allocated")
}

// TestTransform_OversizedDataLength_NoPanic asserts that an absurdly-large
// `data N` length (far above the stream's sane cap) is also treated as opaque
// rather than attempting a multi-gigabyte allocation that would OOM the process
// (the other half of CR-04's length-guard).
func TestTransform_OversizedDataLength_NoPanic(t *testing.T) {
	// A length well beyond any legitimate blob/message payload. The guard must
	// take the opaque-passthrough branch instead of make([]byte, huge).
	input := "blob\nmark :1\ndata 999999999999\ntrailing\n"

	var out bytes.Buffer
	require.NotPanics(t, func() {
		err := pipeline.Transform(strings.NewReader(input), &out, identityFn)
		require.NoError(t, err)
	}, "an oversized `data N` length must not attempt a giant allocation (CR-04)")

	assert.Equal(t, input, out.String(),
		"an oversized `data N` line must be passed through verbatim, not allocated")
}

// TestTransform_ErrorPropagation verifies that a transform fn returning an
// error causes Transform to return an error with the "pipeline: transform:"
// prefix.
func TestTransform_ErrorPropagation(t *testing.T) {
	payload := []byte("some content")
	input := buildStream([]struct {
		prefix  string
		payload []byte
	}{
		{"blob\nmark :1\n", payload},
	})
	sentinel := errors.New("transform failed")
	fn := func(b []byte) ([]byte, error) { return nil, sentinel }

	var out bytes.Buffer
	err := pipeline.Transform(strings.NewReader(input), &out, fn)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "pipeline: transform:")
	assert.ErrorIs(t, err, sentinel)
}

// TestTransform_RapidProperty generates random fast-export-shaped streams and
// verifies that identityFn produces byte-identical output (round-trip property).
func TestTransform_RapidProperty(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		// Generate a slice of data sections.
		n := rapid.IntRange(0, 10).Draw(rt, "n_sections")
		type section struct {
			prefix  string
			payload []byte
		}
		sections := make([]section, n)
		for i := range sections {
			// Payload: arbitrary bytes including NUL.
			payloadLen := rapid.IntRange(0, 512).Draw(rt, fmt.Sprintf("payload_len_%d", i))
			payload := make([]byte, payloadLen)
			for j := range payload {
				payload[j] = byte(rapid.IntRange(0, 255).Draw(rt, fmt.Sprintf("byte_%d_%d", i, j)))
			}
			sections[i] = section{
				prefix:  fmt.Sprintf("blob\nmark :%d\n", i+1),
				payload: payload,
			}
		}

		// Build the stream.
		var inputBuf bytes.Buffer
		for _, s := range sections {
			inputBuf.WriteString(s.prefix)
			fmt.Fprintf(&inputBuf, "data %d\n", len(s.payload))
			inputBuf.Write(s.payload)
			inputBuf.WriteByte('\n')
		}
		input := inputBuf.String()

		var out bytes.Buffer
		err := pipeline.Transform(strings.NewReader(input), &out, identityFn)
		if err != nil {
			rt.Fatalf("Transform returned error: %v", err)
		}
		if input != out.String() {
			rt.Fatalf("round-trip failed: input len=%d output len=%d", len(input), len(out.String()))
		}
	})
}

// ---------------------------------------------------------------------------
// Framing-graft tests (Plan 06.1-05 Task 1) — F2 ancestry preservation
// ---------------------------------------------------------------------------

// realParentSHA is a fixed 40-hex SHA used as the injected real upstream parent
// in the framing-graft tests. Its exact value is irrelevant to the stream layer
// (the resolver supplies it); the stream only needs to inject it verbatim.
const realParentSHA = "5db4cbe7582e5ff817e0090d3dc345c7a92e7d0d"

// TestTransformFraming_GraftsBoundaryFrom proves the linear F2 case: a from-less
// boundary commit record (the oldest new commit, whose parent fell below the
// `--not <old>` fast-export boundary) gets exactly ONE injected `from <realParent>`
// line, placed before its first file-op (`M`/`D`) line. This is the PROVEN
// primitive (RESEARCH F2 "the proven primitive", VERIFIED git 2.50.1).
func TestTransformFraming_GraftsBoundaryFrom(t *testing.T) {
	// A boundary commit record with NO `from` line (exactly what fast-export
	// emits under `--not <old>` for the oldest new commit).
	input := "blob\nmark :1\ndata 2\nc2\n" +
		"commit refs/heads/main\nmark :2\n" +
		"author t <t@t.com> 1780000000 +0000\n" +
		"committer t <t@t.com> 1780000000 +0000\n" +
		"data 12\nagent commit\n" +
		"M 100644 :1 a.txt\n"

	var out bytes.Buffer
	err := pipeline.ExportedTransformFraming(strings.NewReader(input), &out, identityFn,
		&pipeline.GraftSpec{RealParent: realParentSHA})
	require.NoError(t, err)

	got := out.String()
	// Exactly one injected `from <realParent>` line, before the `M` op.
	assert.Equal(t, 1, strings.Count(got, "from "+realParentSHA),
		"boundary commit must get exactly one injected from <realParent> line")
	fromIdx := strings.Index(got, "from "+realParentSHA+"\n")
	mIdx := strings.Index(got, "M 100644 :1 a.txt")
	require.True(t, fromIdx >= 0 && mIdx >= 0, "both the from line and the M op must be present")
	assert.Less(t, fromIdx, mIdx, "the injected from line must precede the file-op lines")
	// The data payload length is unchanged (Pitfall 2 invariant).
	assert.Contains(t, got, "data 12\nagent commit\n",
		"the data N length-rewrite must be preserved for an identity transform")
}

// TestTransformFraming_LeavesInnerFromMark proves Pitfall 1: an inner-range
// commit that already carries a `from :mark` (intra-range parent) is emitted
// byte-identically — the graft fires ONLY on the from-less boundary commit, not
// on inner commits.
//
// WR-02 (Plan 06.1-07): the message blocks use REAL fast-export framing — the
// commit-message payload carries its own trailing '\n' inside the `data N` count
// (`data 3\nc2\n`, payload = "c2\n") and the next command follows IMMEDIATELY
// with NO inserted separator. The prior fixture inserted a `\n` separator real
// fast-export omits, which hid the CR-02 boundary-detection defect.
func TestTransformFraming_LeavesInnerFromMark(t *testing.T) {
	// Two commits: the boundary (no from) and an inner commit (from :2).
	input := "blob\nmark :1\ndata 2\nc2\n" +
		"commit refs/heads/main\nmark :2\n" +
		"committer t <t@t.com> 1780000000 +0000\n" +
		"data 3\nc2\n" + // payload "c2\n" (3 bytes), next command follows immediately
		"M 100644 :1 a.txt\n" +
		"blob\nmark :3\ndata 2\nc3\n" +
		"commit refs/heads/main\nmark :4\n" +
		"committer t <t@t.com> 1780000000 +0000\n" +
		"data 3\nc3\n" + // payload "c3\n" (3 bytes), `from :2` follows immediately
		"from :2\n" +
		"M 100644 :3 a.txt\n"

	var out bytes.Buffer
	err := pipeline.ExportedTransformFraming(strings.NewReader(input), &out, identityFn,
		&pipeline.GraftSpec{RealParent: realParentSHA})
	require.NoError(t, err)

	got := out.String()
	// The boundary commit (mark :2) gets the graft exactly once.
	assert.Equal(t, 1, strings.Count(got, "from "+realParentSHA),
		"only the from-less boundary commit is grafted, exactly once")
	// The inner `from :2` survives byte-identically (NOT rewritten to the real SHA).
	assert.Contains(t, got, "from :2\n", "the inner-range from :mark must be left verbatim (Pitfall 1)")
}

// TestTransformFraming_NoGraftWhenNoRealParent proves the CREATE path: when no
// realParent is supplied (graft == nil — a new-branch root, oldrev=zero), the
// from-less boundary commit is emitted verbatim, with NO injected from line.
func TestTransformFraming_NoGraftWhenNoRealParent(t *testing.T) {
	input := "blob\nmark :1\ndata 2\nc2\n" +
		"commit refs/heads/main\nmark :2\n" +
		"committer t <t@t.com> 1780000000 +0000\n" +
		"data 4\nroot\n" +
		"M 100644 :1 a.txt\n"

	var out bytes.Buffer
	err := pipeline.ExportedTransformFraming(strings.NewReader(input), &out, identityFn, nil)
	require.NoError(t, err)
	assert.Equal(t, input, out.String(),
		"with no realParent (CREATE), the from-less root is emitted verbatim")
}

// TestTransformFraming_RewritesPayload proves the data length-rewrite (Pitfall 2)
// is still honored when the graft is active and the transform changes the payload
// length.
func TestTransformFraming_RewritesPayload(t *testing.T) {
	expandFn := func(b []byte) ([]byte, error) {
		return bytes.ReplaceAll(b, []byte("foo"), []byte("FOOBAR")), nil
	}
	input := "commit refs/heads/main\nmark :2\n" +
		"committer t <t@t.com> 1780000000 +0000\n" +
		"data 3\nfoo\n" +
		"M 100644 inline a.txt\n"

	var out bytes.Buffer
	err := pipeline.ExportedTransformFraming(strings.NewReader(input), &out, expandFn,
		&pipeline.GraftSpec{RealParent: realParentSHA})
	require.NoError(t, err)

	got := out.String()
	assert.Contains(t, got, "data 6\nFOOBAR\n", "data length must be rewritten to len(result)=6")
	assert.Contains(t, got, "from "+realParentSHA+"\n", "the graft must still fire")
}

// ---------------------------------------------------------------------------
// Real-framing graft regression tests (Plan 06.1-07 — CR-01 + CR-02 / WR-02)
//
// These fixtures model the byte layout `git fast-export` ACTUALLY emits (git
// 2.50.1): a commit-message `data N` payload carries its OWN trailing '\n'
// inside the N bytes, and the next command (`from`, `merge`, `M`, `D`) follows
// IMMEDIATELY with NO inserted record separator. The pre-06.1-07 fixtures
// (TestTransformFraming_LeavesInnerFromMark) wrongly insert a `\n` after the
// message, which hides the CR-02 separator-less framing bug. A pass-through
// (identity) TransformFn isolates framing/graft behavior from payload rewrite.
// ---------------------------------------------------------------------------

// countFromLines returns the number of lines in s that begin with the literal
// "from " (a leading-byte or post-newline match), counting both inner `from :mark`
// and grafted `from <sha>` lines. It scans bytes only — no AST.
func countFromLines(s string) int {
	n := 0
	for _, line := range strings.Split(s, "\n") {
		if strings.HasPrefix(line, "from ") {
			n++
		}
	}
	return n
}

// countFromlessCommits returns the number of `commit ` records in s that are NOT
// followed (anywhere before the next `commit `/`blob`/`reset `/`tag ` record or
// EOF) by a `from ` line. A from-less commit in the GRAFTED output is a flattened
// root — the exact D-02 violation the never-flatten floor forbids.
func countFromlessCommits(s string) int {
	lines := strings.Split(s, "\n")
	fromless := 0
	inCommit := false
	sawFrom := false
	closeCommit := func() {
		if inCommit && !sawFrom {
			fromless++
		}
		inCommit = false
		sawFrom = false
	}
	for _, line := range lines {
		switch {
		case strings.HasPrefix(line, "commit "):
			closeCommit()
			inCommit = true
			sawFrom = false
		case strings.HasPrefix(line, "from "):
			if inCommit {
				sawFrom = true
			}
		case line == "blob" || strings.HasPrefix(line, "tag ") || strings.HasPrefix(line, "reset "):
			closeCommit()
		}
	}
	closeCommit()
	return fromless
}

// TestTransformFraming_RealFramingInnerFrom models the CR-02 separator-less
// framing for a SINGLE inner commit that already carries `from :2`. The
// commit-message payload includes its own trailing '\n' inside the `data N`
// count, and `from :2` follows immediately (NO separator line) — exactly what
// real fast-export emits. With a graft owed, the parser must NOT inject a second
// `from <realParent>` glued in front of the real `from :2`: the output must
// contain exactly ONE `from ` line for that record, the real `from :2`.
func TestTransformFraming_RealFramingInnerFrom(t *testing.T) {
	// "second\n" is 7 bytes; `from :2\n` follows with NO inserted separator.
	input := "blob\nmark :1\ndata 2\nc1\n" +
		"commit refs/heads/main\nmark :2\n" +
		"committer t <t@t.com> 1780000000 +0000\n" +
		"data 7\nsecond\n" +
		"from :2\n" +
		"M 100644 :1 a.txt\n"

	var out bytes.Buffer
	err := pipeline.ExportedTransformFraming(strings.NewReader(input), &out, identityFn,
		&pipeline.GraftSpec{RealParent: realParentSHA})
	require.NoError(t, err)

	got := out.String()
	assert.Equal(t, 0, strings.Count(got, "from "+realParentSHA),
		"an inner commit carrying a real from :mark must never receive a grafted from <realParent> (CR-02)")
	assert.Equal(t, 1, countFromLines(got),
		"the inner commit must keep exactly ONE from line (its real from :2), no double-from")
	assert.Contains(t, got, "from :2\n", "the inner-range from :mark must survive verbatim")
}

// TestTransformFraming_FromBearingBeforeBoundary models the CR-02 ordering
// regression: a from-BEARING commit (carrying `from :2`) is emitted BEFORE the
// from-less boundary commit, under real separator-less framing. Today the graft
// fires on the FIRST commit record regardless of parent (parentSeen never gets
// set because the framing defeats the line switch), injecting a spurious second
// `from` in front of the inner `from :2`. Post-fix: the from-bearing commit keeps
// its single real `from :2`, and the from-less boundary receives exactly one
// `from <realParent>`.
func TestTransformFraming_FromBearingBeforeBoundary(t *testing.T) {
	// Record 1: a from-BEARING commit (real framing — `from :2` glued to the msg).
	// Record 2: the from-less boundary commit (next command after msg is `M`).
	input := "blob\nmark :1\ndata 2\nc1\n" +
		"commit refs/heads/main\nmark :2\n" +
		"committer t <t@t.com> 1780000000 +0000\n" +
		"data 6\ninner\n" + // 6 bytes incl trailing \n
		"from :2\n" +
		"M 100644 :1 a.txt\n" +
		"blob\nmark :3\ndata 2\nc2\n" +
		"commit refs/heads/main\nmark :4\n" +
		"committer t <t@t.com> 1780000000 +0000\n" +
		"data 9\nboundary\n" + // 9 bytes incl trailing \n
		"M 100644 :3 b.txt\n"

	var out bytes.Buffer
	err := pipeline.ExportedTransformFraming(strings.NewReader(input), &out, identityFn,
		&pipeline.GraftSpec{RealParent: realParentSHA})
	require.NoError(t, err)

	got := out.String()
	// Exactly one grafted from line, and it lands on the from-less boundary, NOT
	// glued in front of the from-bearing commit's real `from :2`.
	assert.Equal(t, 1, strings.Count(got, "from "+realParentSHA),
		"the graft must fire exactly once (on the from-less boundary), not on the from-bearing commit (CR-02)")
	assert.Contains(t, got, "from :2\n", "the from-bearing inner commit must keep its real from :2")
	// The grafted from must NOT immediately precede the real `from :2` (no double-from).
	assert.NotContains(t, got, "from "+realParentSHA+"\nfrom :2\n",
		"a grafted from must never be injected directly in front of a real from :mark (double-from)")
	// Total from lines = real `from :2` + grafted `from <realParent>` = 2.
	assert.Equal(t, 2, countFromLines(got),
		"output must have exactly two from lines (one real, one grafted), no spurious extra")
}

// TestTransformFraming_MultiRefSameBase_NeverFlatten models CR-01 at the stream
// layer: a single stream containing TWO from-less boundary commits (the shape
// `git fast-export b1 b2 --not base` produces when b1 and b2 share the real
// base) with ONE GraftSpec carrying a single RealParent. The current code grafts
// the FIRST boundary and emits the SECOND as a flattened from-less root.
//
// Post-fix contract (stream layer): no from-less commit may remain in the output
// when a graft was owed — a flattened root is a from-less commit. Either both
// boundaries are grafted, or the stream must not silently leave a from-less root.
func TestTransformFraming_MultiRefSameBase_NeverFlatten(t *testing.T) {
	// Two independent from-less boundary commits in one stream (same real base).
	input := "blob\nmark :1\ndata 2\nc1\n" +
		"commit refs/heads/b1\nmark :2\n" +
		"committer t <t@t.com> 1780000000 +0000\n" +
		"data 3\nb1\n" + // 3 bytes incl trailing \n
		"M 100644 :1 a.txt\n" +
		"blob\nmark :3\ndata 2\nc2\n" +
		"commit refs/heads/b2\nmark :4\n" +
		"committer t <t@t.com> 1780000000 +0000\n" +
		"data 3\nb2\n" + // 3 bytes incl trailing \n
		"M 100644 :3 b.txt\n"

	var out bytes.Buffer
	err := pipeline.ExportedTransformFraming(strings.NewReader(input), &out, identityFn,
		&pipeline.GraftSpec{RealParent: realParentSHA})
	require.NoError(t, err)

	got := out.String()
	// D-02 floor at the stream layer: a graft was owed, so NO from-less commit may
	// remain. The pre-fix code grafts boundary 1 and flattens boundary 2 (a
	// from-less root) — that is exactly the violation this asserts against.
	assert.Equal(t, 0, countFromlessCommits(got),
		"no commit may be emitted as a from-less root when a graft was owed (CR-01 flatten)")
}

// ---------------------------------------------------------------------------
// Subprocess arg builder tests (Task 2) — white-box via exported helpers
// ---------------------------------------------------------------------------

// Note: fastExportArgs, fastImportArgs, gitFetchArgs, gitInitBareArgs, and
// initBareRepo are unexported; GitCloneMirrorArgs and RunGitCommand are exported
// (Plan 04-04, for internal/gateway/shadow.go). We access all of them via the
// exported wrapper functions added in export_test.go.

// TestFastExportArgs_FirstRun verifies the base slice when the marks file does
// not exist (first-run scenario), in both the >= 2.50 (signed-commits supported)
// and < 2.50 (unsupported) git-version regimes.
func TestFastExportArgs_FirstRun(t *testing.T) {
	t.Run("signed-commits supported (git >= 2.50): 9-arg base slice", func(t *testing.T) {
		tmp := t.TempDir()
		marksPath := filepath.Join(tmp, "export-marks.txt")
		// Do NOT create the file — first-run path.
		args := pipeline.ExportedFastExportArgs(marksPath, true)
		want := []string{
			"fast-export",
			"--all",
			"--reencode=no",
			"--signed-tags=strip",
			"--signed-commits=strip",
			"--tag-of-filtered-object=rewrite",
			"--mark-tags",
			"--use-done-feature",
			"--export-marks=" + marksPath,
		}
		assert.Equal(t, want, args)
		assert.NotContains(t, args, "--import-marks="+marksPath, "first-run: no --import-marks expected")
	})

	t.Run("signed-commits unsupported (git < 2.50): flag omitted, 8-arg base slice", func(t *testing.T) {
		tmp := t.TempDir()
		marksPath := filepath.Join(tmp, "export-marks.txt")
		args := pipeline.ExportedFastExportArgs(marksPath, false)
		want := []string{
			"fast-export",
			"--all",
			"--reencode=no",
			"--signed-tags=strip",
			"--tag-of-filtered-object=rewrite",
			"--mark-tags",
			"--use-done-feature",
			"--export-marks=" + marksPath,
		}
		assert.Equal(t, want, args)
		assert.NotContains(t, args, "--signed-commits=strip",
			"git < 2.50: --signed-commits=strip must be omitted (unknown option -> exit 129)")
		assert.Contains(t, args, "--signed-tags=strip",
			"--signed-tags=strip stays unconditional on every git version")
		assert.Contains(t, args, "--all")
		assert.Contains(t, args, "--reencode=no")
		assert.Contains(t, args, "--export-marks="+marksPath)
		assert.NotContains(t, args, "--import-marks="+marksPath, "first-run: no --import-marks expected")
	})
}

// TestFastExportArgs_Incremental verifies that --import-marks is appended when
// the marks file exists (incremental-run scenario), unaffected by the
// signed-commits gate.
func TestFastExportArgs_Incremental(t *testing.T) {
	tmp := t.TempDir()
	marksPath := filepath.Join(tmp, "export-marks.txt")
	// Create the file to simulate an existing marks file.
	require.NoError(t, os.WriteFile(marksPath, []byte(":1 abc123\n"), 0600))

	args := pipeline.ExportedFastExportArgs(marksPath, true)
	assert.Len(t, args, 10, "incremental (git >= 2.50): expect 9 base args + 1 --import-marks")
	assert.Contains(t, args, "--import-marks="+marksPath)

	// The exists-or-skip --import-marks block is independent of the gate.
	argsNoSC := pipeline.ExportedFastExportArgs(marksPath, false)
	assert.Contains(t, argsNoSC, "--import-marks="+marksPath,
		"--import-marks is appended regardless of the signed-commits gate")
	assert.NotContains(t, argsNoSC, "--signed-commits=strip")
}

// TestFastExportArgs_HasSignedTagsStrip verifies that --signed-tags=strip is
// present in the returned argv on EVERY git version (it predates all relevant
// versions), while --signed-commits=strip is gated by the supported bool.
func TestFastExportArgs_HasSignedTagsStrip(t *testing.T) {
	tmp := t.TempDir()
	marks := filepath.Join(tmp, "marks.txt")

	supported := pipeline.ExportedFastExportArgs(marks, true)
	assert.Contains(t, supported, "--signed-tags=strip",
		"--signed-tags=strip must be present in fastExportArgs to strip annotated-tag signatures")
	assert.Contains(t, supported, "--signed-commits=strip",
		"git >= 2.50: --signed-commits=strip present")

	unsupported := pipeline.ExportedFastExportArgs(marks, false)
	assert.Contains(t, unsupported, "--signed-tags=strip",
		"--signed-tags=strip is still present when signed-commits is gated off")
	assert.NotContains(t, unsupported, "--signed-commits=strip",
		"git < 2.50: --signed-commits=strip absent")
}

// TestFastImportArgs verifies the argv with --import-marks-if-exists
// (safe on missing file, unlike fast-export) and --force (required because
// anonymization rewrites commit SHAs — new tips do not descend from the
// mirrored originals; without --force fast-import refuses to update refs).
func TestFastImportArgs(t *testing.T) {
	tmp := t.TempDir()
	marksPath := filepath.Join(tmp, "import-marks.txt")
	args := pipeline.ExportedFastImportArgs(marksPath)
	want := []string{
		"fast-import",
		"--import-marks-if-exists=" + marksPath,
		"--export-marks=" + marksPath,
		"--force",
		"--quiet",
		"--done",
	}
	assert.Equal(t, want, args)
}

// TestGitFetchArgs verifies the fetch argv — URL is configured via git remote
// at clone time, not injected per-call.
func TestGitFetchArgs(t *testing.T) {
	args := pipeline.ExportedGitFetchArgs()
	assert.Equal(t, []string{"fetch", "--prune", "origin"}, args)
}

// TestGitCloneMirrorArgs verifies the clone argv including upstream and dest
// as explicit positional args (T-02-05 — no shell expansion).
func TestGitCloneMirrorArgs(t *testing.T) {
	upstream := "https://git.example.com/org/repo.git"
	dest := "/cache/repos/abc123/bare.git"
	args := pipeline.ExportedGitCloneMirrorArgs(upstream, dest)
	assert.Equal(t, []string{"clone", "--bare", "--mirror", upstream, dest}, args)
}

// TestInitBareRepo creates a temp dir and verifies that initBareRepo creates a
// git bare repo: mode 0700 and a HEAD file present.
func TestInitBareRepo(t *testing.T) {
	// Choose a path inside t.TempDir() that does NOT yet exist.
	tmp := t.TempDir()
	repoPath := filepath.Join(tmp, "test-bare.git")

	err := pipeline.ExportedInitBareRepo(t.Context(), repoPath)
	require.NoError(t, err)

	// Directory must exist and have mode 0700.
	info, err := os.Stat(repoPath)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0700), info.Mode().Perm(),
		"bare repo directory must be created with mode 0700")

	// git init --bare creates HEAD.
	_, err = os.Stat(filepath.Join(repoPath, "HEAD"))
	require.NoError(t, err, "HEAD must exist after git init --bare")
}

// TestRunGitCommand_StderrCapture verifies that a failing git command returns
// an error whose message contains the captured stderr text.
func TestRunGitCommand_StderrCapture(t *testing.T) {
	tmp := t.TempDir()
	// Run git status in a non-git directory — stderr will contain something useful.
	_, err := pipeline.ExportedRunGitCommand(t.Context(), tmp, "status")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "stderr:",
		"error message must include captured stderr for operator diagnostics")
}

// TestExecGo_NoShellExpansion reads the source of exec.go and asserts that no
// invocation passes a shell interpreter as the command (T-02-05).
func TestExecGo_NoShellExpansion(t *testing.T) {
	src, err := os.ReadFile("exec.go")
	require.NoError(t, err, "exec.go must be readable (run test from package directory)")

	// The file must not contain "sh" or "/bin/sh" as quoted string arguments.
	// We check for the double-quoted forms that would appear in exec.Command calls.
	for _, forbidden := range []string{`"sh"`, `"/bin/sh"`} {
		assert.NotContains(t, string(src), forbidden,
			"exec.go must not invoke a shell interpreter (T-02-05): found %q", forbidden)
	}
}
