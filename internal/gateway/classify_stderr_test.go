package gateway

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// errExit is a stand-in for a non-nil *exec.ExitError — ClassifyPushStderr
// only checks exitErr != nil, never inspects its concrete type, so a plain
// error is sufficient to exercise the rejection paths without a subprocess.
var errExit = errors.New("exit status 1")

// TestClassifyPushStderr_AcceptedOnNilError proves the accepted fast-path:
// nil exitErr => accepted with an empty vocabulary line regardless of bytes.
func TestClassifyPushStderr_AcceptedOnNilError(t *testing.T) {
	v := ClassifyPushStderr([]byte("anything at all"), nil)
	assert.Equal(t, "accepted", v.Category)
	assert.Equal(t, "", v.Line)
}

// TestClassifyPushStderr_TableDriven loads each captured fixture and asserts
// the (Category, Line) verdict matches the D-08 vocabulary table.
func TestClassifyPushStderr_TableDriven(t *testing.T) {
	cases := []struct {
		name     string
		file     string
		category string
		line     string
	}{
		{
			"non_fast_forward",
			"push_stderr_non_fast_forward.txt",
			"non-fast-forward",
			"remote: lethe: upstream rejected: non-fast-forward",
		},
		{
			"hook_rejected",
			"push_stderr_hook_rejected.txt",
			"hook-rejected",
			"remote: lethe: upstream rejected: hook-rejected",
		},
		{
			"auth_failed",
			"push_stderr_auth_failed.txt",
			"auth-failed",
			"remote: lethe: upstream rejected: auth-failed (operator: check Lethe→upstream credentials)",
		},
		{
			"upstream_unavailable",
			"push_stderr_upstream_unavailable.txt",
			"upstream-unavailable",
			"remote: lethe: upstream rejected: upstream-unavailable",
		},
		{
			"unknown",
			"push_stderr_unknown.txt",
			"unknown",
			"remote: lethe: upstream rejected: unknown",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stderr, err := os.ReadFile(filepath.Join("testdata", tc.file))
			require.NoError(t, err, "fixture must be readable")

			v := ClassifyPushStderr(stderr, errExit)
			assert.Equal(t, tc.category, v.Category, "category mismatch for %s", tc.file)
			assert.Equal(t, tc.line, v.Line, "vocabulary line mismatch for %s", tc.file)
		})
	}
}

// TestClassifyPushStderr_SpecificBeforeGeneral proves the switch-order
// discipline: a more-specific category wins when multiple markers co-occur.
func TestClassifyPushStderr_SpecificBeforeGeneral(t *testing.T) {
	// non-fast-forward marker AND an auth-failed line: non-fast-forward wins.
	mixed1 := []byte(" ! [rejected]        main -> main (non-fast-forward)\n" +
		"fatal: authentication failed for 'https://x/y.git'\n")
	v1 := ClassifyPushStderr(mixed1, errExit)
	assert.Equal(t, "non-fast-forward", v1.Category,
		"non-fast-forward is more specific than auth-failed")

	// hook-rejected marker AND a DNS (upstream-unavailable) line: hook wins.
	mixed2 := []byte(" ! [remote rejected] main -> main (pre-receive hook declined)\n" +
		"fatal: could not resolve host: upstream.example.com\n")
	v2 := ClassifyPushStderr(mixed2, errExit)
	assert.Equal(t, "hook-rejected", v2.Category,
		"hook-rejected is more specific than upstream-unavailable")

	// SERVER-SIDE non-fast-forward: the upstream (receive.denyNonFastForwards,
	// or branch protection blocking a forced overwrite) reports the rejection as
	// "! [remote rejected] ... (non-fast-forward)". Although this also matches the
	// generic [remote rejected] hook pattern, the (non-fast-forward) parenthetical
	// makes it specifically a non-fast-forward — it MUST classify as such, not as
	// hook-rejected (D-08 specificity).
	mixed3 := []byte("remote: error: denying non-fast-forward refs/heads/main (you should pull first)\n" +
		" ! [remote rejected] HEAD -> main (non-fast-forward)\n")
	v3 := ClassifyPushStderr(mixed3, errExit)
	assert.Equal(t, "non-fast-forward", v3.Category,
		"a server-side [remote rejected] (non-fast-forward) must classify as non-fast-forward, not hook-rejected")
}

// TestClassifyPushStderr_LineFormat proves MAP-05 error-path discipline:
// every rejection vocabulary line uses the fixed Lethe prefix and never
// echoes upstream stderr verbatim.
func TestClassifyPushStderr_LineFormat(t *testing.T) {
	for _, file := range []string{
		"push_stderr_non_fast_forward.txt",
		"push_stderr_hook_rejected.txt",
		"push_stderr_auth_failed.txt",
		"push_stderr_upstream_unavailable.txt",
		"push_stderr_unknown.txt",
	} {
		stderr, err := os.ReadFile(filepath.Join("testdata", file))
		require.NoError(t, err)
		v := ClassifyPushStderr(stderr, errExit)
		assert.True(t, strings.HasPrefix(v.Line, "remote: lethe: upstream rejected: "),
			"line for %s must use the fixed Lethe prefix (MAP-05), got %q", file, v.Line)
	}
}
