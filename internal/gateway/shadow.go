// shadow.go owns the shadow.git lifecycle for the push direction (Plan 04-04).
//
// shadow.git is a per-upstream bare repo (sibling to bare.git under the
// per-upstream MarksDir) that holds the DEANONYMIZED objects produced by
// Runner.RunReverse. Lethe pushes from shadow.git to the real upstream. shadow.git
// never touches the developer's machine — only the gateway server holds it (the
// project's core invariant: the mapping must NEVER leave the gateway).
//
// Three responsibilities, consumed by the push handler (Plan 04-05a) in the call
// sequence ensureShadow → RunReverse → computeRefspecs → pushUpstream:
//
//  1. ensureShadow — D-02 lazy init: clone the bare mirror on first push, no-op
//     afterwards (subsequent commits flow IN via fast-import, not git fetch).
//  2. computeRefspecs — D-09 per-ref refspec computation incl. force detection
//     (Landmine 4), delete handling (Landmine 5), and create handling.
//  3. pushUpstream — `git push --atomic <upstream> <refspecs...>` with stderr
//     captured and classified via ClassifyPushStderr (Plan 04-03).
//
// Subprocess discipline (T-02-05 / T-04-12): every git invocation here uses an
// explicit []string argv via exec.CommandContext or pipeline.RunGitCommand — never
// a shell interpreter. The upstream URL is a positional argv element; it is never
// concatenated into a shell string and never logged verbatim (error wraps use
// shortHash).
//
// Credential discipline (D-10): the lazy-init clone runs under the gateway
// process's env + HOME so operator-installed git credentials are picked up via
// standard git mechanisms. Lethe writes ZERO credential code.
package gateway

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/zkarahacane/lethe/internal/pipeline"
)

// zeroOID is the 40-char all-zeroes object ID git uses on the pre-receive hook
// stdin to mark a ref creation (oldrev) or deletion (newrev).
const zeroOID = "0000000000000000000000000000000000000000"

// HookTuple is one (old-oid, new-oid, refname) triple as delivered on the
// pre-receive hook's stdin. Per githooks(5), receive-pack feeds the hook one
// "<old-oid> SP <new-oid> SP <refname> LF" line per ref being updated:
//   - Old == zeroOID  → ref CREATE.
//   - New == zeroOID  → ref DELETE.
//   - otherwise       → ref UPDATE (fast-forward or force).
//
// Old/New are the ANONYMIZED bare-side SHAs (the read-side bare.git is what the
// developer pushed into); computeRefspecs maps them to their deanonymized
// shadow-side counterparts via the push-direction marks files.
type HookTuple struct {
	Old     string
	New     string
	Refname string
}

// ensureShadow lazily initialises the per-upstream shadow.git bare repo and
// returns its path (<marksDir>/shadow.git). D-02: on the FIRST push it runs
// `git clone --bare --mirror <upstream> <shadowDir>`; on subsequent pushes it is
// a no-op (the existence check is os.Stat(<shadowDir>/objects)).
//
// Unlike the read-side mirror, shadow.git is NOT refreshed via git fetch — its
// commits flow IN from Runner.RunReverse's fast-import, not from upstream. So the
// only lifecycle event here is the one-time clone.
//
// D-10: the clone runs under the gateway process env+HOME so operator git
// credentials are honoured; Lethe writes no credential code.
//
// T-02-05: the upstream URL is passed as a positional argv element via
// pipeline.GitCloneMirrorArgs → exec.CommandContext; no shell expansion. Error
// wraps cite shortHash(upstream) — the raw URL never reaches a log line.
func ensureShadow(ctx context.Context, upstream, marksDir string) (string, error) {
	shadowDir := filepath.Join(marksDir, "shadow.git")
	objectsDir := filepath.Join(shadowDir, "objects")
	if _, err := os.Stat(objectsDir); err == nil {
		// Already initialised — no-op (D-02 subsequent-push path).
		return shadowDir, nil
	} else if !os.IsNotExist(err) {
		// A real stat error (permissions, etc.) — surface it.
		return "", fmt.Errorf("gateway: ensure shadow %s: stat: %w", shortHash(upstream), err)
	}
	// First push: clone the upstream as a bare mirror into shadowDir.
	if _, err := pipeline.RunGitCommand(ctx, "", pipeline.GitCloneMirrorArgs(upstream, shadowDir)...); err != nil {
		return "", fmt.Errorf("gateway: ensure shadow %s: clone mirror: %w", shortHash(upstream), err)
	}
	return shadowDir, nil
}

// introducesMergeCommit reports whether any commit the push introduces (the set
// `git rev-list <newRev> --not <oldRev>`) is a MERGE — a commit with more than
// one parent (Plan 06.1-05, RESEARCH A4 / Open Question Q1).
//
// Why a blanket merge check, not just "out-of-range merge parent" (the
// never-flatten floor, D-02): empirically (git 2.50.1, recorded in
// 06.1-05-SUMMARY.md) `git fast-export <new> --not <old>` does NOT emit a
// graftable `merge <sha>` line for a merge commit's SECOND parent under a
// `--not` boundary — EVEN WHEN that second parent IS the push's own oldRev. It
// re-snapshots the extra parent's content as fresh blobs, emits the merge with a
// SINGLE `from` (its first parent re-exported in-range), and DROPS the merge
// ref entirely, silently flattening a 2-parent merge to 1 parent. The stream
// graft only re-parents a single linear first parent and cannot recover a parent
// fast-export already dropped. So a merge anywhere in the introduced range is
// unsafe to push this phase — the handler REJECTS it here, before RunReverse,
// rather than letting it flatten (the full multi-parent merge graft is a
// deferred storage/stream feature; see SUMMARY).
//
// The detection runs inside bareDir (the anonymized read-side bare.git that
// holds the just-pushed quarantined objects). exportEnv carries git's
// push-quarantine object directories so rev-list can resolve the new commits
// (the same env RunReverse's fast-export needs). oldRev == zeroOID (a CREATE) or
// newRev == zeroOID (a DELETE) has no introduced merge to validate and yields
// (false, nil).
//
// Returns (true, nil) when the introduced range contains a merge commit (=>
// reject), (false, nil) when the range is a graftable linear first-parent chain,
// and (false, err) only on a genuine git/IO failure (fail closed at the caller).
func introducesMergeCommit(ctx context.Context, bareDir string, oldRev, newRev string, exportEnv []string) (bool, error) {
	if oldRev == zeroOID || newRev == zeroOID {
		return false, nil // CREATE/DELETE — no introduced merge to validate
	}

	// `rev-list --parents <new> --not <old>` lists every introduced commit with
	// its parents: "<commit> <parent1> <parent2> ...". A line with 3+ fields
	// (commit + ≥2 parents) is a merge commit.
	out, err := runGitWithEnv(ctx, bareDir, exportEnv, "rev-list", "--parents", newRev, "--not", oldRev)
	if err != nil {
		return false, fmt.Errorf("gateway: merge-boundary check: %w", err)
	}

	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 3 {
			// commit + 2-or-more parents → a merge commit in the pushed range.
			return true, nil
		}
	}
	return false, nil
}

// runGitWithEnv runs git in dir with the process env optionally extended by
// extraEnv (the push-quarantine object dirs). It mirrors pipeline.RunGitCommand
// but allows the caller to inject GIT_OBJECT_DIRECTORY / GIT_ALTERNATE_OBJECT_-
// DIRECTORIES so rev-list can resolve quarantined push objects. An empty
// extraEnv leaves the subprocess on the inherited process env. T-04-12: explicit
// argv, no shell.
func runGitWithEnv(ctx context.Context, dir string, extraEnv []string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	if dir != "" {
		cmd.Dir = dir
	}
	if len(extraEnv) > 0 {
		cmd.Env = append(os.Environ(), extraEnv...)
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		// LO-02: args carries full anon object SHAs (e.g. the `rev-list --parents
		// <new> --not <old>` argv) and git's stderr may echo them. This error
		// propagates into shipped operator logs (push.go merge-boundary check),
		// so reduce every full 40-hex/64-hex object id to its shortOID form before
		// formatting — the same opacity discipline CR-06 codified for the sibling
		// resolveShadowOld/computeRefspecs errors. We sanitize the rendered argv
		// and the captured stderr (the exit signal itself carries no SHA).
		return nil, fmt.Errorf("gateway: git %v: %w\nstderr: %s",
			sanitizeOIDs(fmt.Sprintf("%v", args)), err, sanitizeOIDs(stderr.String()))
	}
	return stdout.Bytes(), nil
}

// parsePushImportMarks composes the push-direction fast-export marks
// (exportMarksPath: mark → ANONYMIZED bare SHA) with the push-direction
// fast-import marks (importMarksPath: mark → DEANONYMIZED shadow SHA) into a
// single bareSHA → shadowSHA map.
//
// The mark IDs are shared between fast-export and fast-import because
// Runner.RunReverse chains them via --import-marks; joining the two files on the
// mark ID therefore yields the bare→shadow SHA correspondence computeRefspecs
// needs to translate the hook's anonymized SHAs into the deanonymized SHAs that
// actually live in shadow.git.
//
// Marks-file format (one per line): ":<mark> <sha1>" where <mark> is an integer
// and <sha1> is a 40-char hex object ID. Blank lines and lines beginning with
// '#' are skipped. The leading ':' on the mark is stripped.
//
// If EITHER file does not exist (os.IsNotExist) the function returns (nil, nil) —
// safe on the first push before any marks have been written. Malformed lines are
// skipped rather than panicking (T-04-13).
func parsePushImportMarks(exportMarksPath, importMarksPath string) (map[string]string, error) {
	exportMap, err := parseMarksFile(exportMarksPath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("gateway: parse push marks: %w", err)
	}
	importMap, err := parseMarksFile(importMarksPath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("gateway: parse push marks: %w", err)
	}
	result := make(map[string]string, len(exportMap))
	for mark, bareSHA := range exportMap {
		if shadowSHA, ok := importMap[mark]; ok {
			result[bareSHA] = shadowSHA
		}
	}
	return result, nil
}

// parseMarksFile reads a single fast-export/fast-import marks file and returns a
// mark → sha map. The os.IsNotExist error is returned unwrapped so the caller can
// distinguish "first push, no marks yet" from a genuine parse/IO failure.
func parseMarksFile(path string) (map[string]string, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err // includes os.IsNotExist — caller inspects it
	}
	defer f.Close()

	out := make(map[string]string)
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		// Expected: ":<mark> <sha1>" — split into exactly two fields.
		fields := strings.Fields(line)
		if len(fields) != 2 {
			continue // malformed line — skip, never panic (T-04-13)
		}
		mark := strings.TrimPrefix(fields[0], ":")
		out[mark] = fields[1]
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// computeRefspecs translates the pre-receive hook tuples into the per-ref refspec
// strings Lethe pushes upstream from shadow.git (D-09). It runs AFTER
// Runner.RunReverse so the push-direction marks files are populated.
//
// Return values:
//   - positiveRevs: the ANONYMIZED bare-side new SHAs the push wants to land
//     (every CREATE and UPDATE). The caller feeds these to RunReverse as the
//     fast-export positive rev bounds — but note RunReverse runs BEFORE this
//     function, so the caller derives the same revs itself; here positiveRevs is
//     returned mainly for the all-deletes detection (Landmine 5: nil ⇒ caller
//     skips RunReverse).
//   - negativeRevs: the corresponding bare-side OLD SHAs for UPDATE tuples.
//   - refspecs: one entry per tuple, in tuple order:
//   - DELETE  (New == zeroOID): ":<refname>".
//   - CREATE  (Old == zeroOID): "<shadowNew>:<refname>" (no force — nothing to
//     overwrite).
//   - UPDATE: "<shadowNew>:<refname>" if the new tip descends from the old tip
//     (fast-forward), else "+<shadowNew>:<refname>" (force — Landmine 4).
//
// Force detection (Landmine 4): `git merge-base --is-ancestor <shadowOld>
// <shadowNew>` is run inside shadowDir. Exit 0 ⇒ fast-forward (no prefix); a
// non-zero EXIT (exec.ExitError) ⇒ force ('+'). Any OTHER error (git missing, IO,
// etc.) is propagated — there is NO silent fallback to fast-forward (T-04-15).
//
// shadowDir is needed both for merge-base and for the rev-parse fallback used
// when the OLD SHA of an UPDATE is absent from the current marks set (e.g. it was
// committed by a prior push and already lives in shadow.git).
func computeRefspecs(ctx context.Context, shadowDir, exportMarksPath, importMarksPath string, hookTuples []HookTuple) (positiveRevs, negativeRevs, refspecs []string, err error) {
	markMap, err := parsePushImportMarks(exportMarksPath, importMarksPath)
	if err != nil {
		return nil, nil, nil, err
	}

	for _, t := range hookTuples {
		switch {
		case t.New == zeroOID:
			// DELETE — no rev bounds, no marks lookup.
			refspecs = append(refspecs, ":"+t.Refname)

		case t.Old == zeroOID:
			// CREATE — positive rev only; no force on a create.
			positiveRevs = append(positiveRevs, t.New)
			shadowNew, ok := markMap[t.New]
			if !ok || shadowNew == "" {
				// CR-06: shorten the anon new SHA in the log-facing message; the
				// full t.New is still used as the markMap key above.
				return nil, nil, nil, fmt.Errorf(
					"gateway: compute refspecs: deanonymized SHA missing for new=%s ref=%s",
					shortOID(t.New), t.Refname)
			}
			refspecs = append(refspecs, shadowNew+":"+t.Refname)

		default:
			// UPDATE — positive + negative rev bounds; force detection.
			positiveRevs = append(positiveRevs, t.New)
			negativeRevs = append(negativeRevs, t.Old)

			shadowNew, ok := markMap[t.New]
			if !ok || shadowNew == "" {
				// CR-06: shorten the anon new SHA in the log-facing message; the
				// full t.New is still used as the markMap key above.
				return nil, nil, nil, fmt.Errorf(
					"gateway: compute refspecs: deanonymized SHA missing for new=%s ref=%s",
					shortOID(t.New), t.Refname)
			}

			shadowOld, err := resolveShadowOld(ctx, shadowDir, markMap, t.Old)
			if err != nil {
				return nil, nil, nil, err
			}

			force, err := isForceUpdate(ctx, shadowDir, shadowOld, shadowNew)
			if err != nil {
				return nil, nil, nil, err
			}
			if force {
				refspecs = append(refspecs, "+"+shadowNew+":"+t.Refname)
			} else {
				refspecs = append(refspecs, shadowNew+":"+t.Refname)
			}
		}
	}
	return positiveRevs, negativeRevs, refspecs, nil
}

// resolveShadowOld returns the deanonymized shadow-side SHA for the UPDATE's old
// tip. It first consults markMap; if the old SHA is absent (committed by a prior
// push, already in shadow.git), it falls back to `git rev-parse <bareOld>` inside
// shadowDir. If both fail the error is propagated.
func resolveShadowOld(ctx context.Context, shadowDir string, markMap map[string]string, bareOld string) (string, error) {
	if shadowOld, ok := markMap[bareOld]; ok && shadowOld != "" {
		return shadowOld, nil
	}
	out, err := pipeline.RunGitCommand(ctx, shadowDir, "rev-parse", bareOld)
	if err != nil {
		// CR-06: reduce the anon old SHA to its 7-char opaque short form before
		// wrapping. The raw bareOld is a full anonymized object SHA; emitting it
		// verbatim into a wrapped error leaks it into shipped operator logs,
		// violating the package's documented shortHash/opaque log discipline
		// (push.go header). The full bareOld is still passed to git rev-parse
		// above — only the error-facing string is shortened.
		//
		// We deliberately do NOT %w-wrap the raw RunGitCommand error here:
		// RunGitCommand bakes the FULL bareOld into its own error string (the
		// `git [rev-parse <bareOld>]` argv and git's stderr both echo the full
		// SHA), so propagating that chain into the logged error would re-leak the
		// very value shortOID exists to hide (T-06.1-08-02). We surface the exit
		// signal opaquely instead — the failure is logged at push.go via %v with
		// no full SHA. (No caller inspects this error via errors.Is/As; it is a
		// log-only diagnostic.)
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			return "", fmt.Errorf("gateway: compute refspecs: resolve old SHA %s: git rev-parse failed (%s)", shortOID(bareOld), exitErr.ProcessState.String())
		}
		return "", fmt.Errorf("gateway: compute refspecs: resolve old SHA %s: git rev-parse failed", shortOID(bareOld))
	}
	return strings.TrimSpace(string(out)), nil
}

// isForceUpdate runs `git merge-base --is-ancestor <shadowOld> <shadowNew>` inside
// shadowDir (Landmine 4). git's documented contract:
//   - exit 0     → shadowOld IS an ancestor of shadowNew → fast-forward → NOT force.
//   - exit 1     → not an ancestor → force.
//   - other exit / non-exit error → genuine failure, propagated (T-04-15: no
//     silent fast-forward fallback).
func isForceUpdate(ctx context.Context, shadowDir, shadowOld, shadowNew string) (bool, error) {
	_, err := pipeline.RunGitCommand(ctx, shadowDir, "merge-base", "--is-ancestor", shadowOld, shadowNew)
	if err == nil {
		return false, nil // ancestor → fast-forward
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		// A clean non-zero exit means "not an ancestor" → force update.
		return true, nil
	}
	// Any other error (git missing, IO, context cancelled) is real.
	return false, fmt.Errorf("gateway: compute refspecs: merge-base: %w", err)
}

// pushUpstream runs `git push --atomic <upstream> <refspecs...>` from inside
// shadowDir, captures stderr, and classifies the outcome via ClassifyPushStderr
// (Plan 04-03). It returns the verdict plus the raw run error so the push handler
// can both report the fixed-vocabulary line to the client (MAP-05) and log the
// failure.
//
// Landmine 3: --atomic (supplied by pipeline.GitPushArgs) makes a multi-ref push
// all-or-nothing at the upstream. stdout is discarded — git push prints nothing
// on success. T-04-12: the upstream URL is a positional argv element; no shell.
//
// Phase 15 (reverse-push auth): for a token-auth upstream the decrypted
// credential is injected as a transient `-c http.<base>.extraHeader` flag,
// symmetric with the clone/fetch direction — NEVER concatenated into the URL or
// persisted. A zero (public) UpstreamAuth leaves the argv byte-identical to the
// pre-Phase-15 plain GitPushArgs path.
func pushUpstream(ctx context.Context, shadowDir, upstream string, refspecs []string, auth upstreamAuth) (PushVerdict, error) {
	args := pipeline.GitPushArgsWithCred(upstream, refspecs, pipeline.UpstreamAuth{Type: auth.Type, Credential: auth.Credential})
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = shadowDir
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	cmd.Stdout = io.Discard
	runErr := cmd.Run()
	return ClassifyPushStderr(stderr.Bytes(), runErr), runErr
}
