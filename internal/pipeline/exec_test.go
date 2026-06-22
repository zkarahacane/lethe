// exec_test.go — Phase 4 push-direction argv builder tests (Plan 04-02).
//
// These tests exercise the push-direction siblings of the Phase 2 clone-direction
// helpers: pushFastExportArgs, pushFastImportArgs, and GitPushArgs. They are
// modelled on the existing TestFastExportArgs_* / TestFastImportArgs tests in
// stream_test.go and access the unexported functions through the Exported*
// bridges added to export_test.go.
//
// Push-direction invariants verified here:
//   - Pitfall 1: push-export-marks.txt / push-import-marks.txt are distinct from
//     the clone-direction marks (caller-supplied path; verified at the runner
//     level — here we just verify the exists-or-skip behaviour on any path).
//   - Pitfall 3: --import-marks is appended ONLY when the marks file exists.
//   - Pitfall C: --all is NEVER present (refs not yet updated when the hook fires).
//   - Landmine 3: GitPushArgs always includes --atomic immediately after push.
package pipeline_test

import (
	"context"
	"encoding/base64"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	pipeline "github.com/zkarahacane/lethe/internal/pipeline"
)

// TestPushFastExportArgs_ExistsOrSkip verifies the Pitfall 3 exists-or-skip block:
// --import-marks is appended only when the marks file already exists. It also
// asserts the Pitfall C invariant (no --all) and that --export-marks is always
// present.
func TestPushFastExportArgs_ExistsOrSkip(t *testing.T) {
	t.Run("missing marks file: no --import-marks", func(t *testing.T) {
		tmp := t.TempDir()
		marksPath := filepath.Join(tmp, "push-export-marks.txt")
		// Do NOT create the file — first-run path.
		args := pipeline.ExportedPushFastExportArgs(marksPath, []string{"refs/heads/main"}, nil, true)

		assert.Equal(t, "fast-export", args[0], "argv must begin with fast-export")
		assert.Contains(t, args, "--export-marks="+marksPath, "--export-marks must always be present")
		assert.NotContains(t, args, "--import-marks="+marksPath, "first-run: no --import-marks expected")
		assert.NotContains(t, args, "--all", "Pitfall C: --all must NEVER be present in push direction")
	})

	t.Run("existing marks file: exactly one --import-marks", func(t *testing.T) {
		tmp := t.TempDir()
		marksPath := filepath.Join(tmp, "push-export-marks.txt")
		require.NoError(t, os.WriteFile(marksPath, []byte(":1 abc123\n"), 0644))

		args := pipeline.ExportedPushFastExportArgs(marksPath, []string{"refs/heads/main"}, nil, true)

		count := 0
		for _, a := range args {
			if a == "--import-marks="+marksPath {
				count++
			}
		}
		assert.Equal(t, 1, count, "incremental: exactly one --import-marks expected")
		assert.Contains(t, args, "--export-marks="+marksPath, "--export-marks must always be present")
		assert.NotContains(t, args, "--all", "Pitfall C: --all must NEVER be present in push direction")
	})
}

// TestPushFastExportArgs_AllDeletes documents the all-deletes edge case (Landmine 5):
// with no positive revs the function returns a slice with no positive revs and no
// --not block. The CALLER is responsible for skipping invocation entirely when
// positiveRevs is empty (fast-export with zero refs errors); this helper does not
// defend against that.
func TestPushFastExportArgs_AllDeletes(t *testing.T) {
	tmp := t.TempDir()
	marksPath := filepath.Join(tmp, "push-export-marks.txt")
	args := pipeline.ExportedPushFastExportArgs(marksPath, nil, nil, true)

	assert.Equal(t, "fast-export", args[0])
	assert.NotContains(t, args, "--not", "no negative revs → no --not block")
	assert.NotContains(t, args, "--all", "Pitfall C: --all must NEVER be present")
	// No rev arguments past the flag block: the last element is --export-marks.
	assert.Equal(t, "--export-marks="+marksPath, args[len(args)-1],
		"with no revs the last arg is --export-marks (no trailing positional revs)")
}

// TestPushFastExportArgs_PositiveAndNegativeRevs verifies the rev-bound argv:
// positive revs are appended, then --not, then negative revs — in that contiguous
// order.
func TestPushFastExportArgs_PositiveAndNegativeRevs(t *testing.T) {
	tmp := t.TempDir()
	marksPath := filepath.Join(tmp, "push-export-marks.txt")
	args := pipeline.ExportedPushFastExportArgs(marksPath, []string{"abc123"}, []string{"def456"}, true)

	posIdx := slices.Index(args, "abc123")
	notIdx := slices.Index(args, "--not")
	negIdx := slices.Index(args, "def456")

	require.NotEqual(t, -1, posIdx, "positive rev abc123 must be present")
	require.NotEqual(t, -1, notIdx, "--not must be present when negativeRevs is non-empty")
	require.NotEqual(t, -1, negIdx, "negative rev def456 must be present")

	assert.Equal(t, posIdx+1, notIdx, "--not must immediately follow the positive rev")
	assert.Equal(t, notIdx+1, negIdx, "negative rev must immediately follow --not")
	assert.NotContains(t, args, "--all", "Pitfall C: --all must NEVER be present")
}

// TestPushFastExportArgs_SignedCommitsGate verifies the runtime git-capability
// gate on the PUSH direction: --signed-commits=strip appears only when supported
// (git >= 2.50), while every other push-direction invariant (no --all,
// positiveRevs, --not + negativeRevs, --signed-tags=strip) holds in BOTH regimes.
func TestPushFastExportArgs_SignedCommitsGate(t *testing.T) {
	tmp := t.TempDir()
	marksPath := filepath.Join(tmp, "push-export-marks.txt")
	pos := []string{"abc123"}
	neg := []string{"def456"}

	t.Run("supported (git >= 2.50): flag present", func(t *testing.T) {
		args := pipeline.ExportedPushFastExportArgs(marksPath, pos, neg, true)
		assert.Contains(t, args, "--signed-commits=strip", "git >= 2.50: --signed-commits=strip present")
		assert.Contains(t, args, "--signed-tags=strip", "--signed-tags=strip always present")
		assert.NotContains(t, args, "--all", "Pitfall C: --all must NEVER be present")
		assert.Contains(t, args, "abc123", "positive rev still appended")
		assert.Contains(t, args, "--not", "--not still present with negative revs")
		assert.Contains(t, args, "def456", "negative rev still appended")
	})

	t.Run("unsupported (git < 2.50): flag omitted, everything else intact", func(t *testing.T) {
		args := pipeline.ExportedPushFastExportArgs(marksPath, pos, neg, false)
		assert.NotContains(t, args, "--signed-commits=strip",
			"git < 2.50: --signed-commits=strip must be omitted (unknown option -> exit 129)")
		assert.Contains(t, args, "--signed-tags=strip",
			"--signed-tags=strip stays unconditional even when signed-commits is gated off")
		assert.NotContains(t, args, "--all", "Pitfall C: --all must NEVER be present")
		// Rev bounds preserved in the exact contiguous order.
		posIdx := slices.Index(args, "abc123")
		notIdx := slices.Index(args, "--not")
		negIdx := slices.Index(args, "def456")
		require.NotEqual(t, -1, posIdx)
		require.NotEqual(t, -1, notIdx)
		require.NotEqual(t, -1, negIdx)
		assert.Equal(t, posIdx+1, notIdx, "--not must immediately follow the positive rev")
		assert.Equal(t, notIdx+1, negIdx, "negative rev must immediately follow --not")
	})
}

// TestParseSignedCommitsSupported_Matrix proves the PURE version-string parse
// across the documented suffix matrix, including the fail-safe empty/malformed
// -> false cases. --signed-commits=strip needs git >= 2.50.0; the parser decides
// support by major.minor only.
func TestParseSignedCommitsSupported_Matrix(t *testing.T) {
	cases := []struct {
		out  string
		want bool
	}{
		{"git version 2.47.3", false},
		{"git version 2.49.1", false},
		{"git version 2.50.0", true},
		{"git version 2.51.1.windows.1", true},
		{"git version 2.39.5 (Apple Git-154)", false},
		{"git version 2.50.0.rc1", true}, // rc of the 2.50 line is >= 2.50 by major.minor
		{"git version 3.0.0", true},
		{"", false},                      // empty -> fail-safe false
		{"garbage", false},               // malformed -> fail-safe false
		{"git version 2", false},         // no minor component -> fail-safe false
		{"  git version 2.50.0  ", true}, // surrounding whitespace tolerated
	}
	for _, tc := range cases {
		t.Run(tc.out, func(t *testing.T) {
			assert.Equal(t, tc.want, pipeline.ExportedParseSignedCommitsSupported(tc.out),
				"version %q support gate", tc.out)
		})
	}
}

// TestGitPushArgs_AtomicAndRefspecs verifies that GitPushArgs builds
// `push --atomic <remote> <refspecs...>` with --atomic immediately after push and
// every refspec as a positional argv element (T-02-05: no shell expansion).
func TestGitPushArgs_AtomicAndRefspecs(t *testing.T) {
	remote := "git@upstream:org/repo.git"
	refspecs := []string{
		"refs/heads/main:refs/heads/main",
		"+refs/heads/feat:refs/heads/feat",
	}
	got := pipeline.ExportedGitPushArgs(remote, refspecs)

	want := []string{
		"push",
		"--atomic",
		"git@upstream:org/repo.git",
		"refs/heads/main:refs/heads/main",
		"+refs/heads/feat:refs/heads/feat",
	}
	assert.Equal(t, want, got)
	assert.Equal(t, 1, slices.Index(got, "--atomic"), "--atomic must be at index 1 (immediately after push)")
}

// --------------------------------------------------------------------------
// Plan 15-03 Task 2 — transient credential injection into clone/fetch.
// --------------------------------------------------------------------------

const testUpstream = "https://github.com/acme/private.git"

// TestCredConfigFlags_TokenEmitsExtraHeader verifies the token path emits a
// single `-c http.<base>.extraHeader=Authorization: Basic <b64(":"+token)>`
// scoped to the upstream's scheme://host, and that the credential never appears
// in the upstream URL.
func TestCredConfigFlags_TokenEmitsExtraHeader(t *testing.T) {
	token := []byte("ghp_secret_pat")
	flags := pipeline.ExportedCredentialConfigFlags(testUpstream, pipeline.UpstreamAuth{Type: "token", Credential: token})

	require.Len(t, flags, 2, "token path must emit exactly one -c key=val pair")
	assert.Equal(t, "-c", flags[0])

	wantB64 := base64.StdEncoding.EncodeToString(append([]byte(":"), token...))
	wantFlag := "http.https://github.com.extraHeader=Authorization: Basic " + wantB64
	assert.Equal(t, wantFlag, flags[1], "extraHeader must be host-scoped HTTP Basic with empty user + token password")

	// The token must NOT be embedded as plaintext anywhere in the flag (only
	// inside the base64 blob), and never in a URL form.
	assert.NotContains(t, flags[1], "ghp_secret_pat", "raw token must not appear; only the base64 form")
	assert.NotContains(t, flags[1], "@github.com", "token must not be concatenated into a URL")
}

// TestCredConfigFlags_PublicAndEmptyReturnNil verifies that public auth, an
// empty auth type, and a token with no credential all return no flags.
func TestCredConfigFlags_PublicAndEmptyReturnNil(t *testing.T) {
	assert.Nil(t, pipeline.ExportedCredentialConfigFlags(testUpstream, pipeline.UpstreamAuth{}), "zero auth -> public -> no flags")
	assert.Nil(t, pipeline.ExportedCredentialConfigFlags(testUpstream, pipeline.UpstreamAuth{Type: "public"}), "public -> no flags")
	assert.Nil(t, pipeline.ExportedCredentialConfigFlags(testUpstream, pipeline.UpstreamAuth{Type: "token"}), "token with nil credential -> no flags")
}

// TestCredConfigFlags_NonHTTPSReturnsNil verifies credential injection is
// HTTPS-only: a non-HTTPS or unparseable upstream yields no flags (so a token
// can never be sent over an unexpected transport).
func TestCredConfigFlags_NonHTTPSReturnsNil(t *testing.T) {
	assert.Nil(t, pipeline.ExportedCredentialConfigFlags("http://insecure.example/r.git", pipeline.UpstreamAuth{Type: "token", Credential: []byte("x")}))
	assert.Nil(t, pipeline.ExportedCredentialConfigFlags("git@github.com:acme/r.git", pipeline.UpstreamAuth{Type: "token", Credential: []byte("x")}))
}

// TestEnsureBareMirror_TokenNonHTTPSFailsClosed verifies WR-03: a token-auth repo
// whose upstream is NOT a usable HTTPS URL is REFUSED up front rather than fetched
// anonymously (which would silently drop the decrypted credential). The guard
// fires before any git invocation, so no real upstream / git binary is needed.
func TestEnsureBareMirror_TokenNonHTTPSFailsClosed(t *testing.T) {
	cases := []string{
		"http://insecure.example/r.git", // plain HTTP
		"git@github.com:acme/r.git",     // ssh-style
		"::::not-a-url",                 // unparseable
	}
	for _, upstream := range cases {
		err := pipeline.ExportedEnsureBareMirror(
			context.Background(),
			t.TempDir()+"/bare.git",
			upstream,
			pipeline.UpstreamAuth{Type: "token", Credential: []byte("ghp_secret_pat")},
		)
		require.Error(t, err, "token repo with non-HTTPS upstream %q must fail closed", upstream)
		// The error must never leak the credential bytes.
		assert.NotContains(t, err.Error(), "ghp_secret_pat", "credential must not appear in the error")
	}
}

// TestCloneArgsWithCred_TokenAndPublic asserts the token clone argv prepends the
// `-c ... extraHeader=Authorization: Basic` flag BEFORE the clone subcommand,
// and the public clone argv is byte-identical to GitCloneMirrorArgs.
func TestCloneArgsWithCred_TokenAndPublic(t *testing.T) {
	dest := "/cache/bare.git"

	// Public path: byte-identical to the pre-existing builder.
	pub := pipeline.ExportedGitCloneMirrorArgsWithCred(testUpstream, dest, pipeline.UpstreamAuth{})
	assert.Equal(t, pipeline.ExportedGitCloneMirrorArgs(testUpstream, dest), pub, "public clone argv must be unchanged")
	assert.Equal(t, []string{"clone", "--bare", "--mirror", testUpstream, dest}, pub)

	// Token path: -c flag prepended before `clone`.
	tok := pipeline.ExportedGitCloneMirrorArgsWithCred(testUpstream, dest, pipeline.UpstreamAuth{Type: "token", Credential: []byte("ghp_x")})
	cIdx := slices.Index(tok, "-c")
	cloneIdx := slices.Index(tok, "clone")
	require.NotEqual(t, -1, cIdx, "token argv must contain -c")
	require.NotEqual(t, -1, cloneIdx, "token argv must contain clone")
	assert.Less(t, cIdx, cloneIdx, "-c must be PREPENDED before the clone subcommand")
	assert.Contains(t, tok[cIdx+1], "http.")
	assert.Contains(t, tok[cIdx+1], "extraHeader=Authorization: Basic")
	// The upstream positional arg must remain the clean URL (no credential).
	assert.Equal(t, testUpstream, tok[cloneIdx+3], "clone upstream positional must stay the clean URL")
}

// TestFetchArgsWithCred_TokenAndPublic asserts the incremental fetch re-applies
// the same transient -c flag for a token repo, and is byte-identical to
// gitFetchArgs for the public path.
func TestFetchArgsWithCred_TokenAndPublic(t *testing.T) {
	pub := pipeline.ExportedGitFetchArgsWithCred(testUpstream, pipeline.UpstreamAuth{})
	assert.Equal(t, pipeline.ExportedGitFetchArgs(), pub, "public fetch argv must be unchanged")
	assert.Equal(t, []string{"fetch", "--prune", "origin"}, pub)

	tok := pipeline.ExportedGitFetchArgsWithCred(testUpstream, pipeline.UpstreamAuth{Type: "token", Credential: []byte("ghp_x")})
	cIdx := slices.Index(tok, "-c")
	fetchIdx := slices.Index(tok, "fetch")
	require.NotEqual(t, -1, cIdx)
	require.NotEqual(t, -1, fetchIdx)
	assert.Less(t, cIdx, fetchIdx, "-c must be prepended before the fetch subcommand")
	assert.Contains(t, tok[cIdx+1], "extraHeader=Authorization: Basic")
}

// TestRedactCredentialArgs masks only the extraHeader VALUE, preserving the -c
// flag and the config key — so a credential can never reach a log line.
func TestRedactCredentialArgs(t *testing.T) {
	token := "ghp_supersecret"
	b64 := base64.StdEncoding.EncodeToString([]byte(":" + token))
	args := []string{"-c", "http.https://github.com.extraHeader=Authorization: Basic " + b64, "clone", "--bare", testUpstream, "/d"}

	red := pipeline.ExportedRedactCredentialArgs(args)
	joined := strings.Join(red, " ")
	assert.NotContains(t, joined, b64, "the base64 credential must be redacted")
	assert.NotContains(t, joined, token, "the raw token must never appear")
	assert.Contains(t, joined, "extraHeader=[REDACTED]", "the key is preserved, value redacted")
	assert.Contains(t, red, "-c", "the -c flag itself is preserved")
	assert.Contains(t, red, testUpstream, "non-credential args are untouched")
}

// TestEnsureBareMirror_TokenNotPersistedToRemote is an integration-style test:
// it clones a real local upstream with a token UpstreamAuth, then asserts the
// resulting bare repo's persisted remote URL holds NO token (the credential
// lived only on the transient -c flag, never in .git/config). Skips if git is
// unavailable.
func TestEnsureBareMirror_TokenNotPersistedToRemote(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	ctx := context.Background()

	// Build a tiny local upstream repo (file:// — credentialConfigFlags returns
	// no flags for non-https, so the token flag is harmless here; the point of
	// this test is that the clone argv path does NOT persist a credential to the
	// remote config regardless).
	upstreamDir := filepath.Join(t.TempDir(), "upstream.git")
	require.NoError(t, runGit(t, ctx, "", "init", "--bare", upstreamDir))

	// Seed one commit via a working clone so the bare upstream has content.
	work := filepath.Join(t.TempDir(), "work")
	require.NoError(t, runGit(t, ctx, "", "clone", upstreamDir, work))
	require.NoError(t, os.WriteFile(filepath.Join(work, "README.md"), []byte("hello\n"), 0644))
	require.NoError(t, runGit(t, ctx, work, "-c", "user.email=t@t", "-c", "user.name=t", "add", "."))
	require.NoError(t, runGit(t, ctx, work, "-c", "user.email=t@t", "-c", "user.name=t", "commit", "-m", "init"))
	require.NoError(t, runGit(t, ctx, work, "push", "origin", "HEAD:refs/heads/main"))

	upstreamURL := "file://" + upstreamDir
	bareDir := filepath.Join(t.TempDir(), "cache", "bare.git")
	auth := pipeline.UpstreamAuth{Type: "token", Credential: []byte("ghp_should_not_persist")}
	require.NoError(t, pipeline.ExportedEnsureBareMirror(ctx, bareDir, upstreamURL, auth))

	// The persisted remote.origin.url must NOT contain the token.
	out, err := pipeline.ExportedRunGitCommand(ctx, bareDir, "config", "--get", "remote.origin.url")
	require.NoError(t, err)
	remoteURL := strings.TrimSpace(string(out))
	assert.NotContains(t, remoteURL, "ghp_should_not_persist", "token must NEVER land in the persisted remote URL")
	assert.NotContains(t, remoteURL, "@", "no userinfo (credential) in the persisted remote")
}

// runGit is a tiny test helper to run git for fixture setup.
func runGit(t *testing.T, ctx context.Context, dir string, args ...string) error {
	t.Helper()
	cmd := exec.CommandContext(ctx, "git", args...)
	if dir != "" {
		cmd.Dir = dir
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Logf("git %v: %s", args, out)
	}
	return err
}

// TestPushFastImportArgs verifies the push-direction fast-import argv has the same
// shape as the clone-direction fastImportArgs (only the documented use case differs).
func TestPushFastImportArgs(t *testing.T) {
	tmp := t.TempDir()
	marksPath := filepath.Join(tmp, "push-import-marks.txt")
	args := pipeline.ExportedPushFastImportArgs(marksPath)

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
