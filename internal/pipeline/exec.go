// Package pipeline (exec.go) provides typed subprocess wrappers for the
// git fast-export | transform | git fast-import pipeline.
//
// All subprocess invocations use exec.CommandContext(ctx, "git", args...) with
// an explicit []string argv — never via a shell interpreter — to prevent
// subprocess injection via operator-supplied upstream URLs (T-02-05).
//
// Dependency note: golang.org/x/sync/errgroup is imported here to promote the
// module to a direct dependency. The errgroup.Group type is used by the pipeline
// runner in plan 02-05 to orchestrate the three subprocess goroutines.
package pipeline

import (
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"golang.org/x/sync/errgroup"
)

// _ keeps golang.org/x/sync as a direct dependency (used by RunPipeline in
// plan 02-05). The errgroup.Group is the primary error-collection primitive
// for the three-stage goroutine chain.
var _ *errgroup.Group

// defaultPreReceiveHookExecPath is the LAST-RESORT binary path for the
// pre-receive hook, used only if os.Executable() fails (it cannot for a normal
// binary on Linux). It must NOT be the production default: git runs the hook via
// its "#!/bin/sh" shebang, so at that point /proc/self/exe resolves to the SHELL
// (busybox on the alpine runtime), NOT the gateway binary — `exec /proc/self/exe
// push-hook` then dies with "exe: applet not found" (busybox reads argv[0]'s
// basename "exe" as an applet name). See preReceiveHookExecPath.
const defaultPreReceiveHookExecPath = "/proc/self/exe"

// hookExecPathEnv is an OPTIONAL override for the binary the pre-receive hook
// execs. The Plan 04-07 gateway integration tests set it to the test binary's
// absolute path so the hook re-enters the test binary's TestMain, which
// dispatches the push-hook subcommand. When unset, preReceiveHookExecPath
// resolves the gateway's own executable via os.Executable().
const hookExecPathEnv = "LETHE_HOOK_EXEC_PATH"

// preReceiveHookExecPath returns the binary path the pre-receive hook should
// exec: the LETHE_HOOK_EXEC_PATH override when set, else the gateway's own
// resolved executable (os.Executable()).
//
// It must resolve to the ABSOLUTE path of the gateway binary, never the literal
// "/proc/self/exe": the hook script carries a "#!/bin/sh" shebang, so when git
// runs it the running process is the shell and /proc/self/exe points at the
// shell (busybox on alpine), making `exec /proc/self/exe push-hook` fail with
// "exe: applet not found". os.Executable() returns the gateway binary's own
// path, which the hook subprocess can exec directly regardless of the shell.
func preReceiveHookExecPath() string {
	if p := os.Getenv(hookExecPathEnv); p != "" {
		return p
	}
	if exe, err := os.Executable(); err == nil && exe != "" {
		return exe
	}
	return defaultPreReceiveHookExecPath
}

// gitVersionRE captures the leading major.minor pair from a `git version
// X.Y.Z[suffix]` line. It mirrors config.gitVersionRE's shape but intentionally
// matches only major.minor (the granularity the --signed-commits gate needs).
var gitVersionRE = regexp.MustCompile(`^git version (\d+)\.(\d+)`)

// parseSignedCommitsSupported is the PURE string -> bool parse behind
// signedCommitsSupported. It takes the raw `git version` output and reports
// whether the runtime git is recent enough to accept `--signed-commits=strip`
// (introduced in git 2.50.0, June 2025): true iff major > 2 || (major == 2 &&
// minor >= 50).
//
// FAIL SAFE: any empty/malformed input, a missing minor component, or a
// non-numeric field returns false (treated as unsupported -> the flag is
// omitted). A detection glitch can therefore only make Lethe MORE conservative
// (drop the flag), never re-introduce the unknown-option exit 129 (T-w9h-02).
// It is factored out as a pure func so the version matrix can be table-tested
// without spawning git.
func parseSignedCommitsSupported(versionOutput string) bool {
	m := gitVersionRE.FindStringSubmatch(strings.TrimSpace(versionOutput))
	if m == nil {
		return false
	}
	major, err := strconv.Atoi(m[1])
	if err != nil {
		return false
	}
	minor, err := strconv.Atoi(m[2])
	if err != nil {
		return false
	}
	return major > 2 || (major == 2 && minor >= 50)
}

// signedCommitsSupported runs `git version` and reports whether the runtime git
// accepts `--signed-commits=strip` (git >= 2.50). git is invoked as the bare
// "git" binary from PATH via exec.CommandContext — never through a shell
// (T-02-05), consistent with the rest of this file.
//
// FAIL SAFE: on ANY exec error or empty/unparseable output it returns false
// (the flag is omitted), so a detection failure can never re-introduce exit 129
// on the alpine 3.21 runtime (git 2.47.3). It returns a bool and never
// propagates an error — a swallowed detection failure IS the intended
// conservative outcome (T-w9h-01 / T-w9h-02).
func signedCommitsSupported(ctx context.Context) bool {
	out, err := exec.CommandContext(ctx, "git", "version").Output()
	if err != nil {
		return false
	}
	return parseSignedCommitsSupported(string(out))
}

// fastExportArgs returns the git fast-export argv slice for running inside a
// bare repository directory.
//
// The base slice always includes:
//
//	fast-export --all --reencode=no --signed-tags=strip
//	--tag-of-filtered-object=rewrite --mark-tags --use-done-feature
//	--export-marks=<exportMarksPath>
//
// --signed-commits=strip is appended (right after --signed-tags=strip) ONLY when
// signedCommitsSupported is true, i.e. the runtime git is >= 2.50 (git 2.50.0+,
// June 2025 — the version that introduced the option). On older git the option
// does not exist; fast-export there never re-emits commit signatures (gpgsig)
// anyway, so omitting the flag is behaviorally equivalent to the "strip" intent
// (04-CONTEXT.md). Passing it unconditionally on git < 2.50 produced a `usage:`
// dump / exit 129 -> a 502 on every clone (the bug this gate fixes).
//
// --signed-tags=strip stays UNCONDITIONAL: it predates every git version Lethe
// runs on.
//
// Pitfall 3 mitigation: fast-export has no --import-marks-if-exists variant.
// Passing --import-marks on a non-existent file causes exit 128. Therefore
// --import-marks is added only when os.Stat(exportMarksPath) succeeds —
// i.e., on incremental runs after the marks file has been written.
func fastExportArgs(exportMarksPath string, signedCommitsSupported bool) []string {
	args := []string{
		"fast-export",
		"--all",
		"--reencode=no",
		"--signed-tags=strip",
	}
	// --signed-commits=strip exists only on git >= 2.50; emit it conditionally so
	// the older alpine 3.21 runtime (git 2.47.3) does not reject an unknown option.
	if signedCommitsSupported {
		args = append(args, "--signed-commits=strip")
	}
	args = append(args,
		"--tag-of-filtered-object=rewrite",
		"--mark-tags",
		"--use-done-feature",
		"--export-marks="+exportMarksPath,
	)
	// Conditionally add --import-marks only if the marks file already exists.
	// fast-export has no --import-marks-if-exists; missing file → exit 128.
	if _, err := os.Stat(exportMarksPath); err == nil {
		args = append(args, "--import-marks="+exportMarksPath)
	}
	return args
}

// fastImportArgs returns the git fast-import argv slice for running inside a
// bare repository directory.
//
// Unlike fast-export, fast-import supports --import-marks-if-exists which is
// safe when the marks file does not yet exist (first run), so we use it
// unconditionally. The marks file doubles as the export side so fast-import
// persists its object-mark mapping for the next incremental run.
//
// --force is required because the anonymized repo (bare.git) doubles as the
// upstream mirror after ensureBareMirror clones into it. After anonymization,
// every commit SHA changes (content rewriting changes the hash) so refs/heads/*
// move to commits that do not descend from the mirrored originals. Without
// --force, fast-import refuses to update refs with "new tip does not contain
// old tip". Using --force is safe here because the bare.git is a private
// Lethe-owned cache — it has no other writers. (RESEARCH.md Pattern 2 omitted
// this flag; added here as Rule 1 bug-fix during 02-07 integration testing.)
func fastImportArgs(importMarksPath string) []string {
	return []string{
		"fast-import",
		"--import-marks-if-exists=" + importMarksPath,
		"--export-marks=" + importMarksPath,
		"--force",
		"--quiet",
		"--done",
	}
}

// gitInitBareArgs returns the git init --bare argv.
func gitInitBareArgs(path string) []string {
	return []string{"init", "--bare", path}
}

// gitFetchArgs returns the git fetch argv for an incremental upstream update.
// The upstream URL is configured via git remote add origin <upstream> at clone
// time and does NOT appear in subsequent fetch args — keeping the URL out of
// process-level log capture and away from argv arrays on repeated calls.
func gitFetchArgs() []string {
	return []string{"fetch", "--prune", "origin"}
}

// GitCloneMirrorArgs returns the git clone --bare --mirror argv for the
// first-run initialisation of the upstream mirror.
// The upstream URL is passed as a positional argument (not through a shell)
// so that special characters in the URL cannot trigger shell expansion (T-02-05).
//
// GitCloneMirrorArgs is exported so internal/gateway/shadow.go can build a
// bare-mirror argv for shadow.git lazy init (Plan 04-04, RESEARCH § Pitfall E).
func GitCloneMirrorArgs(upstream, dest string) []string {
	return []string{"clone", "--bare", "--mirror", upstream, dest}
}

// UpstreamAuth carries the per-repo upstream authentication the gateway resolved
// (Phase 15 — Upstream Auth). Type mirrors tenancy.UpstreamAuthType ("public" /
// "token"); Credential is the DECRYPTED credential (an HTTPS PAT for "token").
//
// The ZERO VALUE (empty Type, nil Credential) is the public, unchanged path:
// credentialConfigFlags returns no flags and the clone/fetch argv is
// byte-identical to the pre-Phase-15 path. This lets every existing caller pass
// a zero UpstreamAuth without changing behavior.
//
// Security (D-04): Credential is secret material. It is injected into git via a
// TRANSIENT `-c http.<base>.extraHeader` flag — NEVER concatenated into the
// upstream URL, NEVER written to the persisted git remote (so a later `git
// fetch` cannot re-read it), and NEVER logged (the clone/fetch runner redacts
// the credential-bearing `-c` flag from any error message).
type UpstreamAuth struct {
	Type       string
	Credential []byte
}

// authTypeToken is the upstream-auth type string that triggers credential
// injection. It mirrors tenancy.UpstreamAuthToken; duplicated as a local
// constant so internal/pipeline does not import internal/tenancy.
const authTypeToken = "token"

// credentialConfigFlags returns the transient git `-c` flags that authenticate
// the clone/fetch to a token-auth HTTPS upstream WITHOUT persisting the
// credential to the repo's git config.
//
// For a "token" auth with a non-empty credential it emits a single pair:
//
//	-c http.<base>.extraHeader=Authorization: Basic <base64(":" + token)>
//
// HTTP Basic with an empty username and the token as the password is the
// portable PAT form accepted by GitHub/GitLab/Gitea/Bitbucket over HTTPS. The
// header is scoped to <base> — the scheme://host prefix of the upstream — so it
// is only ever sent to that host (git's http.<url>.* matching). For any other
// auth type, or a nil/empty credential, it returns nil (no flags, public path).
//
// The credential never appears in the upstream URL positional argument and is
// never written via `git remote add`; this flag lives only on the single
// process invocation.
func credentialConfigFlags(upstream string, auth UpstreamAuth) []string {
	if auth.Type != authTypeToken || len(auth.Credential) == 0 {
		return nil
	}
	base := httpConfigBase(upstream)
	if base == "" {
		return nil
	}
	header := "Authorization: Basic " + base64.StdEncoding.EncodeToString(append([]byte(":"), auth.Credential...))
	return []string{"-c", "http." + base + ".extraHeader=" + header}
}

// httpConfigBase returns the scheme://host base used to scope the per-host
// http.<base>.extraHeader config. It returns "" for a non-HTTPS or unparseable
// upstream (credential injection is HTTPS-only, D-01) so a malformed URL can
// never produce a mis-scoped header.
func httpConfigBase(upstream string) string {
	u, err := url.Parse(upstream)
	if err != nil || u.Scheme != "https" || u.Host == "" {
		return ""
	}
	return u.Scheme + "://" + u.Host
}

// credentialUnusableForUpstream reports whether a token credential supplied for
// `upstream` CANNOT be injected and the operation must therefore fail closed
// (WR-03). Credential injection is HTTPS-only (httpConfigBase yields a base only
// for https://). It returns true for network transports where a credential is
// meaningful but cannot be carried — http:// (insecure), ssh://, and scp-style
// (user@host:path) remotes — i.e. exactly the misconfigurations where silently
// fetching anonymously would drop the credential.
//
// It returns FALSE (do not fail) for:
//   - https:// upstreams (the credential is injected normally), and
//   - local file:// upstreams (a non-network transport where a credential is
//     inapplicable; the fetch proceeds without one).
func credentialUnusableForUpstream(upstream string) bool {
	if httpConfigBase(upstream) != "" {
		// A usable HTTPS base — the credential is injected, never dropped.
		return false
	}
	u, err := url.Parse(upstream)
	if err == nil && u.Scheme == "file" {
		// Local mirror; no network auth applies. Fetch as-is.
		return false
	}
	// Anything else with a credential supplied is a non-HTTPS network transport
	// (http, ssh, scp-style, or an unparseable URL) — fail closed.
	return true
}

// gitCloneMirrorArgsWithCred builds the clone --bare --mirror argv with any
// credential `-c` flags PREPENDED before the `clone` subcommand
// (git -c key=val clone ...). With a zero UpstreamAuth it is byte-identical to
// GitCloneMirrorArgs(upstream, dest).
func gitCloneMirrorArgsWithCred(upstream, dest string, auth UpstreamAuth) []string {
	flags := credentialConfigFlags(upstream, auth)
	if len(flags) == 0 {
		return GitCloneMirrorArgs(upstream, dest)
	}
	args := make([]string, 0, len(flags)+5)
	args = append(args, flags...)
	args = append(args, GitCloneMirrorArgs(upstream, dest)...)
	return args
}

// gitFetchArgsWithCred builds the incremental `fetch --prune origin` argv with
// any credential `-c` flags PREPENDED. The persisted remote URL holds no
// credential (it was never written), so the transient flag must be re-applied
// on every fetch. With a zero UpstreamAuth it is byte-identical to gitFetchArgs().
//
// The upstream is needed only to compute the per-host http.<base> scope — the
// fetch itself still targets the `origin` remote configured at clone time.
func gitFetchArgsWithCred(upstream string, auth UpstreamAuth) []string {
	flags := credentialConfigFlags(upstream, auth)
	if len(flags) == 0 {
		return gitFetchArgs()
	}
	args := make([]string, 0, len(flags)+3)
	args = append(args, flags...)
	args = append(args, gitFetchArgs()...)
	return args
}

// redactCredentialArgs returns a copy of args with any
// `http.*.extraHeader=Authorization: ...` value replaced by a fixed redaction
// marker, so the credential never reaches a log line or error message. The
// `-c` flag and the config KEY are preserved (operators still see that an
// extraHeader was set); only the secret VALUE is masked.
func redactCredentialArgs(args []string) []string {
	out := make([]string, len(args))
	for i, a := range args {
		if idx := strings.Index(a, ".extraHeader="); idx != -1 {
			out[i] = a[:idx+len(".extraHeader=")] + "[REDACTED]"
			continue
		}
		out[i] = a
	}
	return out
}

// runGitRedacted runs git with the given args in dir, identically to
// RunGitCommand, EXCEPT that on a non-zero exit the credential-bearing
// extraHeader value is redacted from the error message (the real args are still
// passed to the subprocess unmodified). Used by the clone/fetch path so a
// token never appears in a shipped log line (D-04 / T-15-11).
func runGitRedacted(ctx context.Context, dir string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	if dir != "" {
		cmd.Dir = dir
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("pipeline: git %v: %w\nstderr: %s", redactCredentialArgs(args), err, stderr.String())
	}
	return stdout.Bytes(), nil
}

// pushFastExportArgs returns the git fast-export argv for the PUSH direction —
// the symmetric reverse of fastExportArgs (clone direction).
//
// The base slice always includes:
//
//	fast-export --reencode=no --signed-tags=strip
//	--tag-of-filtered-object=rewrite --mark-tags --use-done-feature
//	--export-marks=<exportMarksPath>
//
// --signed-commits=strip is appended (right after --signed-tags=strip) ONLY when
// signedCommitsSupported is true (runtime git >= 2.50) — the identical gate the
// clone direction applies. --signed-tags=strip stays unconditional.
//
// Differences from fastExportArgs (clone direction):
//
//   - Pitfall C (04-RESEARCH §"Push-direction Marks Pitfalls"): NO --all. When
//     the pre-receive hook fires, the bare.git refs have NOT yet been updated to
//     the new tips; --all would emit the stale pre-push refs. The caller passes
//     explicit positive + negative revs (the (oldrev, newrev) tuples the hook
//     receives on stdin) so fast-export walks only the new commits.
//
//   - Pitfall 1 (Phase 2 RESEARCH §"Pitfall 1"): the caller supplies a
//     push-direction marks path (push-export-marks.txt) that is DISTINCT from the
//     clone-direction export-marks.txt. This helper does not know the filename —
//     it only honours the exists-or-skip contract on whatever path it is given.
//
//   - Pitfall 3 (Phase 2 RESEARCH §"Pitfall 3"): fast-export has no
//     --import-marks-if-exists; passing --import-marks on a missing file causes
//     exit 128. Therefore --import-marks is appended ONLY when os.Stat succeeds —
//     replicated verbatim from the clone-direction exists-or-skip block.
//
//   - Pitfall D (04-RESEARCH §"Push-direction Marks Pitfalls"): signed-tag /
//     signed-commit stripping applies to the push direction too. --signed-tags=strip
//     is always emitted; --signed-commits=strip only on git >= 2.50 (the option
//     did not exist before, and pre-2.50 fast-export never re-emits gpgsig, so
//     omitting it strips the same way). Full signature-preservation is deferred
//     to v2 per 04-CONTEXT.md.
//
// Landmine 5 (04-RESEARCH §"Failure Modes"): all-deletes edge case. When
// positiveRevs is empty, fast-export with zero refs errors ("Unsupported
// command"). This helper does NOT defend against that — the CALLER
// (Runner.RunReverse) MUST skip invoking fast-export entirely when positiveRevs
// is empty and let the push handler perform the delete-only push directly via
// GitPushArgs.
func pushFastExportArgs(exportMarksPath string, positiveRevs, negativeRevs []string, signedCommitsSupported bool) []string {
	args := []string{
		"fast-export",
		"--reencode=no",
		"--signed-tags=strip",
	}
	// --signed-commits=strip exists only on git >= 2.50; gate it identically to
	// the clone direction so the older runtime does not reject an unknown option.
	if signedCommitsSupported {
		args = append(args, "--signed-commits=strip")
	}
	args = append(args,
		"--tag-of-filtered-object=rewrite",
		"--mark-tags",
		"--use-done-feature",
		"--export-marks="+exportMarksPath,
	)
	// Pitfall 3: conditionally add --import-marks only if the marks file already
	// exists. fast-export has no --import-marks-if-exists; missing file → exit 128.
	if _, err := os.Stat(exportMarksPath); err == nil {
		args = append(args, "--import-marks="+exportMarksPath)
	}
	args = append(args, positiveRevs...)
	if len(negativeRevs) > 0 {
		args = append(args, "--not")
		args = append(args, negativeRevs...)
	}
	return args
}

// pushFastImportArgs returns the git fast-import argv for the PUSH direction.
//
// The returned slice shape is identical to fastImportArgs (clone direction); the
// only difference is the documented use case: this helper writes into the
// shadow.git bare repo (the deanonymized staging repo from which Lethe pushes
// upstream), whereas fastImportArgs writes into the read-side bare.git. It is
// re-declared rather than shared so the push-direction marks path is grep-friendly
// at every call site and the documentation can cite the push-direction contract.
//
// --import-marks-if-exists is safe on a missing file (unlike fast-export); --force
// is required because deanonymization rewrites every commit SHA, so the new tips
// do not descend from the shadow.git's existing refs (same reasoning as
// fastImportArgs).
func pushFastImportArgs(importMarksPath string) []string {
	return []string{
		"fast-import",
		"--import-marks-if-exists=" + importMarksPath,
		"--export-marks=" + importMarksPath,
		"--force",
		"--quiet",
		"--done",
	}
}

// GitPushArgs builds the argv for `git push --atomic <remote> <refspecs...>`.
//
// Landmine 3 (04-RESEARCH §"Failure Modes"): --atomic is mandatory so that
// multi-ref pushes either all succeed or all fail at the upstream — matching the
// developer's mental model of git push semantics. Modern upstreams (GitHub,
// GitLab, Gitea, gitolite, gerrit) all support --atomic.
//
// T-02-05 / T-04-04: remote and each refspec are positional argv elements. There
// is no shell expansion and no string concatenation of the upstream URL — the
// argv is consumed by exec.CommandContext("git", args...) directly.
//
// GitPushArgs is exported so internal/gateway/shadow.go can build the
// per-ref push argv for pushUpstream (Plan 04-04, RESEARCH § Pitfall E).
func GitPushArgs(remote string, refspecs []string) []string {
	args := []string{"push", "--atomic", remote}
	args = append(args, refspecs...)
	return args
}

// GitPushArgsWithCred builds the `git push --atomic` argv with any credential
// `-c` flags PREPENDED before the push subcommand (git -c key=val push ...),
// symmetric with gitCloneMirrorArgsWithCred on the clone direction. The persisted
// remote URL holds no credential (D-04), so the transient extraHeader flag is
// what authenticates the push-back to a token-auth upstream (Phase 15). With a
// zero UpstreamAuth it is byte-identical to GitPushArgs(remote, refspecs).
//
// GitPushArgsWithCred is exported so internal/gateway/shadow.go's pushUpstream
// can authenticate the reverse-push symmetrically with the clone/fetch path.
func GitPushArgsWithCred(remote string, refspecs []string, auth UpstreamAuth) []string {
	flags := credentialConfigFlags(remote, auth)
	if len(flags) == 0 {
		return GitPushArgs(remote, refspecs)
	}
	args := make([]string, 0, len(flags)+len(refspecs)+3)
	args = append(args, flags...)
	args = append(args, GitPushArgs(remote, refspecs)...)
	return args
}

// GitLsRemoteArgsWithCred builds the `git ls-remote <remote> <refname>` argv
// with any credential `-c` flags PREPENDED (the gitCloneMirrorArgsWithCred /
// GitPushArgsWithCred symmetry). A zero UpstreamAuth yields the plain
// ls-remote argv. Exported for internal/gateway's held-push force-replay
// probe (WR-07): before force-replaying a held push, the gateway reads the
// upstream's CURRENT ref tip and compares it against the hold-time
// expectation, with the same transient-credential discipline as the push.
func GitLsRemoteArgsWithCred(remote, refname string, auth UpstreamAuth) []string {
	flags := credentialConfigFlags(remote, auth)
	args := make([]string, 0, len(flags)+3)
	args = append(args, flags...)
	args = append(args, "ls-remote", remote, refname)
	return args
}

// installPreReceiveHook writes a fixed 2-line pre-receive hook stub into
// <bareDir>/hooks/pre-receive (mode 0755), creating <bareDir>/hooks/ if missing.
//
// Landmine 6 (04-RESEARCH §"Failure Modes"): the hook must exist as soon as the
// bare.git is created so any push that arrives is intercepted by Lethe. Runner.Run
// installs it at the end of its success path.
//
// D-03 Trigger Mechanism A (04-RESEARCH §"D-03 Trigger Mechanism"): the hook execs
// the Lethe binary itself via /proc/self/exe with the push-hook subcommand,
// connecting to the per-push Unix socket named by $LETHE_PUSH_SOCKET. git's
// receive-pack runs the hook as a child process; a non-zero exit aborts the ref
// update natively (this is the atomicity gate that makes RunReverse's lack of
// os.RemoveAll(parent) safe).
//
// T-04-05: the script content is generated entirely from a constant string
// literal — no user-controlled bytes are interpolated. Mode 0755 matches the
// default permission git uses for sample hooks.
func installPreReceiveHook(bareDir string) error {
	hooksDir := filepath.Join(bareDir, "hooks")
	if err := os.MkdirAll(hooksDir, 0755); err != nil {
		return fmt.Errorf("pipeline: install pre-receive hook: %w", err)
	}
	script := fmt.Sprintf("#!/bin/sh\nexec %s push-hook --socket=\"$LETHE_PUSH_SOCKET\"\n", preReceiveHookExecPath())
	if err := os.WriteFile(filepath.Join(hooksDir, "pre-receive"), []byte(script), 0755); err != nil {
		return fmt.Errorf("pipeline: install pre-receive hook: %w", err)
	}
	return nil
}

// enableHTTPReceivePack runs `git config http.receivepack true` inside bareDir so
// that git-http-backend serves the receive-pack (push) service for this repo.
//
// 04-RESEARCH §"Receive-pack CGI Wiring": there is NO GIT_HTTP_RECEIVE_PACK_ALL
// environment variable (that name does not exist in git). Per-repo
// http.receivepack=true is the only mechanism to enable smart-HTTP push on a bare
// repo served by git-http-backend.
func enableHTTPReceivePack(ctx context.Context, bareDir string) error {
	if _, err := RunGitCommand(ctx, bareDir, "config", "http.receivepack", "true"); err != nil {
		return fmt.Errorf("pipeline: enable http.receivepack: %w", err)
	}
	return nil
}

// RunGitCommand runs git with the given args in dir and returns stdout bytes.
// If dir is empty, the command inherits the process working directory.
//
// On non-zero exit the error message includes the captured stderr output so
// operators can diagnose failures without needing to re-run the command
// interactively.
//
// T-02-05: exec.CommandContext with an explicit []string argv — never via
// a shell interpreter or any other shell-expansion code path.
//
// RunGitCommand is exported so internal/gateway/shadow.go can run the
// shadow.git lazy-init clone and merge-base/rev-parse force-detection
// subprocesses (Plan 04-04, RESEARCH § Pitfall E).
func RunGitCommand(ctx context.Context, dir string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	if dir != "" {
		cmd.Dir = dir
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("pipeline: git %v: %w\nstderr: %s", args, err, stderr.String())
	}
	return stdout.Bytes(), nil
}

// initBareRepo creates the directory at path (mode 0700) and runs
// git init --bare inside it.
//
// Used for the anonymized destination bare repo. The upstream mirror is
// managed by ensureBareMirror (git clone --mirror), not by initBareRepo.
func initBareRepo(ctx context.Context, path string) error {
	if err := os.MkdirAll(path, 0700); err != nil {
		return fmt.Errorf("pipeline: mkdir bare: %w", err)
	}
	if _, err := RunGitCommand(ctx, "", gitInitBareArgs(path)...); err != nil {
		return fmt.Errorf("pipeline: init bare repo: %w", err)
	}
	return nil
}

// ensureBareMirror ensures a bare mirror of upstream exists at repoDir.
//
// First run (repoDir/objects/ does not exist): creates the parent directory
// with mode 0700 and runs git clone --bare --mirror.
//
// Subsequent runs: runs git fetch --prune origin inside repoDir to bring the
// mirror up to date.
//
// auth is the per-repo upstream authentication (Phase 15). For a token repo it
// causes a transient `-c http.<base>.extraHeader` to be prepended to BOTH the
// first-run clone and every incremental fetch — never written to the persisted
// remote, never in the upstream URL, never logged (the runner redacts it). The
// ZERO value of auth (public) leaves the clone/fetch argv byte-identical to the
// pre-Phase-15 path. The `upstream` parameter stays the CLEAN URL — the
// credential travels in `auth`, so the cache key (computed by the caller from
// the clean upstream) is unaffected.
func ensureBareMirror(ctx context.Context, repoDir, upstream string, auth UpstreamAuth) error {
	// Fail closed: a token repo whose upstream is a NETWORK transport that is not
	// HTTPS cannot have its credential injected (injection is HTTPS-only, D-01).
	// Refusing here is correct — silently fetching anonymously over http:// or
	// ssh:// would drop the decrypted credential and surface an opaque git auth
	// error far from the misconfiguration (WR-03). A local file:// upstream is a
	// non-network transport where a credential is inapplicable, so it is NOT
	// rejected (it is fetched as-is). The error names only the upstream URL,
	// never the credential bytes.
	if auth.Type == authTypeToken && len(auth.Credential) > 0 && credentialUnusableForUpstream(upstream) {
		return fmt.Errorf("pipeline: token-auth upstream %q is not a usable HTTPS URL; credential cannot be injected", upstream)
	}
	objectsDir := repoDir + "/objects"
	if _, err := os.Stat(objectsDir); os.IsNotExist(err) {
		// First run: clone the upstream as a bare mirror. Create the parent
		// directory first. strings.LastIndex returns -1 when repoDir has no slash
		// (a bare relative name with no parent to create); a slash at index 0
		// (an absolute "/bare.git") yields parent "/" which MkdirAll handles.
		if idx := strings.LastIndex(repoDir, "/"); idx == 0 {
			// Parent is the filesystem root; nothing to create.
		} else if idx > 0 {
			if err := os.MkdirAll(repoDir[:idx], 0700); err != nil {
				return fmt.Errorf("pipeline: mkdir mirror parent: %w", err)
			}
		}
		if _, err := runGitRedacted(ctx, "", gitCloneMirrorArgsWithCred(upstream, repoDir, auth)...); err != nil {
			return fmt.Errorf("pipeline: clone mirror: %w", err)
		}
		return nil
	}
	// Incremental: fetch new refs from upstream, re-applying the transient
	// credential flag (the persisted remote holds no credential).
	if _, err := runGitRedacted(ctx, repoDir, gitFetchArgsWithCred(upstream, auth)...); err != nil {
		return fmt.Errorf("pipeline: fetch mirror: %w", err)
	}
	return nil
}
