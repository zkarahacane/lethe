// Package pipeline (runner.go) implements the Runner type that executes the
// git fast-export → Transform → git fast-import chain. It is the integration
// point for Plans 02-01 (config), 02-02 (cache.Runner interface), 02-03
// (stream parser + exec wrappers), and 02-04 (test helpers).
//
// Runner executes the git fast-export → Transform → git fast-import chain.
//
// Invariants:
//  1. On success: <repoDir>/HEAD exists, git fsck reports no error: lines,
//     and both marks files persist for the next incremental run.
//  2. On error: filepath.Dir(repoDir) (the per-upstream parent dir) is
//     removed atomically in a SINGLE os.RemoveAll syscall. Bare repo,
//     both marks files, and any sidecars vanish together. Next call
//     rebuilds from scratch (T-02-04). Matches Cache.Invalidate semantics.
//  3. engine.Anonymize is the only place blob/message content is touched;
//     binary blobs pass through unchanged via the engine's NUL gate (ENG-05).
//  4. Subprocess argv is always exec.CommandContext("git", args...) — no
//     shell expansion of upstream URLs (T-02-05; enforced in exec.go).
//
// D-06 vs RESEARCH deviation note (informational):
//
//	CONTEXT.md D-06 mentions marks.txt (singular). However, git fast-export
//	and git fast-import maintain SEPARATE marks namespaces — fast-export writes
//	export-marks.txt (source SHA-1s) and fast-import writes import-marks.txt
//	(destination SHA-1s after content rewriting). Sharing one file would cause
//	"object not found" crashes on incremental runs (RESEARCH.md Pitfall 1).
//	This file follows RESEARCH.md: two separate marks files, cleaned together
//	via the single os.RemoveAll(parent) on any error.
package pipeline

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/zkarahacane/lethe/internal/engine"
)

// gitVersionProbeTimeout bounds the one-shot `git version` capability probe run
// once per Runner at construction time. A hung git binary must not stall startup.
const gitVersionProbeTimeout = 5 * time.Second

// detectSignedCommitsSupported runs the per-Runner git-capability probe with a
// short timeout. It is fail-safe (returns false on any error/timeout), so a
// detection glitch never re-introduces the unknown-option exit 129.
func detectSignedCommitsSupported() bool {
	ctx, cancel := context.WithTimeout(context.Background(), gitVersionProbeTimeout)
	defer cancel()
	return signedCommitsSupported(ctx)
}

// StatsSink receives the per-git-operation substitution delta ONCE, on the
// success path of a clone-direction Run/RunWithAuth (Phase 17, D-06). total is the
// op's total substitution count; counts is the per-category breakdown (engine
// category name -> count). The implementer (main.go) upserts the mapping_stats row
// transactionally; a returned error is logged and SWALLOWED by the Runner — a
// stats-write failure must NEVER abort the git operation (fail-open, T-17-04).
//
// Defined here in the consumer (the Runner) per CLAUDE.md "interfaces defined by
// the consumer": the closure main.go supplies calls mapcfg.MapcfgRepo.UpsertStats,
// so the pipeline package stays free of any mapcfg/DB import.
type StatsSink func(total int64, counts map[string]int64) error

// Runner executes the fast-export → Transform → fast-import chain against a
// bare git repository. It satisfies the cache.Runner interface defined in
// internal/cache/cache.go (consumer-defined per CLAUDE.md).
//
// Production code: the plain Runner holds only the engine field and is
// byte-identical to the pre-Phase-17 form. The OPTIONAL Phase-17 counting fields
// (counter, sink) are set ONLY by NewCountingRunner; when both are nil the
// clone-direction Transform uses r.eng.Anonymize directly and no stats are
// written — the existing single-tenant + no-stats paths are unchanged. Test
// injection of store errors is still performed via the erroringStore wrapper in
// runner_test.go.
type Runner struct {
	eng *engine.Engine

	// counter wraps eng with a per-category substitution counter; when non-nil the
	// clone-direction Transform uses counter.Anonymize (which delegates to
	// eng.Anonymize) so the op's substitutions are tallied. sink receives the
	// accumulated delta ONCE on the success path, after which counter is Reset.
	counter *CountingEngine
	sink    StatsSink

	// signedCommitsSupported records, once per Runner, whether the runtime git
	// accepts `--signed-commits=strip` (git >= 2.50). Probed in the constructor via
	// a short-timeout `git version` call and threaded into both fast-export argv
	// builders so the flag is emitted only on a git that understands it. This is
	// per-Runner instance state (NOT a mutable package global; CLAUDE.md). Fail-safe
	// false on any detection failure -> the flag is omitted -> no exit 129.
	signedCommitsSupported bool
}

// NewRunner constructs a Runner backed by eng.
//
// Panics when eng is nil — a nil engine is a programmer error (the caller
// must have a non-nil engine ready at construction time; there is no valid
// deferred-init scenario for the engine dependency).
func NewRunner(eng *engine.Engine) *Runner {
	if eng == nil {
		panic("pipeline: nil engine")
	}
	return &Runner{eng: eng, signedCommitsSupported: detectSignedCommitsSupported()}
}

// NewCountingRunner constructs a Runner that tallies per-category substitution
// counts across a clone-direction git operation and reports them to sink ONCE on
// the success path (Phase 17, D-06). It wraps eng in a CountingEngine so the
// Transform stage counts via the read-only Detect pre-pass while Anonymize does
// the real substitution.
//
// A nil sink is permitted and degrades to a counting-but-not-reporting Runner
// (still byte-identical anonymization); a nil engine panics (mirrors NewRunner).
// The push direction (RunReverse) is unaffected — it deanonymizes and writes no
// stats (a push mints no new mappings; D-12).
func NewCountingRunner(eng *engine.Engine, sink StatsSink) *Runner {
	if eng == nil {
		panic("pipeline: nil engine")
	}
	return &Runner{
		eng:                    eng,
		counter:                NewCountingEngine(eng),
		sink:                   sink,
		signedCommitsSupported: detectSignedCommitsSupported(),
	}
}

// Run executes the pipeline for the given repoDir (the path where the
// anonymized bare repo lives, e.g. <parent>/bare.git) pulling from upstream.
//
// The caller is responsible for ensuring that repoDir's parent directory
// exists before calling Run (the cache layer does this via os.MkdirAll in
// cache.Cache.Get).
//
// Error handling contract (T-02-04):
//
//   - On any g.Wait() error or post-success fsck error, the ENTIRE parent
//     directory (filepath.Dir(repoDir)) is removed in a SINGLE os.RemoveAll
//     syscall. This is the atomic unit: bare repo + export-marks.txt +
//     import-marks.txt + any sidecars (upstream.url, pipeline.lock) all
//     disappear together. A SIGKILL between sub-removals is impossible
//     because there are no sub-removals — only one RemoveAll.
//
//   - The next call to Run will trigger a full rebuild from scratch.
//
// Marks file paths (per cache layout in 02-RESEARCH.md Pattern 4):
//
//	exportMarksPath = filepath.Join(parent, "export-marks.txt")
//	importMarksPath = filepath.Join(parent, "import-marks.txt")
//
// These live in the per-upstream sha256 directory alongside bare.git,
// consistent with the Cache.MarksDir() contract in cache.Cache.
func (r *Runner) Run(ctx context.Context, repoDir string, upstream string) error {
	// Public path: the zero UpstreamAuth keeps clone/fetch byte-identical to the
	// pre-Phase-15 behavior. RunWithAuth carries a token credential when the
	// gateway threads one down (Phase 15).
	return r.run(ctx, repoDir, upstream, UpstreamAuth{})
}

// RunWithAuth is Run with an explicit per-repo upstream authentication (Phase
// 15). For a token auth it injects the decrypted credential transiently into the
// first-run clone and every incremental fetch via a `-c http.<base>.extraHeader`
// flag — off the persisted remote, out of the cache key (which the CALLER
// computes from the clean `upstream`), and out of any log line. An empty authType
// (the public path) is exactly Run.
//
// The auth is taken as plain SCALARS (authType string + decrypted credential
// bytes) rather than an UpstreamAuth struct so the consumer-defined cache
// authRunner interface (internal/cache/cache.go) is satisfied WITHOUT the cache
// package importing internal/pipeline — the same scalar-boundary discipline the
// RunReverse/realParent passthrough uses. The scalars are reassembled into the
// internal UpstreamAuth here, at the pipeline boundary that owns the injection.
func (r *Runner) RunWithAuth(ctx context.Context, repoDir string, upstream string, authType string, credential []byte) error {
	return r.run(ctx, repoDir, upstream, UpstreamAuth{Type: authType, Credential: credential})
}

func (r *Runner) run(ctx context.Context, repoDir string, upstream string, auth UpstreamAuth) error {
	parent := filepath.Dir(repoDir)
	exportMarksPath := filepath.Join(parent, "export-marks.txt")
	importMarksPath := filepath.Join(parent, "import-marks.txt")

	// Step 1: git clone --bare --mirror (first run) or git fetch --prune (incremental).
	// ensureBareMirror checks for repoDir/objects to decide which path to take.
	// auth (zero = public) controls transient credential injection; the cache
	// key is computed by the caller from the CLEAN upstream, never from auth.
	if err := ensureBareMirror(ctx, repoDir, upstream, auth); err != nil {
		return fmt.Errorf("pipeline: fetch: %w", err)
	}

	// Step 2: Three-goroutine fast-export → Transform → fast-import chain.
	//
	// pipe1 carries the raw fast-export stream → transformer goroutine.
	// pipe2 carries the transformed stream → fast-import subprocess stdin.
	pr1, pw1 := io.Pipe()
	pr2, pw2 := io.Pipe()

	g, gctx := errgroup.WithContext(ctx)

	// Stage A: git fast-export
	// Writes the fast-export stream to pw1 (transformer goroutine reads pr1).
	// Pitfall 3 mitigation (RESEARCH.md): fastExportArgs conditionally adds
	// --import-marks only when export-marks.txt exists (no --import-marks-if-exists
	// on fast-export; missing file → exit 128).
	g.Go(func() error {
		defer pw1.Close()
		args := fastExportArgs(exportMarksPath, r.signedCommitsSupported)
		cmd := exec.CommandContext(gctx, "git", args...)
		cmd.Dir = repoDir
		cmd.Stdout = pw1
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		if err := cmd.Run(); err != nil {
			werr := fmt.Errorf("pipeline: fast-export: %w\nstderr: %s", err, stderr.String())
			pw1.CloseWithError(werr)
			return werr
		}
		return nil
	})

	// Stage B: Transformer goroutine
	// Reads pr1 (fast-export output), applies engine.Anonymize to every data
	// section, writes transformed stream to pw2 (fast-import stdin).
	//
	// Binary blobs pass through unchanged via the engine's NUL-byte gate (ENG-05);
	// engine.MaxInputSize = 50 MiB bounds memory per data section (T-02-03).
	//
	// NOTE: r.eng.Anonymize is called directly here. There is NO indirection
	// through a settable fn field or method. Test injection is performed by
	// constructing a Runner with a modified *engine.Engine whose Store returns
	// errors — see erroringStore in runner_test.go (plan constraint: production
	// code is pristine).
	g.Go(func() error {
		defer pw2.Close()
		defer pr1.Close()
		// Phase 17: when a counter is wired (NewCountingRunner) the Transform fn is
		// the CountingEngine's Anonymize (delegates to r.eng.Anonymize, tallies the
		// op's per-category substitutions); otherwise it is r.eng.Anonymize directly,
		// byte-identical to the pre-Phase-17 path.
		fn := r.eng.Anonymize
		if r.counter != nil {
			fn = r.counter.Anonymize
		}
		if err := Transform(pr1, pw2, fn); err != nil {
			werr := fmt.Errorf("pipeline: transformer: %w", err)
			pw2.CloseWithError(werr)
			return werr
		}
		return nil
	})

	// Stage C: git fast-import
	// Reads transformed stream from pr2 and writes objects into the bare repo.
	// --quiet is MANDATORY for the io.Pipe no-deadlock guarantee: without it,
	// fast-import writes progress to stdout which, with Stdout unset, goes to
	// /dev/null — but the real risk is --quiet prevents fast-import from writing
	// to its own stdout pipe, avoiding any circular data dependency (RESEARCH.md).
	// --done causes fast-import to fail loudly on truncated stream (anti-pattern
	// note in RESEARCH.md: without --done a crash in the transformer is silent).
	g.Go(func() error {
		defer pr2.Close()
		args := fastImportArgs(importMarksPath)
		cmd := exec.CommandContext(gctx, "git", args...)
		cmd.Dir = repoDir
		cmd.Stdin = pr2
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		if err := cmd.Run(); err != nil {
			return fmt.Errorf("pipeline: fast-import: %w\nstderr: %s", err, stderr.String())
		}
		return nil
	})

	// Step 3: Wait for all three goroutines and handle error.
	if err := g.Wait(); err != nil {
		// ATOMIC: single syscall removes bare.git + export-marks.txt + import-marks.txt
		// + any sidecars (upstream.url, pipeline.lock) written by the cache layer.
		// A SIGKILL between sub-removals is impossible because there is only ONE
		// syscall. Matches Cache.Invalidate semantics in 02-02. (T-02-04)
		_ = os.RemoveAll(parent)
		return err // already wrapped by the failing goroutine
	}

	// Step 4: Post-success fsck gate (defense-in-depth, SC-1 correctness guard).
	// "Zero errors" per RESEARCH.md Open Question 4 NOTE = exit code 0 AND no
	// lines starting with "error:". "dangling blob" / "notice:" are informational
	// and do NOT fail this gate.
	out, err := RunGitCommand(ctx, repoDir, "fsck", "--no-progress")
	if err != nil {
		// ATOMIC: same single-syscall cleanup as the g.Wait error path.
		_ = os.RemoveAll(parent)
		return fmt.Errorf("pipeline: fsck: %w", err)
	}
	for _, line := range bytes.Split(out, []byte("\n")) {
		if bytes.HasPrefix(line, []byte("error:")) {
			// ATOMIC: single syscall removes the whole parent directory.
			_ = os.RemoveAll(parent)
			return fmt.Errorf("pipeline: fsck reported error line: %s", line)
		}
	}

	// Phase 4 Landmine 6: install pre-receive hook and enable http.receivepack=true
	// at the end of the success path so any bare.git the read path creates is
	// immediately push-ready. Failures trigger the same T-02-04 atomic
	// single-os.RemoveAll(parent) discipline used by the g.Wait and fsck paths.
	if err := installPreReceiveHook(repoDir); err != nil {
		_ = os.RemoveAll(parent)
		return fmt.Errorf("pipeline: install pre-receive hook: %w", err)
	}
	if err := enableHTTPReceivePack(ctx, repoDir); err != nil {
		_ = os.RemoveAll(parent)
		return fmt.Errorf("pipeline: enable http.receivepack: %w", err)
	}

	// Phase 17 (D-06): the git operation succeeded — report the accumulated
	// per-category substitution delta to the sink ONCE, then reset for the next op.
	// This is the ONLY place the once-per-op stats write fires (the success path,
	// AFTER fsck + hook install), so a failed/cleaned-up refresh writes no stats.
	// The sink upserts mapping_stats transactionally; a sink error is fail-open —
	// logged elsewhere and SWALLOWED here so a stats-write failure NEVER aborts the
	// completed git operation (T-17-04). Reset runs unconditionally so an error does
	// not double-count the same delta into the next op.
	if r.counter != nil {
		total, counts := r.counter.Snapshot()
		if r.sink != nil {
			_ = r.sink(total, counts)
		}
		r.counter.Reset()
	}

	return nil
}

// RunReverse executes the PUSH-direction pipeline: the symmetric reverse of Run.
// It runs git fast-export (from srcBareDir, the anonymized read-side bare.git) →
// Transform(engine.Deanonymize) → git fast-import (into dstBareDir, the
// deanonymized shadow.git staging repo) with the SAME three-goroutine errgroup +
// io.Pipe topology as Run (D-01).
//
// positiveRevs are the new ref tips the push wants to land (the newrev values the
// pre-receive hook receives); negativeRevs are the corresponding oldrev values so
// fast-export walks only the new commits. --all is deliberately NOT used (Pitfall
// C): when the hook fires the bare.git refs have not been updated, so --all would
// emit the stale pre-push refs.
//
// Three behavioral diffs vs Run (D-01):
//
//  1. cmd.Dir swaps: fast-export runs in srcBareDir, fast-import runs in dstBareDir
//     (Run uses repoDir for both).
//  2. Transform's fn-arg is r.eng.Deanonymize, not r.eng.Anonymize (D-12:
//     Deanonymize is store-read-only and never mints new mappings).
//  3. NO os.RemoveAll(parent) on error. Mechanism A's hook-exit gate provides
//     atomicity natively — if the pre-receive hook exits non-zero the bare.git
//     refs never update — so RunReverse must NOT nuke the read-side bare.git. The
//     push handler (internal/gateway/push.go, Plan 04-05) owns scope-narrow cleanup
//     of the push marks + shadow.git on failure.
//
// Marks files are DISTINCT from the clone-direction marks (Pitfall 1):
// push-export-marks.txt / push-import-marks.txt live in the same per-upstream
// parent dir as the clone-direction export-marks.txt / import-marks.txt.
//
// Landmine 5 (all-deletes edge): when positiveRevs is empty, fast-export with zero
// refs errors. RunReverse returns nil immediately; the push handler performs the
// delete-only push directly via GitPushArgs.
//
// F2 graft (Plan 06.1-05): when realParent is non-empty, the deanonymize
// transform is TransformFraming, which injects `from <realParent>` on the
// from-less boundary commit so the new deanonymized commit lands as a CHILD of
// real upstream history (D-02). When realParent is empty (a CREATE / new-branch
// root, or any push the handler chose not to graft) the plain Transform runs and
// a from-less boundary stays a root, which is correct for a create. The handler
// is responsible for REJECTING merge boundaries BEFORE calling RunReverse — the
// stream graft only ever re-parents the single first parent (no `merge` line is
// emitted by fast-export under `--not`, so there is nothing to graft for extra
// parents; see GraftSpec doc).
//
// realParent is a plain string (not a *GraftSpec) at this boundary so the cache
// package — which type-asserts the runner via its consumer-defined reverseRunner
// interface — does not have to import internal/pipeline.
func (r *Runner) RunReverse(ctx context.Context, srcBareDir, dstBareDir string, positiveRevs, negativeRevs []string, exportEnv []string, realParent string) error {
	// Landmine 5: all-deletes edge — no commits to deanonymize. fast-export with
	// zero refs would error; the delete-only push is the push handler's job.
	if len(positiveRevs) == 0 {
		return nil
	}

	// Pitfall 1: push-direction marks are DISTINCT from the clone-direction marks.
	parent := filepath.Dir(srcBareDir)
	pushExportMarksPath := filepath.Join(parent, "push-export-marks.txt")
	pushImportMarksPath := filepath.Join(parent, "push-import-marks.txt")

	pr1, pw1 := io.Pipe()
	pr2, pw2 := io.Pipe()

	g, gctx := errgroup.WithContext(ctx)

	// Stage A: git fast-export from the anonymized srcBareDir.
	// Pitfall C: pushFastExportArgs omits --all and takes explicit rev bounds.
	// Pitfall 3: --import-marks is added exists-or-skip inside pushFastExportArgs.
	g.Go(func() error {
		defer pw1.Close()
		args := pushFastExportArgs(pushExportMarksPath, positiveRevs, negativeRevs, r.signedCommitsSupported)
		cmd := exec.CommandContext(gctx, "git", args...)
		cmd.Dir = srcBareDir
		// When the push-quarantine object directories are supplied (the
		// pre-receive-hook case), the newly-pushed commits live in a quarantine
		// incoming dir that the inherited process env does not point at. Append
		// GIT_OBJECT_DIRECTORY + GIT_ALTERNATE_OBJECT_DIRECTORIES so fast-export
		// can resolve both the quarantined commits and the pre-existing objects.
		// An empty exportEnv leaves the subprocess on the inherited process env.
		if len(exportEnv) > 0 {
			cmd.Env = append(os.Environ(), exportEnv...)
		}
		cmd.Stdout = pw1
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		if err := cmd.Run(); err != nil {
			werr := fmt.Errorf("pipeline: push fast-export: %w\nstderr: %s", err, stderr.String())
			pw1.CloseWithError(werr)
			return werr
		}
		return nil
	})

	// Stage B: Transformer goroutine — the SINGLE engine-behavioral diff vs Run.
	// r.eng.Deanonymize (not Anonymize) maps anonymized tokens back to originals.
	// D-12 invariant: Deanonymize is store-read-only; unknown tokens pass through.
	g.Go(func() error {
		defer pw2.Close()
		defer pr1.Close()
		// F2: TransformFraming grafts `from <realParent>` on the boundary commit
		// when realParent is non-empty; with an empty realParent (graft==nil) it
		// is byte-identical to plain Transform (the CREATE / no-graft path).
		// Deanonymize is store-read-only in both cases (D-12).
		var graft *GraftSpec
		if realParent != "" {
			graft = &GraftSpec{RealParent: realParent}
		}
		if err := TransformFraming(pr1, pw2, r.eng.Deanonymize, graft); err != nil {
			werr := fmt.Errorf("pipeline: push transformer: %w", err)
			pw2.CloseWithError(werr)
			return werr
		}
		return nil
	})

	// Stage C: git fast-import into the deanonymized dstBareDir (shadow.git).
	g.Go(func() error {
		defer pr2.Close()
		args := pushFastImportArgs(pushImportMarksPath)
		cmd := exec.CommandContext(gctx, "git", args...)
		cmd.Dir = dstBareDir
		cmd.Stdin = pr2
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		if err := cmd.Run(); err != nil {
			return fmt.Errorf("pipeline: push fast-import: %w\nstderr: %s", err, stderr.String())
		}
		return nil
	})

	if err := g.Wait(); err != nil {
		// NOTE: no os.RemoveAll(parent) here — that would nuke the read-side
		// bare.git too. Mechanism A's hook-exit gate (a non-zero pre-receive hook
		// exit aborts the ref update natively) provides atomicity. The push handler
		// (internal/gateway/push.go) owns scope-narrow cleanup of push-marks +
		// shadow.git on failure (RESEARCH §"RunReverse cleanup contract is DIFFERENT").
		return err // already wrapped by the failing goroutine
	}

	// No fsck gate on the push direction — shadow.git's tree validity is the
	// upstream's concern after the subsequent git push.
	return nil
}
