// export_test.go exposes unexported functions from the pipeline package for
// use by the external test package (package pipeline_test in stream_test.go).
// This file is compiled only during testing.
package pipeline

import (
	"context"
	"io"
)

// ExportedFastExportArgs exposes fastExportArgs for testing.
func ExportedFastExportArgs(exportMarksPath string, signedCommitsSupported bool) []string {
	return fastExportArgs(exportMarksPath, signedCommitsSupported)
}

// ExportedParseSignedCommitsSupported exposes the PURE version-string parse
// behind signedCommitsSupported, so the version matrix is table-testable
// without spawning git.
func ExportedParseSignedCommitsSupported(versionOutput string) bool {
	return parseSignedCommitsSupported(versionOutput)
}

// ExportedFastImportArgs exposes fastImportArgs for testing.
func ExportedFastImportArgs(importMarksPath string) []string {
	return fastImportArgs(importMarksPath)
}

// ExportedGitFetchArgs exposes gitFetchArgs for testing.
func ExportedGitFetchArgs() []string {
	return gitFetchArgs()
}

// ExportedGitCloneMirrorArgs exposes GitCloneMirrorArgs for testing.
func ExportedGitCloneMirrorArgs(upstream, dest string) []string {
	return GitCloneMirrorArgs(upstream, dest)
}

// ExportedCredentialConfigFlags exposes credentialConfigFlags for testing
// (Plan 15-03 Task 2 — credential injection).
func ExportedCredentialConfigFlags(upstream string, auth UpstreamAuth) []string {
	return credentialConfigFlags(upstream, auth)
}

// ExportedGitCloneMirrorArgsWithCred exposes gitCloneMirrorArgsWithCred for testing.
func ExportedGitCloneMirrorArgsWithCred(upstream, dest string, auth UpstreamAuth) []string {
	return gitCloneMirrorArgsWithCred(upstream, dest, auth)
}

// ExportedGitFetchArgsWithCred exposes gitFetchArgsWithCred for testing.
func ExportedGitFetchArgsWithCred(upstream string, auth UpstreamAuth) []string {
	return gitFetchArgsWithCred(upstream, auth)
}

// ExportedRedactCredentialArgs exposes redactCredentialArgs for testing.
func ExportedRedactCredentialArgs(args []string) []string {
	return redactCredentialArgs(args)
}

// ExportedEnsureBareMirror exposes ensureBareMirror for the integration-style
// credential test (real local clone, asserting the persisted remote URL holds
// no token).
func ExportedEnsureBareMirror(ctx context.Context, repoDir, upstream string, auth UpstreamAuth) error {
	return ensureBareMirror(ctx, repoDir, upstream, auth)
}

// ExportedPushFastExportArgs exposes pushFastExportArgs for testing (Plan 04-02).
func ExportedPushFastExportArgs(exportMarksPath string, positiveRevs, negativeRevs []string, signedCommitsSupported bool) []string {
	return pushFastExportArgs(exportMarksPath, positiveRevs, negativeRevs, signedCommitsSupported)
}

// ExportedPushFastImportArgs exposes pushFastImportArgs for testing (Plan 04-02).
func ExportedPushFastImportArgs(importMarksPath string) []string {
	return pushFastImportArgs(importMarksPath)
}

// ExportedGitPushArgs exposes GitPushArgs for testing (Plan 04-02).
func ExportedGitPushArgs(remote string, refspecs []string) []string {
	return GitPushArgs(remote, refspecs)
}

// ExportedInstallPreReceiveHook exposes installPreReceiveHook for testing (Plan 04-02).
func ExportedInstallPreReceiveHook(bareDir string) error {
	return installPreReceiveHook(bareDir)
}

// ExportedInitBareRepo exposes initBareRepo for testing.
func ExportedInitBareRepo(ctx context.Context, path string) error {
	return initBareRepo(ctx, path)
}

// ExportedRunGitCommand exposes RunGitCommand for testing.
func ExportedRunGitCommand(ctx context.Context, dir string, args ...string) ([]byte, error) {
	return RunGitCommand(ctx, dir, args...)
}

// ExportedTransform exposes Transform for use in integration tests that need
// to run the reverse (deanonymize) pipeline (e.g. runReversePipeline in
// pipeline_integration_test.go). Production code calls Transform directly;
// tests in the external package (pipeline_test) must go through this bridge.
func ExportedTransform(r io.Reader, w io.Writer, fn TransformFn) error {
	return Transform(r, w, fn)
}

// ExportedTransformFraming exposes TransformFraming for the framing-graft tests
// (Plan 06.1-05 Task 1). Production code (RunReverse) calls it directly.
func ExportedTransformFraming(r io.Reader, w io.Writer, fn TransformFn, graft *GraftSpec) error {
	return TransformFraming(r, w, fn, graft)
}
