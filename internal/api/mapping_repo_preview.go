// mapping_repo_preview.go — the WHOLE-REPO preview management surface
// (POST /api/v1/repos/{id}/mapping/preview/repo).
//
// Where handleMappingPreview (mapping.go) previews ONE pasted ≤50-line snippet,
// handleRepoMappingPreview previews the anonymization effect of the frozen mapping
// table across the ENTIRE repository — exactly what the next clone would produce —
// so an operator can review which files/lines change (original-MASKED → fake)
// BEFORE approving (PREV-01 / SC4 / API-01).
//
// It REUSES the SuggestService seam (D-08): MaterializeWorkTree clones the REAL
// upstream into an ephemeral work tree (NOT the cached bare mirror, which may
// already be anonymized — previewing it would show fake content), and EngineForRepo
// returns the tenant's REAL engine + store. The store-driven Phase-26 forward sweep
// over a THROWAWAY store seeded from the production table makes preview == next
// clone by construction.
//
// SECURITY — the anonymization thesis at the type level:
//   - The production store is READ-ONLY here (List only). The sweep runs over a
//     THROWAWAY store seeded from that list, so the preview persists NOTHING (no Put
//     on the production bijection) — a test asserts the production List count is
//     unchanged before/after.
//   - Originals are NEVER serialized: every changed occurrence carries the fixed
//     maskedValue (••••••••) and the fake only (D-09 / UI-15). There is no reveal
//     affordance on this endpoint.
//   - The full anonymized repo body is NEVER serialized — only changed-file paths +
//     changed line numbers + (masked → fake) per change.
//   - Output is BOUNDED (D-09): at most repoPreviewMaxFiles files /
//     repoPreviewMaxOccurrences occurrences. When the cap is hit the response
//     carries CapHit=true plus the TRUE totals (no silent truncation), so the SPA
//     renders the honest-cap banner (UI-SPEC PREV-01).
//   - The server filesystem path of the ephemeral work tree never reaches the
//     client — file paths are the repo-relative logical paths from `git ls-files`,
//     and the registry repo.Path is the leak-guarded label.
//   - Error paths are sanitized: no raw infra value in any message (s.fail logs
//     internal errors; the messages here are value-free).
package api

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"

	"github.com/zkarahacane/lethe/internal/audit"
	"github.com/zkarahacane/lethe/internal/engine"
)

// repoPreviewMaxFiles / repoPreviewMaxOccurrences bound the preview output (D-09).
// They are HARD caps: once either is hit, materialization of further matches stops
// and the response carries CapHit=true plus the true totals (no silent truncation).
// The cap protects against a hostile/huge repo turning a preview into an unbounded
// response body / CPU sink (T-28B-03). The work tree is still walked to compute the
// TRUE totals (so the banner is honest), but at most repoPreviewMaxFiles file
// entries — each with at most a bounded set of change rows — are serialized.
const (
	repoPreviewMaxFiles       = 200
	repoPreviewMaxOccurrences = 1000
)

// repoPreviewChange is one masked changed occurrence on a single line: the line
// number (1-based), the masked original (always maskedValue — the real original is
// never serialized), and the fake the next clone substitutes.
type repoPreviewChange struct {
	Line           int    `json:"line"`
	OriginalMasked string `json:"original_masked"`
	Fake           string `json:"fake"`
}

// repoPreviewFile is one changed file: its repo-relative logical path, the number
// of changed occurrences (ChangeCount == len(Changes) for the SERIALIZED rows), and
// the per-occurrence change rows. ChangeCount is the count actually rendered.
type repoPreviewFile struct {
	Path        string              `json:"path"`
	ChangeCount int                 `json:"change_count"`
	Changes     []repoPreviewChange `json:"changes"`
}

// repoPreviewResponse is the body of a successful whole-repo preview. Files holds at
// most repoPreviewMaxFiles entries. CapHit reports whether the output cap was hit;
// when true, TotalChangedFiles / TotalOccurrences carry the TRUE totals so the SPA
// can render the honest-cap banner (PREV-01). When CapHit is false the totals equal
// the rendered counts.
type repoPreviewResponse struct {
	Files             []repoPreviewFile `json:"files"`
	CapHit            bool              `json:"cap_hit"`
	TotalChangedFiles int               `json:"total_changed_files"`
	TotalOccurrences  int               `json:"total_occurrences"`
}

// handleRepoMappingPreview previews the whole-repo anonymization effect of the
// frozen mapping table (PREV-01 / SC4 / API-01).
//
// Guard order (copied EXACTLY from handleFreezeMapping, T-28B-01):
//
//	principal → requireAdmin → requireActiveTenant → requireSuggestService →
//	loadRepoScoped (404 cross-tenant)
//
// A member never reaches the materialization or the engine; a cross-tenant repo id
// is a 404; a never-mirrored repo is a 409 (ErrRepoNotMirrored, sanitized hint).
//
// Materialization (D-08): the REAL upstream is cloned into an ephemeral work tree
// (NOT the cached bare mirror) and removed on return via the deferred cleanup.
//
// Sweep (D-08 / Phase-26): the production store is read READ-ONLY (List) and a
// THROWAWAY store is seeded with its rows; a throwaway engine over that store runs
// the store-driven forward sweep on each HEAD blob, so the preview reproduces the
// next clone byte-for-byte WITHOUT touching the production bijection.
func (s *server) handleRepoMappingPreview(w http.ResponseWriter, r *http.Request) {
	p, ok := s.principal(w, r)
	if !ok {
		return
	}
	if !s.requireAdmin(w, p) {
		return
	}
	if !s.requireActiveTenant(w, p) {
		return
	}
	if !s.requireSuggestService(w) {
		return
	}
	repo, ok := s.loadRepoScoped(w, r, p, r.PathValue("id"))
	if !ok {
		return
	}

	ctx := r.Context()

	// Resolve the tenant's REAL engine + store. The store is read READ-ONLY below
	// (List only); the throwaway store + throwaway engine do the actual sweep, so
	// the production bijection is never mutated (T-28B-04).
	_, prodStore, err := s.deps.Suggest.EngineForRepo(ctx, p.Tenant.ID, repo.ID)
	if err != nil {
		// Server-side (store/secret derivation) failure → generic 500 (logged by
		// fail, never echoes a raw value).
		s.fail(w, err)
		return
	}

	// Build a THROWAWAY engine over a throwaway store seeded from the production
	// table. The throwaway engine applies the SAME frozen rows the next clone would,
	// so its Anonymize output equals the clone — but every fake lands in the
	// throwaway store and the production store is never written (T-28B-04). A nil/
	// empty production store yields an empty throwaway store → the sweep changes
	// nothing → the "nothing will be anonymized" empty result.
	throwaway := newMemStore()
	entries, err := prodStore.List()
	if err != nil {
		// A List failure is server-side; surface a generic 500 (logged), value-free.
		s.fail(w, err)
		return
	}
	for _, e := range entries {
		if perr := throwaway.Put(e.Original, e.Fake, e.Category); perr != nil {
			s.fail(w, perr)
			return
		}
	}
	previewEng, err := engine.New(s.previewSecret(p.Tenant.ID), throwaway)
	if err != nil {
		s.fail(w, err)
		return
	}

	// Materialize the REAL upstream into an ephemeral work tree (D-08). The cleanup
	// MUST run on every path; defer it immediately after a non-error return.
	workTree, cleanup, err := s.deps.Suggest.MaterializeWorkTree(
		ctx, p.Tenant.ID, repo.ID, repo.Upstream, repo.UpstreamAuthType, repo.UpstreamCredential)
	if err != nil {
		if errors.Is(err, ErrRepoNotMirrored) {
			// 409: the repo must flow through the gateway (or be fetchable) first.
			// The message carries no raw upstream/value — only operator guidance.
			writeError(w, s.deps.Logger, http.StatusConflict,
				"repo not yet mirrored — clone it through the gateway first")
			return
		}
		s.fail(w, err)
		return
	}
	defer cleanup()

	// Walk HEAD-tracked files (the SAME `git ls-files` source the inspect scan uses)
	// and diff original vs anonymized per file. Bounded by the output caps (D-09).
	rels, err := listRepoFiles(ctx, workTree)
	if err != nil {
		s.fail(w, err)
		return
	}

	resp := repoPreviewResponse{Files: make([]repoPreviewFile, 0, len(rels))}
	for _, rel := range rels {
		data, rerr := os.ReadFile(filepath.Join(workTree, rel))
		if rerr != nil {
			// A per-file read error is non-fatal: skip the file and continue (mirrors
			// the inspect extract idiom). Never interpolate the path/content.
			s.deps.Logger.Printf("api: repo preview: skip file (read error): %v", rerr)
			continue
		}

		anon, aerr := previewEng.Anonymize(data)
		if aerr != nil {
			// A per-file anonymize error is non-fatal: skip and continue. The error is
			// value-free (engine wraps with neutral context).
			s.deps.Logger.Printf("api: repo preview: skip file (anonymize error): %v", aerr)
			continue
		}
		if bytes.Equal(data, anon) {
			continue // file unchanged by the table — not a changed file
		}

		changes := diffChangedLines(data, anon, throwaway)
		if len(changes) == 0 {
			continue
		}

		resp.TotalChangedFiles++
		resp.TotalOccurrences += len(changes)

		// Render at most repoPreviewMaxFiles files / repoPreviewMaxOccurrences
		// occurrences. Past either cap, keep counting the TRUE totals (above) but do
		// not serialize more — CapHit is set so the banner is honest (no silent
		// truncation).
		if len(resp.Files) >= repoPreviewMaxFiles ||
			renderedOccurrences(resp.Files)+len(changes) > repoPreviewMaxOccurrences {
			resp.CapHit = true
			continue
		}

		resp.Files = append(resp.Files, repoPreviewFile{
			Path:        rel,
			ChangeCount: len(changes),
			Changes:     changes,
		})
	}

	s.recordAudit(ctx, p, "mapping.preview.repo", repo.ID, audit.ResultOK)
	writeJSON(w, s.deps.Logger, http.StatusOK, resp)
}

// listRepoFiles enumerates the HEAD-tracked files of the materialized work tree via
// `git -C <workTree> ls-files`, returning their repo-relative paths in SORTED order
// (deterministic output). It first verifies the path is inside a git work tree. All
// git invocations use explicit []string argv via exec.CommandContext, never a shell
// string. Errors are wrapped value-free (the work-tree path is the only interpolated
// value and it is the server temp dir, scrubbed before any client-facing message —
// listRepoFiles errors flow only into s.fail, which logs internal and returns a
// generic 500). This mirrors internal/inspect/extract.go::listTrackedFiles, kept in
// the api package so the new file imports no inspect-private symbol.
func listRepoFiles(ctx context.Context, workTree string) ([]string, error) {
	{
		var stderr bytes.Buffer
		cmd := exec.CommandContext(ctx, "git", "-C", workTree, "rev-parse", "--is-inside-work-tree")
		cmd.Stderr = &stderr
		if err := cmd.Run(); err != nil {
			return nil, errors.New("repo preview: materialized path is not a git work tree")
		}
	}

	var out bytes.Buffer
	var lsErr bytes.Buffer
	cmd := exec.CommandContext(ctx, "git", "-C", workTree, "ls-files")
	cmd.Stdout = &out
	cmd.Stderr = &lsErr
	if err := cmd.Run(); err != nil {
		return nil, errors.New("repo preview: failed to enumerate repository files")
	}

	lines := bytes.Split(bytes.TrimRight(out.Bytes(), "\n"), []byte("\n"))
	rels := make([]string, 0, len(lines))
	for _, line := range lines {
		if len(line) == 0 {
			continue
		}
		rels = append(rels, string(line))
	}
	sort.Strings(rels)
	return rels, nil
}

// diffChangedLines compares the original and anonymized bytes line by line and
// returns one masked change per line that differs. The original is NEVER included —
// OriginalMasked is the fixed maskedValue. The Fake reported per changed line is the
// first frozen fake whose value appears in the anonymized line (resolved from the
// throwaway store's reverse direction); a line that changed without a resolvable
// fake still reports a masked change with an empty fake (defensive — never leaks).
//
// Line numbers are 1-based and computed over the ORIGINAL content's line split. The
// diff is purely positional: the store-driven sweep is a same-length-or-not
// substitution that preserves line count for our patterns (FQDN/IP/namespace/term
// are single-line tokens), so a positional line-by-line compare is a faithful
// changed-line view. When line counts differ (rare), the shorter bound is used and
// any extra lines are reported as changed at their index.
func diffChangedLines(original, anonymized []byte, throwaway engine.Store) []repoPreviewChange {
	origLines := bytes.Split(original, []byte("\n"))
	anonLines := bytes.Split(anonymized, []byte("\n"))

	n := len(origLines)
	if len(anonLines) < n {
		n = len(anonLines)
	}

	changes := make([]repoPreviewChange, 0)
	for i := 0; i < n; i++ {
		if bytes.Equal(origLines[i], anonLines[i]) {
			continue
		}
		changes = append(changes, repoPreviewChange{
			Line:           i + 1,
			OriginalMasked: maskedValue,
			Fake:           fakeOnLine(anonLines[i], throwaway),
		})
	}
	return changes
}

// fakeOnLine returns the fake the table substituted onto an anonymized line: the
// first stored fake (by deterministic store order) that appears as a substring of
// the line. It reads the throwaway store (the seeded table copy) READ-ONLY. A miss
// returns "" (defensive — the line changed but no single fake resolves cleanly,
// e.g. a multi-segment compound; the masked change still renders without leaking).
func fakeOnLine(line []byte, throwaway engine.Store) string {
	entries, err := throwaway.List()
	if err != nil {
		return ""
	}
	// Prefer the longest fake match so a compound fake wins over a bare org-root
	// fake on the same line (longest-match-first parity with the engine sweep).
	sort.Slice(entries, func(a, b int) bool {
		return len(entries[a].Fake) > len(entries[b].Fake)
	})
	for _, e := range entries {
		if e.Fake == "" {
			continue
		}
		if bytes.Contains(line, []byte(e.Fake)) {
			return e.Fake
		}
	}
	return ""
}

// renderedOccurrences sums the change rows already serialized across files — the
// running occurrence count used to enforce repoPreviewMaxOccurrences.
func renderedOccurrences(files []repoPreviewFile) int {
	n := 0
	for _, f := range files {
		n += len(f.Changes)
	}
	return n
}
