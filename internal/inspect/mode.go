// Package inspect — mode.go
//
// Per-file MODE ROUTER for the additive cross-stack harvest stage (Phase 24).
//
// # Why this exists (REQ-24-1)
//
// The phase-06.2 pipeline only sees what engine.Detect surfaces from IaC value
// positions, so code files (.go/.java/.cs/.py/.js/.ts) and dependency manifests
// yield essentially zero org-identifier candidates. This file ports the
// scale-validated spike prototype's per-file router
// (.planning/spikes/inspect-pseudonymization/mode.go) into production: it
// classifies each HEAD-tracked file into iac / code / prose / skip by extension
// and path, gating the new harvest (codeextract.go / email.go) by mode.
//
// # Discipline
//
//   - ADDITIVE: routeMode never touches the engine hot path. It is consumed only
//     by harvestCandidates (inspect.go), which runs alongside extractOccurrences
//     and is advisory/suggestion-only (the doc.go TestNoHotPathImport guard
//     keeps the whole inspect package off the clone/push path).
//   - NO AST: routing is pure string inspection of the path; the harvest it
//     gates is regex-only (codeextract.go) — no parser, no ML, no CGO (REQ-24-9).
//   - Deterministic: the routing tables are read-only package-level vars (mirrors
//     the precision.go convention) — no mutable global state, no map-order
//     dependence in any decision.
//
// Scan-scope excludes (24-SPEC "Boundaries"): build artifacts and shadow trees
// (.next, dist, build, target, bin, node_modules, vendor, .terraform,
// .claude/worktrees), lockfiles, minified/binary assets, and files > 1MB are
// skipped wholesale so the recall harvest never wastes work on generated or
// vendored content.
package inspect

import (
	"path/filepath"
	"strings"

	"github.com/zkarahacane/lethe/internal/engine"
)

// harvestCand is one candidate produced by the cross-stack harvest stage
// (mode-routed code/email extraction). It is the in-package analogue of the
// spike prototype's `candidate` struct, adapted to carry an engine.Category so
// the harvested values flow through the SAME aggregate→classify→cluster→name
// →score pipeline as engine.Detect occurrences.
//
// category maps onto the engine alias set: dotted host / namespace / endpoint /
// email-domain candidates use engine.CategoryFQDN; bare org tokens and npm
// scopes use engine.CategoryTerm (so the existing tokenizer splits them on
// '.'/'-'/'_' exactly as it does IaC terms).
type harvestCand struct {
	value    string
	category engine.Category
	// provenance carries the L0 structural category the candidate was extracted
	// from (Phase-28 / D-01): one of provImport / provPackage / provEndpoint for a
	// code-mode candidate, or provNone for a non-code emit site (email-domain,
	// IPv4 literal, structured-naming). It is threaded onto the occurrence wrapper
	// (extract.go) and consulted by filterOccurrences (precision.go) to KEEP
	// ecosystem/import-derived paths — it is NEVER added to engine.Occurrence,
	// which stays provenance-free (it is hot-path-adjacent, D-01 explicit).
	provenance string
}

// provenance values for harvestCand.provenance (Phase-28 / D-01). They mirror the
// l0Candidate.category string literals ("import"/"package"/"endpoint") so the
// stamp at decomposePath is a direct copy, plus an explicit default (provNone) for
// every non-code emit site so the field is always well-defined (no zero-value
// ambiguity in filterOccurrences). string, not an enum, is the smaller recall-safe
// surface (D-01 Claude's-discretion) — it matches the existing string category on
// l0Candidate and needs no String() switch.
const (
	// provNone is the explicit default for a candidate with no code structural
	// provenance (email-domain, IPv4 literal, structured-naming). It is the zero
	// value of the string field, set EXPLICITLY at each non-code emit site so the
	// intent is documented and a future refactor cannot accidentally rely on it.
	provNone = ""
	// provImport — the candidate derives from an import / using / require / from
	// statement or a dependency-manifest coordinate.
	provImport = "import"
	// provPackage — the candidate derives from a package / namespace declaration
	// or a manifest package/module name.
	provPackage = "package"
	// provEndpoint — the candidate derives from a quoted endpoint string literal.
	provEndpoint = "endpoint"
)

// fileMode is the routing decision for a single file.
type fileMode int

const (
	// modeSkip — the file is excluded from the harvest entirely.
	modeSkip fileMode = iota
	// modeIaC — value-position config/IaC (handled by the existing engine.Detect
	// path; the harvest stage does not re-scan IaC files for code mentions).
	modeIaC
	// modeCode — source / dependency manifest: L0 code mention-detection runs.
	modeCode
	// modeProse — documentation: only email-domain extraction runs (light).
	modeProse
)

// String returns the stable human-readable mode name (used in any future
// per-mode reporting; pinned by TestRouteMode_String).
func (m fileMode) String() string {
	switch m {
	case modeIaC:
		return "iac"
	case modeCode:
		return "code"
	case modeProse:
		return "prose"
	default:
		return "skipped"
	}
}

// ---------------------------------------------------------------------------
// MODE ROUTER tables — classify a path into a mode by extension / filename / dir.
//
// All tables are read-only package-level vars: no mutable global state (matching
// the precision.go convention). They are never reassigned after init.
// ---------------------------------------------------------------------------

// skipDirSegments — any path containing one of these segments is ignored
// wholesale. Covers VCS internals, dependency trees, IaC caches, language build
// caches, and the build-artifact / shadow-tree set named in 24-SPEC "Boundaries"
// (dist, build, target, bin, .next, node_modules, vendor, .claude/worktrees).
var skipDirSegments = map[string]struct{}{
	".git": {}, "node_modules": {}, "vendor": {}, ".terraform": {},
	"dist": {}, "build": {}, "target": {}, "bin": {}, ".next": {},
	"obj": {}, "__pycache__": {}, ".venv": {}, "venv": {},
	// shadow tree created by parallel-agent worktrees (24-SPEC scan-scope exclude).
	"worktrees": {},
}

// skipExt — extensions never worth scanning (binary / minified / generated /
// large lockfiles). A file with one of these extensions is skipped before any
// content read.
var skipExt = map[string]struct{}{
	".lock": {}, ".svg": {}, ".png": {}, ".jpg": {}, ".jpeg": {}, ".gif": {},
	".ico": {}, ".webp": {}, ".pdf": {}, ".zip": {}, ".gz": {}, ".tar": {},
	".bundle": {}, ".woff": {}, ".woff2": {}, ".ttf": {}, ".eot": {},
	".tsbuildinfo": {}, ".map": {}, ".class": {}, ".jar": {}, ".dll": {},
	".exe": {}, ".so": {}, ".dylib": {}, ".bin": {}, ".pyc": {}, ".db": {},
}

// iacExt — config / infra-as-code extensions handled by the existing
// value-position engine.Detect harvester. The harvest stage routes these to
// modeIaC and does not re-extract code mentions from them.
var iacExt = map[string]struct{}{
	".yaml": {}, ".yml": {}, ".tf": {}, ".tfvars": {}, ".hcl": {},
	".tpl": {}, ".json": {}, ".toml": {}, ".ini": {}, ".env": {},
	".cue": {}, ".ign": {}, ".j2": {},
	// Azure Bicep IaC (quick-260612-hyz FIX 2e): resource names in .bicep files
	// carry the same org fingerprints as Terraform/YAML.
	".bicep": {},
}

// codeExt — source / build-script / manifest extensions whose structural lines
// (imports, package/namespace declarations, dependency coordinates) carry org
// fingerprints. The L0 extractor (codeextract.go) runs on these.
var codeExt = map[string]struct{}{
	".go": {}, ".java": {}, ".cs": {}, ".py": {}, ".js": {}, ".mjs": {},
	".cjs": {}, ".ts": {}, ".tsx": {}, ".jsx": {}, ".rb": {}, ".php": {},
	".kt": {}, ".kts": {}, ".scala": {}, ".csproj": {}, ".vbproj": {},
	".gradle": {}, ".xml": {}, ".mod": {}, ".sum": {},
}

// proseExt — documentation extensions. Prose mode runs only the light
// email-domain extractor (no arbitrary token mining).
var proseExt = map[string]struct{}{
	".md": {}, ".txt": {}, ".rst": {}, ".adoc": {},
}

// codeFilenames — special filenames that force modeCode regardless of extension
// (dependency manifests whose extension is generic or absent).
var codeFilenames = map[string]struct{}{
	"go.mod": {}, "pom.xml": {}, "package.json": {}, "build.gradle": {},
	"build.gradle.kts": {}, "requirements.txt": {}, "pipfile": {},
	"requirements.in": {},
}

// maxFileBytes is the per-file size ceiling: anything larger is skipped (a 1MB
// source file is almost always generated/minified, and scanning it would only
// add DoS surface — T-24-01 — and review noise).
const maxFileBytes = 1 << 20 // 1MB

// routeMode picks the extraction mode for a HEAD-tracked path. rel is the
// repo-relative, slash-or-OS-separated path (as produced by git ls-files); size
// is the file's byte length (files > maxFileBytes are skipped).
//
// Precedence (first match wins):
//  1. dir-segment skip (build artifacts / shadow trees / dependency trees)
//  2. minified .min.js / .min.css skip
//  3. skipExt binary/lockfile skip
//  4. oversized skip (> maxFileBytes)
//  5. codeFilenames force-code (dependency manifests)
//  6. proseExt → prose
//  7. codeExt → code
//  8. iacExt → iac
//  9. otherwise skip
func routeMode(rel string, size int) fileMode {
	lower := strings.ToLower(filepath.ToSlash(rel))

	// 1. dir-segment skip: any path component under an excluded tree is ignored.
	for _, seg := range strings.Split(lower, "/") {
		if _, ok := skipDirSegments[seg]; ok {
			return modeSkip
		}
	}

	base := filepath.Base(lower)

	// 2. minified assets carry no reviewable org signal.
	if strings.HasSuffix(base, ".min.js") || strings.HasSuffix(base, ".min.css") {
		return modeSkip
	}

	ext := filepath.Ext(base)

	// 3. binary / lockfile extensions.
	if _, ok := skipExt[ext]; ok {
		return modeSkip
	}

	// 4. oversized.
	if size > maxFileBytes {
		return modeSkip
	}

	// 5. special code filenames win over extension routing.
	if _, ok := codeFilenames[base]; ok {
		return modeCode
	}

	// 6-8. extension routing.
	if _, ok := proseExt[ext]; ok {
		return modeProse
	}
	if _, ok := codeExt[ext]; ok {
		return modeCode
	}
	if _, ok := iacExt[ext]; ok {
		return modeIaC
	}

	// 9. unknown / unsupported — skip (the IaC value-position harvester already
	// covers the engine.Detect surface; the cross-stack harvest is opt-in by mode).
	return modeSkip
}
