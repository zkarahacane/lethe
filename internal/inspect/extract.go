// Package inspect — extract.go
//
// extractOccurrences walks HEAD-tracked files of a git work tree via
// `git ls-files` and calls engine.Detect on each text file, collecting
// one occurrence per detected identifier tagged with its source file path.
//
// Design decisions:
//
//   - HEAD fidelity: git ls-files respects HEAD-tracked files only. Using
//     filepath.WalkDir would scan untracked files (build artifacts, vendor
//     directories, local experiments) — RESEARCH Pitfall 6 / Alternatives.
//
//   - Hard-error on non-repo paths: If the supplied path is not a git work
//     tree, extractOccurrences returns an error immediately. A fallback to
//     WalkDir would silently scan an unintended directory tree, which is worse
//     than a clear error.
//
//   - Binary skip: engine.Detect returns (nil, nil) for binary content
//     (any NUL byte, ENG-05 gate). We do NOT re-implement this gate —
//     we delegate entirely to Detect so the two paths stay in sync.
//
//   - Per-file read errors: a single unreadable file logs a warning to stderr
//     and the walk continues.
//     One bad file must not abort the whole scan (T-06.2-09).
//
//   - No raw infra values in errors: error messages use <redacted> or opaque
//     context strings — never the raw identifier value (T-06.2-10).
//
//   - Command injection prevention: every git invocation uses explicit []string
//     argv via exec.CommandContext — never a shell string (T-06.2-08).
package inspect

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"

	"github.com/zkarahacane/lethe/internal/engine"
)

// occurrence is an engine.Occurrence enriched with the path of the source
// file it was found in. The File field is relative to the repo root as
// returned by git ls-files.
//
// provenance (Phase-28 / D-01) carries the harvest-stage structural origin of a
// code-mode candidate (provImport / provPackage / provEndpoint) or provNone for
// an engine.Detect occurrence and every non-code emit site. It lives HERE, on the
// inspect-local wrapper — NEVER on engine.Occurrence (detect.go stays
// provenance-free; it is hot-path-adjacent). filterOccurrences consults it to
// KEEP ecosystem/import-derived paths (Task 3). The field is always well-defined:
// every emit site sets it explicitly, so a zero value is an intentional provNone,
// never undefined garbage.
type occurrence struct {
	engine.Occurrence
	File       string
	provenance string
}

// extractOccurrences enumerates all HEAD-tracked files in repoPath via
// `git ls-files`, runs eng.Detect on each text file, and returns a flat
// slice of occurrences each carrying the source file path.
//
// Non-repo guard: if repoPath is not a git work tree, extractOccurrences
// returns an error of the form "inspect: <path> is not a git work tree: …".
//
// Binary files (engine.Detect returns nil) are skipped silently.
//
// ignoreGlobs is an optional set of gitignore/glob-ish patterns (see ignore.go).
// Any HEAD-tracked file whose repo-relative path matches one of these patterns
// is skipped BEFORE eng.Detect is called — it contributes zero occurrences.
// A nil/empty slice disables all filtering (full back-compat). This is the
// analysis-time half of the letheignore feature: it lets the operator exclude
// vendored deps, lockfiles, Dockerfiles, and generated code from the scan.
//
// Per-file read errors are logged to stderr and the walk continues; the
// caller receives all occurrences collected before the error.
// listTrackedFiles enumerates the HEAD-tracked files of a git work tree via
// `git -C <repoPath> ls-files`, returning their repo-relative paths in SORTED
// order. It first verifies repoPath is inside a git work tree (hard-error
// otherwise — see package-level doc). All git invocations use explicit []string
// argv via exec.CommandContext, never a shell string (T-06.2-08).
//
// The deterministic sort is load-bearing for the additive harvest stage
// (harvestCandidates): iterating files in a stable order makes first-seen
// category resolution deterministic (CONTEXT risk — the spike prototype hit a
// map-order bug). extractOccurrences shares this lister so both the engine.Detect
// path and the harvest path walk the identical file set in the identical order.
func listTrackedFiles(ctx context.Context, repoPath string) ([]string, error) {
	// Guard: verify repoPath is inside a git work tree before enumerating.
	{
		var stderr bytes.Buffer
		cmd := exec.CommandContext(ctx, "git", "-C", repoPath, "rev-parse", "--is-inside-work-tree")
		cmd.Stderr = &stderr
		if err := cmd.Run(); err != nil {
			return nil, fmt.Errorf("inspect: %s is not a git work tree: %w", repoPath, err)
		}
	}

	// Enumerate HEAD-tracked files via `git -C <repoPath> ls-files`.
	var lsOut bytes.Buffer
	var lsErr bytes.Buffer
	{
		cmd := exec.CommandContext(ctx, "git", "-C", repoPath, "ls-files")
		cmd.Stdout = &lsOut
		cmd.Stderr = &lsErr
		if err := cmd.Run(); err != nil {
			return nil, fmt.Errorf("inspect: git ls-files: %w\nstderr: %s", err, lsErr.String())
		}
	}

	// Parse the line-delimited output (one relative path per line).
	lines := bytes.Split(bytes.TrimRight(lsOut.Bytes(), "\n"), []byte("\n"))
	out := make([]string, 0, len(lines))
	for _, line := range lines {
		if len(line) == 0 {
			continue
		}
		out = append(out, string(line))
	}
	sort.Strings(out)
	return out, nil
}

func extractOccurrences(ctx context.Context, repoPath string, eng *engine.Engine, ignoreGlobs []string) ([]occurrence, error) {
	rels, err := listTrackedFiles(ctx, repoPath)
	if err != nil {
		return nil, err
	}

	var occs []occurrence
	for _, relPath := range rels {
		// IgnoreGlobs gate: skip files matching an operator-supplied ignore
		// pattern BEFORE reading/detecting (letheignore analysis-time filter).
		// Matching uses the repo-relative, slash-separated path as produced by
		// git ls-files; the matcher handles `**`, basename-vs-path, and classes.
		if matchesAnyIgnoreGlob(relPath, ignoreGlobs) {
			continue
		}

		absPath := filepath.Join(repoPath, relPath)

		data, err := os.ReadFile(absPath)
		if err != nil {
			// Per-file read error: warn and continue (T-06.2-09 / input.go idiom).
			// Never interpolate the file content or any infra value.
			fmt.Fprintf(os.Stderr, "inspect: skip <file>: read error: %v\n", err)
			continue
		}

		detected, err := eng.Detect(data)
		if err != nil {
			// Detection error on a specific file: warn and continue.
			fmt.Fprintf(os.Stderr, "inspect: skip <file>: detect error: %v\n", err)
			continue
		}
		// detected is nil for binary files — engine.Detect's ENG-05 gate.
		for _, det := range detected {
			occs = append(occs, occurrence{
				Occurrence: det,
				File:       relPath,
			})
		}
	}

	return occs, nil
}
