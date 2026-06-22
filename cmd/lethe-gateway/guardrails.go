// guardrails.go — Phase 06.1 Plan 06.1-06 custom-term pre-flight (D-07, SC-4).
//
// scanCustomTermGuardrails validates the operator's merged custom terms
// (PatternSet.CustomTerms, assembled by mergePatterns in plan 06.1-04) against
// the cloned bare repo BEFORE the terms are handed to the engine, so a
// literal-term mask never silently compiles a broken anonymized clone. It is a
// startup / first-clone PRE-FLIGHT — it runs once over the bare-repo content,
// not in the per-blob hot path.
//
// Three guardrails (06.1-RESEARCH §"D-07 guardrails — text-level only"):
//
//   - F3 path/package/module segment → REFUSE + log. Content-only masking
//     rewrites import strings, go.mod's `module` line, and `package` clauses
//     but NOT directory names (paths are opaque in the stream, stream.go:20-22).
//     Masking a term that is also a directory / package / module-path segment
//     desyncs imports from directories and the clone fails to build
//     (`found packages humour and prometheus`). The term is dropped.
//
//   - F4 `func Example<Type>()` testing coupling → AUTO-EXTEND the mask. Go's
//     testing framework requires `func Example<Ident>()` to name a real
//     identifier. Word-boundary masking rewrites the type `Collector`→`Thing`
//     but NOT the glued `ExampleCollector` (no word boundary) → `go test` fails
//     to compile. When a configured term equals the captured `<Ident>`, the
//     glued `Example<Ident>` (and any `Example<Ident>_suffix`) function name is
//     ADDED to the term set so boundary masking rewrites it consistently. F4
//     never refuses; it only repairs.
//
//   - F5 external-dependency shared selector → REFUSE + log. A term that
//     appears as `alias.Term` where `alias` resolves (via the file's
//     text-parsed import block) to a module path that is NOT the repo's own
//     go.mod module collides with an external, unmasked symbol. Masking the
//     bare local selector but not the external package desyncs the build
//     (`undefined: dto.Shoulder`). The term is dropped.
//
// HARD CONSTRAINT (CLAUDE.md anti-goal — "On ne parse PAS les AST"): every
// detector is a TEXT/PATTERN heuristic — `git ls-tree -r` for the tree plus
// `regexp`/`strings`/`bufio` scans over blob content. This file imports NO Go
// AST / parser / token / types machinery from the standard library. The per-term
// regexes are built with regexp.QuoteMeta(term) so a crafted term cannot inject
// regex metacharacters (T-06.1-06-DoS), and refusal logs carry only opaque
// signals — the offending import path, directory segment, or external
// module/alias — NEVER the raw blob content of a scanned file (T-06.1-06-ID).
package main

import (
	"bufio"
	"context"
	"fmt"
	"log"
	"os/exec"
	"regexp"
	"sort"
	"strings"
)

// termRefusal records a custom term dropped by an F3 or F5 guardrail. Signal is
// an OPAQUE reference to the colliding artifact (an import path, a directory
// segment, or an external module/alias) — never the raw content of a scanned
// blob (T-06.1-06-ID).
type termRefusal struct {
	Term   string // the operator term that was dropped
	Reason string // "path-segment" (F3) or "external-selector" (F5)
	Signal string // opaque collision reference (import path / dir / module)
}

// exampleFuncRe extracts the coupled identifier from a Go Example function
// declaration (F4). Capture group 1 is the coupled type (`Collector` from
// `func ExampleCollector(`); capture group 2 is the optional `_suffix`
// (`grouping` from `func ExampleRegistry_grouping(`). Confirmed by the Phase 6
// experiment: extracted Collector, Registry (from Registry_grouping), Client
// (from Client_Do). 06.1-RESEARCH line 354.
var exampleFuncRe = regexp.MustCompile(`(?m)^func\s+Example([A-Z][A-Za-z0-9]*)(_[A-Za-z0-9]+)?\s*\(`)

// importLineRe extracts an alias and a quoted module path from a single import
// spec, with or without an explicit alias. It matches the body of a single-line
// `import "path"` / `import alias "path"` and each line inside an
// `import ( ... )` block (F5 import-block text-parse). Group 1 = optional alias
// token; group 2 = the quoted module path. This is a heuristic text parse — NOT
// an AST walk (CLAUDE.md anti-goal).
var importLineRe = regexp.MustCompile(`^\s*(?:(_|\.|[A-Za-z_][A-Za-z0-9_]*)\s+)?"([^"]+)"`)

// scanCustomTermGuardrails runs the F3/F4/F5 text-level pre-flight over terms
// against the cloned bare repo at bareRepoDir. repoModulePath is the repo's own
// go.mod module path (used by F5 to distinguish repo-local selectors from
// external ones); when empty it is read text-level from the bare repo's go.mod.
//
// Returns:
//   - kept: surviving terms (those that passed F3 and F5), plus the F4
//     auto-extended glued Example* names for surviving terms, sorted+deduped.
//   - refusals: one termRefusal per F3/F5-dropped term, each also logged.
//   - err: a wrapped error if the read-only git scan of the repo fails (the
//     scan never panics on a git failure).
//
// The scan reads repo files READ-ONLY via `git ls-tree -r` (tree) and
// `git show <ref>:<path>` (blob content). No write, no checkout, no mutation.
func scanCustomTermGuardrails(ctx context.Context, logger *log.Logger, bareRepoDir string, terms []string, repoModulePath string) (kept []string, refusals []termRefusal, err error) {
	if len(terms) == 0 {
		return nil, nil, nil
	}

	ref, err := defaultRef(ctx, bareRepoDir)
	if err != nil {
		return nil, nil, err
	}

	// Enumerate the tree once. Paths drive F3's dir-segment check; the *.go and
	// go.mod subsets drive the content scans.
	paths, err := lsTree(ctx, bareRepoDir, ref)
	if err != nil {
		return nil, nil, err
	}

	dirSegments := collectDirSegments(paths)

	// Read the relevant blobs once (read-only) so each term reuses them.
	var goContents []string
	var goModContent string
	for _, p := range paths {
		switch {
		case strings.HasSuffix(p, ".go"):
			content, rerr := showBlob(ctx, bareRepoDir, ref, p)
			if rerr != nil {
				return nil, nil, rerr
			}
			goContents = append(goContents, content)
		case p == "go.mod" || strings.HasSuffix(p, "/go.mod"):
			content, rerr := showBlob(ctx, bareRepoDir, ref, p)
			if rerr != nil {
				return nil, nil, rerr
			}
			if p == "go.mod" {
				goModContent = content
			}
		}
	}

	// Fall back to the repo's own go.mod module line when the caller did not
	// supply one — F5 needs it to tell repo-local from external selectors.
	if repoModulePath == "" {
		repoModulePath = parseModulePath(goModContent)
	}

	// Pre-build the F4 alias->module-path maps per *.go file once.
	importMaps := make([]map[string]string, len(goContents))
	for i, content := range goContents {
		importMaps[i] = parseImportAliases(content)
	}

	// Pre-extract the F4 Example couplings once: identifier -> set of glued names.
	exampleGlue := collectExampleCouplings(goContents)

	keptSet := make(map[string]struct{})
	for _, term := range terms {
		if term == "" {
			continue
		}

		// F3 — path / package / module segment → REFUSE.
		if sig, hit := f3PathSegment(term, goContents, goModContent, dirSegments); hit {
			refusals = append(refusals, termRefusal{Term: term, Reason: "path-segment", Signal: sig})
			if logger != nil {
				logger.Printf("gateway: guardrail F3 refused custom term %q — path/package/module segment (%s)", term, sig)
			}
			continue
		}

		// F5 — external-dependency shared selector → REFUSE.
		if sig, hit := f5ExternalSelector(term, goContents, importMaps, repoModulePath); hit {
			refusals = append(refusals, termRefusal{Term: term, Reason: "external-selector", Signal: sig})
			if logger != nil {
				logger.Printf("gateway: guardrail F5 refused custom term %q — external-dependency selector (%s)", term, sig)
			}
			continue
		}

		// Survivor — keep it.
		keptSet[term] = struct{}{}

		// F4 — Example<Type> coupling → AUTO-EXTEND (never refuse).
		for _, glued := range exampleGlue[term] {
			keptSet[glued] = struct{}{}
		}
	}

	kept = make([]string, 0, len(keptSet))
	for t := range keptSet {
		kept = append(kept, t)
	}
	sort.Strings(kept)
	if len(kept) == 0 {
		kept = nil
	}
	return kept, refusals, nil
}

// f3PathSegment evaluates the four F3 text signals for term over the already-read
// blob content (06.1-RESEARCH lines 344-350). Returns the opaque colliding
// signal and true on the first hit.
func f3PathSegment(term string, goContents []string, goModContent string, dirSegments map[string]struct{}) (signal string, hit bool) {
	q := regexp.QuoteMeta(term)

	// (1) term appears after `/` inside a quoted import string: "[^"]*/<term>(/|")
	quotedImportRe := regexp.MustCompile(`"([^"]*/` + q + `)(/|")`)
	// (2) term appears after the `package ` keyword: (?m)^\s*package\s+<term>\b
	packageRe := regexp.MustCompile(`(?m)^\s*package\s+` + q + `\b`)
	for _, content := range goContents {
		if m := quotedImportRe.FindStringSubmatch(content); m != nil {
			return m[1], true
		}
		if packageRe.MatchString(content) {
			return "package " + term, true
		}
	}

	// (3) term appears after `module ` in go.mod: (?m)^module\s+\S*/<term>(/|\s|$)
	if goModContent != "" {
		moduleRe := regexp.MustCompile(`(?m)^module\s+(\S*/` + q + `)(/|\s|$)`)
		if m := moduleRe.FindStringSubmatch(goModContent); m != nil {
			return "module " + m[1], true
		}
	}

	// (4) term equals a directory-name segment in the bare-repo tree.
	if _, ok := dirSegments[term]; ok {
		return term + "/", true
	}

	return "", false
}

// collectExampleCouplings scans every *.go blob for the F4 Example function
// regex and returns identifier -> sorted glued function names. The glued name is
// `Example`+ident (+ `_`+suffix when the suffix group is present), so a term
// equal to the captured identifier can be auto-extended.
func collectExampleCouplings(goContents []string) map[string][]string {
	out := make(map[string]map[string]struct{})
	for _, content := range goContents {
		for _, m := range exampleFuncRe.FindAllStringSubmatch(content, -1) {
			ident := m[1]
			glued := "Example" + m[1] + m[2] // m[2] is "" or "_suffix"
			if out[ident] == nil {
				out[ident] = make(map[string]struct{})
			}
			out[ident][glued] = struct{}{}
		}
	}
	result := make(map[string][]string, len(out))
	for ident, set := range out {
		names := make([]string, 0, len(set))
		for n := range set {
			names = append(names, n)
		}
		sort.Strings(names)
		result[ident] = names
	}
	return result
}

// f5ExternalSelector evaluates the F5 heuristic: term used as `alias.Term`
// where alias resolves (via the file's text-parsed import block) to a module
// path NOT prefixed by repoModulePath (the repo's own module). Returns the
// external module path (opaque signal) and true on the first such hit. A
// selector whose alias resolves to the repo's own module is repo-local and does
// NOT trigger F5.
func f5ExternalSelector(term string, goContents []string, importMaps []map[string]string, repoModulePath string) (signal string, hit bool) {
	q := regexp.QuoteMeta(term)
	// Match a selector `<alias>.<term>` with alias word-bounded on the left so
	// `foo.Counter` matches but `xfoo.Counter`'s alias is captured whole.
	selectorRe := regexp.MustCompile(`\b([A-Za-z_][A-Za-z0-9_]*)\.` + q + `\b`)

	for i, content := range goContents {
		aliases := importMaps[i]
		if len(aliases) == 0 {
			continue
		}
		for _, m := range selectorRe.FindAllStringSubmatch(content, -1) {
			alias := m[1]
			modPath, ok := aliases[alias]
			if !ok {
				continue // selector on a non-import receiver (local var, etc.)
			}
			if isRepoLocal(modPath, repoModulePath) {
				continue // repo-local selector — not an F5 collision
			}
			return modPath, true
		}
	}
	return "", false
}

// isRepoLocal reports whether modPath belongs to the repo's own module. A path
// is repo-local when it equals repoModulePath or is a subpackage of it
// (modPath == repoModulePath || strings.HasPrefix(modPath, repoModulePath+"/")).
// An empty repoModulePath means we could not read the repo's go.mod — treat
// everything as external so F5 stays conservative (refuse-with-log default, A2).
func isRepoLocal(modPath, repoModulePath string) bool {
	if repoModulePath == "" {
		return false
	}
	return modPath == repoModulePath || strings.HasPrefix(modPath, repoModulePath+"/")
}

// parseImportAliases text-parses a *.go file's import declarations into an
// alias -> module-path map. It handles the single-line `import "path"` /
// `import alias "path"` form and the `import ( ... )` block form. The alias is
// the explicit alias token when present, otherwise the last `/`-segment of the
// quoted path (the conventional default package name). Blank (`_`) and dot
// (`.`) imports are skipped — they cannot host an `alias.Term` selector. This
// is a heuristic text parse, NOT an AST walk (CLAUDE.md anti-goal).
func parseImportAliases(content string) map[string]string {
	aliases := make(map[string]string)
	sc := bufio.NewScanner(strings.NewReader(content))
	sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	inBlock := false
	for sc.Scan() {
		line := sc.Text()
		trimmed := strings.TrimSpace(line)
		switch {
		case inBlock:
			if trimmed == ")" {
				inBlock = false
				continue
			}
			addImportAlias(aliases, line)
		case strings.HasPrefix(trimmed, "import ("):
			inBlock = true
		case strings.HasPrefix(trimmed, "import "):
			addImportAlias(aliases, strings.TrimPrefix(trimmed, "import"))
		}
	}
	return aliases
}

// addImportAlias parses a single import spec body (`alias "path"` or `"path"`)
// and records its alias -> module-path mapping. Skips blank (`_`) and dot (`.`)
// imports — neither can host an `alias.Term` selector.
func addImportAlias(aliases map[string]string, spec string) {
	m := importLineRe.FindStringSubmatch(spec)
	if m == nil {
		return
	}
	alias := m[1]
	path := m[2]
	if alias == "_" || alias == "." {
		return
	}
	if alias == "" {
		// Unaliased — default package name is the last path segment.
		alias = path
		if idx := strings.LastIndex(path, "/"); idx >= 0 {
			alias = path[idx+1:]
		}
	}
	aliases[alias] = path
}

// parseModulePath reads the `module <path>` line from go.mod content
// text-level. Returns "" when absent.
func parseModulePath(goModContent string) string {
	if goModContent == "" {
		return ""
	}
	sc := bufio.NewScanner(strings.NewReader(goModContent))
	for sc.Scan() {
		trimmed := strings.TrimSpace(sc.Text())
		if strings.HasPrefix(trimmed, "module ") {
			return strings.TrimSpace(strings.TrimPrefix(trimmed, "module "))
		}
	}
	return ""
}

// collectDirSegments returns the set of every directory-name segment across all
// tree paths. `a/b/c.go` contributes {"a", "b"} (the file's basename is not a
// directory). F3 refuses a term equal to any of these.
func collectDirSegments(paths []string) map[string]struct{} {
	out := make(map[string]struct{})
	for _, p := range paths {
		segs := strings.Split(p, "/")
		// The last segment is the file basename, not a directory.
		for _, s := range segs[:len(segs)-1] {
			if s != "" {
				out[s] = struct{}{}
			}
		}
	}
	return out
}

// defaultRef resolves the ref to scan: HEAD when it resolves, else the first
// branch under refs/heads (a freshly cloned bare repo may have a HEAD pointing
// at an unborn default branch). Returns a wrapped gateway: error on failure.
func defaultRef(ctx context.Context, bareRepoDir string) (string, error) {
	if out, err := gitOutput(ctx, bareRepoDir, "rev-parse", "--verify", "--quiet", "HEAD"); err == nil && strings.TrimSpace(out) != "" {
		return "HEAD", nil
	}
	out, err := gitOutput(ctx, bareRepoDir, "for-each-ref", "--format=%(refname)", "--count=1", "refs/heads")
	if err != nil {
		return "", err
	}
	ref := strings.TrimSpace(out)
	if ref == "" {
		return "", fmt.Errorf("gateway: guardrail scan: no ref to scan in %s", bareRepoDir)
	}
	return ref, nil
}

// lsTree lists every blob path under ref via `git ls-tree -r -z --name-only`
// (read-only). The `-z` flag emits NUL-delimited paths, which git NEVER
// C-quotes — so a non-ASCII / special filename (e.g. `wéird file.go`, which
// `git ls-tree` without `-z` returns as the literal `"w\303\251ird file.go"`)
// is returned RAW. The subsequent `git show <ref>:<path>` then resolves the
// unquoted path instead of failing on the surrounding quotes and aborting the
// whole scan (CR-05). `-c core.quotePath=false` is passed defensively so even
// if git's pathname-quoting default ever leaks through it stays literal.
// Returns a wrapped gateway: error on git failure.
func lsTree(ctx context.Context, bareRepoDir, ref string) ([]string, error) {
	out, err := gitOutput(ctx, bareRepoDir, "-c", "core.quotePath=false", "ls-tree", "-r", "-z", "--name-only", ref)
	if err != nil {
		return nil, err
	}
	var paths []string
	// NUL-delimited output: split on \x00, not \n. Paths may legitimately
	// contain a newline byte, so a \n split would corrupt them; the NUL
	// delimiter is the only safe separator. The final field after the trailing
	// NUL is empty and is dropped (no TrimSpace — a path may have leading or
	// trailing spaces that are part of the real filename).
	for _, p := range strings.Split(out, "\x00") {
		if p != "" {
			paths = append(paths, p)
		}
	}
	return paths, nil
}

// showBlob reads the content of path at ref via `git show <ref>:<path>`
// (read-only). path is passed as a single positional argv element (no shell,
// no quoting needed via gitOutput's explicit argv), so a raw unquoted path
// from lsTree's `-z` output resolves correctly. `-c core.quotePath=false`
// is passed defensively for symmetry with lsTree (CR-05). Returns a wrapped
// gateway: error on git failure.
func showBlob(ctx context.Context, bareRepoDir, ref, path string) (string, error) {
	return gitOutput(ctx, bareRepoDir, "-c", "core.quotePath=false", "show", ref+":"+path)
}

// gitOutput runs git with args in bareRepoDir via exec.CommandContext (explicit
// argv, no shell) and returns stdout. Any failure is wrapped with the
// `gateway: guardrail scan` prefix — never a panic (T-06.1-06 / acceptance).
func gitOutput(ctx context.Context, bareRepoDir string, args ...string) (string, error) {
	full := append([]string{"-C", bareRepoDir}, args...)
	cmd := exec.CommandContext(ctx, "git", full...)
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("gateway: guardrail scan: git %s: %w", strings.Join(args, " "), err)
	}
	return string(out), nil
}
