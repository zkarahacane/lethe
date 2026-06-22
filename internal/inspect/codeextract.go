// Package inspect — codeextract.go
//
// L0 SHALLOW-STRUCTURAL code mention-detection (REQ-24-1) ported from the
// scale-validated spike prototype
// (.planning/spikes/inspect-pseudonymization/mode.go + contract.go).
//
// # What this harvests
//
// For a code-mode file (routeMode == modeCode), it mines org-identifier
// candidates from HIGH-SIGNAL structural lines, per language:
//
//   - Go: single + block imports, package, go.mod module + require.
//   - Java / Kotlin / Scala: import + package.
//   - C#: using + namespace + .csproj <RootNamespace> / <PackageReference>.
//   - Python: import + from … import.
//   - JS / TS: from / require / import (incl. scoped @org/pkg).
//   - Maven pom.xml: <groupId> / <artifactId>.
//   - package.json: name + dependency keys.
//   - Gradle: dependency coordinates "group:artifact:version".
//   - requirements.txt / requirements.in / pipfile.
//   - endpoint-shaped quoted string literals (FQDN / URL / host:port).
//
// then decomposes each dotted/slashed/scoped path into candidate VALUES.
//
// # Hard constraints (REQ-24-9 / architecture P3)
//
//   - NO AST: this file uses ONLY regexp + strings + path/filepath. There is no
//     language parser, no go/parser, no ML — pure regex on structural lines.
//     `go vet` is clean. (T-24-01: stdlib regexp is RE2 — linear-time, no
//     catastrophic backtracking on adversarial files.)
//   - Deterministic: no exported behavior depends on map-iteration order; the
//     read-only tables (codeNoiseRoots, publicSuffixes) are package-level vars,
//     never mutated.
//   - Additive: candidates are surfaced for human review only; nothing is
//     auto-applied. Category mapping routes dotted hosts/endpoints to
//     engine.CategoryFQDN and bare/namespace segments to engine.CategoryTerm so
//     the existing tokenizer (splits on '.'/'-'/'_') segments them downstream.
package inspect

import (
	"path/filepath"
	"regexp"
	"strings"

	"github.com/zkarahacane/lethe/internal/engine"
)

// l0Candidate is one raw extraction with its internal structural category
// (import | package | endpoint). The string category is internal to this file:
// it drives decomposePath's decomposition rules and is mapped onto an
// engine.Category at the harvestCand boundary.
type l0Candidate struct {
	raw      string
	category string
}

// Per-language structural regexes. Each targets a HIGH-SIGNAL line; none parses.
var (
	// Go: `import "path"` and block lines `  "path"` ; `package x`.
	reGoImportSingle = regexp.MustCompile(`(?m)^\s*import\s+(?:[\w.]+\s+)?"([^"]+)"`)
	reGoImportBlock  = regexp.MustCompile(`(?m)^\s*(?:[\w.]+\s+)?"([^"]+)"\s*$`)
	reGoPackage      = regexp.MustCompile(`(?m)^\s*package\s+([A-Za-z_]\w*)`)
	reGoModModule    = regexp.MustCompile(`(?m)^\s*module\s+(\S+)`)
	reGoModRequire   = regexp.MustCompile(`(?m)^\s*(?:require\s+)?([a-z0-9][a-z0-9.\-/]+\.[a-z]{2,}/\S+)\s+v`)

	// Java / Kotlin / Scala: `import a.b.c;`  `package a.b.c;`
	reJavaImport  = regexp.MustCompile(`(?m)^\s*import\s+(?:static\s+)?([A-Za-z_][\w.]*)\s*;?`)
	reJavaPackage = regexp.MustCompile(`(?m)^\s*package\s+([A-Za-z_][\w.]*)\s*;?`)

	// C#: `using A.B.C;`  `namespace A.B.C` (block or file-scoped)
	reCsUsing     = regexp.MustCompile(`(?m)^\s*using\s+(?:static\s+)?([A-Za-z_][\w.]*)\s*;`)
	reCsNamespace = regexp.MustCompile(`(?m)^\s*namespace\s+([A-Za-z_][\w.]*)`)
	reCsRootNs    = regexp.MustCompile(`(?i)<RootNamespace>([^<]+)</RootNamespace>`)
	reCsPkgRef    = regexp.MustCompile(`(?i)<PackageReference\s+Include\s*=\s*"([^"]+)"`)

	// Python: `import x.y`  `from x.y import z`
	rePyImport = regexp.MustCompile(`(?m)^\s*import\s+([A-Za-z_][\w.]*)`)
	rePyFrom   = regexp.MustCompile(`(?m)^\s*from\s+([A-Za-z_][\w.]*)\s+import`)

	// JS/TS: `import ... from 'mod'` ; `require('mod')` ; `import 'mod'`
	reJsFrom    = regexp.MustCompile(`(?m)\bfrom\s+['"]([^'"]+)['"]`)
	reJsRequire = regexp.MustCompile(`require\(\s*['"]([^'"]+)['"]\s*\)`)
	reJsImport  = regexp.MustCompile(`(?m)^\s*import\s+['"]([^'"]+)['"]`)

	// Maven pom.xml
	reMvnGroup    = regexp.MustCompile(`(?i)<groupId>([^<]+)</groupId>`)
	reMvnArtifact = regexp.MustCompile(`(?i)<artifactId>([^<]+)</artifactId>`)

	// package.json deps keys + name (cheap line scan, not a JSON parse).
	rePkgName = regexp.MustCompile(`(?m)^\s*"name"\s*:\s*"([^"]+)"`)
	rePkgDep  = regexp.MustCompile(`(?m)^\s*"(@?[a-zA-Z0-9][a-zA-Z0-9._/\-]+)"\s*:\s*"[~^]?[\dvx*]`)

	// Gradle dependency coordinates "group:artifact:version"
	reGradleCoord = regexp.MustCompile(`['"]([a-zA-Z0-9_.\-]+:[a-zA-Z0-9_.\-]+):[^'"]+['"]`)

	// Endpoint-ish string literals: quoted FQDN / URL / host:port.
	reEndpoint = regexp.MustCompile(`['"]((?:https?://)?[a-zA-Z0-9][a-zA-Z0-9.\-]*\.[a-zA-Z][a-zA-Z0-9.\-]*(?::\d+)?(?:/[^'"\s]*)?)['"]`)

	// requirements.txt / pipfile line package name.
	reReqLineName = regexp.MustCompile(`^[A-Za-z0-9_.\-]+`)

	// pure version/number guard for looksLikeEndpoint.
	reAllNumericDots = regexp.MustCompile(`^[\d.]+$`)
	// code/asset filename suffix guard for looksLikeEndpoint.
	reAssetSuffix = regexp.MustCompile(`\.(js|ts|tsx|jsx|css|scss|json|md|txt|png|svg|html|go|py|cs|java)$`)
	// plausible alpha TLD guard for looksLikeEndpoint.
	reAlphaTLD = regexp.MustCompile(`^[a-z]{2,}$`)
)

// codeNoiseRoots — stdlib / framework / universal-public roots we never treat as
// org candidates at L0 (a cheap allowlist applied BEFORE classification). Org
// fingerprints still flow through whenever NOT covered here; this only drops
// universally-public roots. Suggestion-only: we err toward surfacing.
var codeNoiseRoots = func() map[string]struct{} {
	words := []string{
		// language stdlib / runtime
		"fmt", "os", "io", "net", "http", "strings", "strconv", "errors", "context",
		"time", "sync", "bytes", "bufio", "sort", "regexp", "encoding", "crypto",
		"math", "path", "reflect", "runtime", "testing", "log", "flag", "unicode",
		"system", "java", "javax", "kotlin", "scala", "microsoft", "azure", "google",
		"newtonsoft", "react", "next", "node", "vue", "angular", "express",
		"lodash", "axios", "moment", "rxjs", "jquery", "bootstrap", "tailwindcss",
		"typescript", "eslint", "webpack", "vite", "jest", "mocha", "chai",
		"numpy", "pandas", "scipy", "django", "flask", "requests", "pytest",
		"org", "com", "io", "net", "github", "golang", "gopkg",
	}
	m := make(map[string]struct{}, len(words))
	for _, w := range words {
		m[strings.ToLower(w)] = struct{}{}
	}
	return m
}()

// publicSuffixes — a small embedded public-suffix list used by isHostish to
// recognize a dotted token as a host (git.acme.internal, api.orgcorp.example).
// Longest (two-label) suffixes first so a co.uk host is detected as hostish.
var publicSuffixes = []string{
	// two-label first (longest match)
	"co.uk", "com.au", "co.jp", "com.br", "co.za", "gov.uk",
	// single-label
	"ch", "com", "fr", "io", "net", "org", "eu", "de", "uk", "co",
	"be", "nl", "lu", "it", "es", "pt", "se", "no", "fi", "dk",
	"us", "ca", "au", "jp", "cn", "in", "br", "ru", "pl", "at",
	"cloud", "dev", "app", "tech", "info", "biz", "me", "ai",
	"example",
}

// extractCodeL0 dispatches per language by extension/filename and returns raw
// candidates. It NEVER parses — pure regex on structural lines.
func extractCodeL0(rel, content string) []l0Candidate {
	base := strings.ToLower(filepath.Base(rel))
	ext := filepath.Ext(base)
	var out []l0Candidate

	add := func(raw, cat string) {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			return
		}
		out = append(out, l0Candidate{raw: raw, category: cat})
	}
	addAll := func(re *regexp.Regexp, cat string) {
		for _, m := range re.FindAllStringSubmatch(content, -1) {
			add(m[1], cat)
		}
	}

	// --- dependency manifests (filename-driven) ---
	switch base {
	case "go.mod":
		addAll(reGoModModule, "package")
		addAll(reGoModRequire, "import")
		return out
	case "package.json":
		addAll(rePkgName, "package")
		addAll(rePkgDep, "import")
		return out
	case "pom.xml":
		addAll(reMvnGroup, "package")
		addAll(reMvnArtifact, "package")
		return out
	case "build.gradle", "build.gradle.kts":
		addAll(reGradleCoord, "import")
		return out
	case "requirements.txt", "requirements.in", "pipfile":
		for _, line := range strings.Split(content, "\n") {
			line = strings.TrimSpace(line)
			if line == "" || strings.HasPrefix(line, "#") {
				continue
			}
			add(reReqLineName.FindString(line), "import")
		}
		return out
	}

	// --- source files by extension ---
	switch ext {
	case ".go":
		addAll(reGoImportSingle, "import")
		// block imports: bare quoted lines that carry a path/namespace signal.
		for _, m := range reGoImportBlock.FindAllStringSubmatch(content, -1) {
			v := m[1]
			if strings.Contains(v, "/") || strings.Contains(v, ".") {
				add(v, "import")
			}
		}
		addAll(reGoPackage, "package")
	case ".java", ".kt", ".kts", ".scala":
		addAll(reJavaImport, "import")
		addAll(reJavaPackage, "package")
	case ".cs":
		addAll(reCsUsing, "import")
		addAll(reCsNamespace, "package")
	case ".csproj", ".vbproj":
		addAll(reCsRootNs, "package")
		addAll(reCsPkgRef, "import")
	case ".py":
		addAll(rePyImport, "import")
		addAll(rePyFrom, "import")
	case ".js", ".mjs", ".cjs", ".ts", ".tsx", ".jsx":
		addAll(reJsFrom, "import")
		addAll(reJsRequire, "import")
		addAll(reJsImport, "import")
	case ".xml":
		// could be a pom-like or csproj-like xml — try the cheap manifest regexes.
		addAll(reMvnGroup, "package")
		addAll(reMvnArtifact, "package")
		addAll(reCsPkgRef, "import")
	}

	// endpoint-ish string literals (all code files).
	for _, m := range reEndpoint.FindAllStringSubmatch(content, -1) {
		v := m[1]
		if looksLikeEndpoint(v) {
			add(v, "endpoint")
		}
	}
	return out
}

// looksLikeEndpoint keeps quoted strings that resemble a host / URL and rejects
// obvious non-endpoints (version ranges, dotted filenames, decimals).
func looksLikeEndpoint(v string) bool {
	lv := strings.ToLower(v)
	lv = strings.TrimPrefix(lv, "https://")
	lv = strings.TrimPrefix(lv, "http://")
	if i := strings.IndexAny(lv, "/:?"); i >= 0 {
		lv = lv[:i]
	}
	if lv == "" || !strings.Contains(lv, ".") {
		return false
	}
	// reject pure version/number ("1.2.3", "0.0.34")
	if reAllNumericDots.MatchString(lv) {
		return false
	}
	// reject obvious file names (single dotted token ending in a code/asset ext)
	if reAssetSuffix.MatchString(lv) {
		return false
	}
	// svc.cluster.local internal name is always an endpoint.
	if strings.HasSuffix(lv, ".svc.cluster.local") {
		return true
	}
	labels := strings.Split(lv, ".")
	if len(labels) < 2 {
		return false
	}
	tld := labels[len(labels)-1]
	// tld is alpha and >=2 — host:port handled by trimming above.
	return reAlphaTLD.MatchString(tld)
}

// decomposePath turns a raw import/package/endpoint string into candidate VALUES
// the classifier can consume. Splits on '/' and ':' ; keeps dotted host /
// namespace groups intact so the downstream tokenizer can segment them.
//
// Category mapping onto engine.Category:
//   - dotted host head (git.acme.internal) / endpoint host → CategoryFQDN
//   - dotted namespace (com.acme, Orgcorp.Billing) / bare / slashed / scope org
//     segments → CategoryTerm (so the existing '.'/'-'/'_' tokenizer splits them)
func decomposePath(raw, category string) []harvestCand {
	var out []harvestCand
	// Phase-28 / D-01: stamp the structural provenance onto EVERY candidate this
	// call emits. The L0 category string ("import"/"package"/"endpoint") maps
	// directly onto the prov* values; an unrecognised category falls back to
	// provNone (well-defined, never garbage). Stamping once on return guarantees
	// every emit branch below carries it without touching each harvestCand literal.
	defer func() {
		prov := provenanceForL0Category(category)
		for i := range out {
			out[i].provenance = prov
		}
	}()
	v := strings.Trim(raw, `"'`)

	// Drop RELATIVE / local imports — they carry no org fingerprint
	// (../../../models/X, ./util, src/lib/...). These are intra-repo paths.
	if category == "import" || category == "package" {
		if strings.HasPrefix(v, ".") || strings.HasPrefix(v, "/") || strings.HasPrefix(v, "~") {
			return nil
		}
		// path-alias roots commonly mapped in tsconfig: "@/...", "@app/...".
		if v == "@" || strings.HasPrefix(v, "@/") {
			return nil
		}
	}

	v = strings.TrimPrefix(v, "https://")
	v = strings.TrimPrefix(v, "http://")

	// endpoints: strip path/query/port, keep host → CategoryFQDN.
	if category == "endpoint" {
		if i := strings.IndexAny(v, "/?"); i >= 0 {
			v = v[:i]
		}
		if i := strings.Index(v, ":"); i >= 0 {
			v = v[:i]
		}
		if v != "" {
			out = append(out, harvestCand{value: v, category: engine.CategoryFQDN})
		}
		return out
	}

	// scoped npm package: @org/pkg → surface the org scope as a term candidate.
	if strings.HasPrefix(v, "@") {
		v = strings.TrimPrefix(v, "@")
		parts := strings.SplitN(v, "/", 2)
		scope := parts[0]
		if scope != "" && !isCommonScope(scope) {
			out = append(out, harvestCand{value: scope, category: engine.CategoryTerm})
		}
		return out
	}

	switch category {
	case "import":
		// go/maven style dotted host or namespace.
		head := v
		if i := strings.Index(v, "/"); i >= 0 {
			head = v[:i]
		}
		// a dotted head that looks like a host (git.acme.internal) → FQDN.
		if strings.Contains(head, ".") && isHostish(head) {
			out = append(out, harvestCand{value: head, category: engine.CategoryFQDN})
			return out
		}
		// java/c# dotted namespace package (com.acme.billing) → whole as a term.
		if strings.Contains(v, ".") && !strings.Contains(v, "/") {
			out = append(out, harvestCand{value: v, category: engine.CategoryTerm})
			return out
		}
		// gradle coord group:artifact → split on ':'.
		if strings.Contains(v, ":") {
			for _, p := range strings.Split(v, ":") {
				if p != "" {
					out = append(out, harvestCand{value: p, category: engine.CategoryTerm})
				}
			}
			return out
		}
		// slashed npm-style import (lodash/merge, next/server): the org/package
		// signal is the FIRST segment only — the rest is intra-package path.
		if strings.Contains(v, "/") {
			h := v[:strings.Index(v, "/")]
			if h != "" {
				out = append(out, harvestCand{value: h, category: engine.CategoryTerm})
			}
			return out
		}
		// bare npm/py name (mongoose, propal-templater) → single term candidate.
		out = append(out, harvestCand{value: v, category: engine.CategoryTerm})
	case "package":
		// dotted namespace (Orgcorp.Billing, com.acme) or bare (propal-templater) →
		// term so the tokenizer splits dotted segments.
		out = append(out, harvestCand{value: v, category: engine.CategoryTerm})
	}
	return out
}

// provenanceForL0Category maps an l0Candidate.category string onto a harvestCand
// provenance value (Phase-28 / D-01). The three known structural categories map
// directly; any other value (defensive — the category vocabulary is closed today)
// falls back to provNone so the field is always well-defined.
func provenanceForL0Category(category string) string {
	switch category {
	case "import":
		return provImport
	case "package":
		return provPackage
	case "endpoint":
		return provEndpoint
	default:
		return provNone
	}
}

// isCommonScope drops universal npm scopes and the @/ path-alias root.
func isCommonScope(scope string) bool {
	switch strings.ToLower(scope) {
	case "", "types", "babel", "eslint", "radix-ui", "azure", "angular",
		"vue", "nestjs", "nextjs", "tailwindcss", "xmldom", "vitejs",
		"testing-library", "storybook", "emotion", "mui", "reduxjs":
		return true
	}
	return false
}

// isHostish reports whether a dotted token's last label is a plausible
// TLD/internal suffix (git.acme.internal, api.orgcorp.example, host.corp).
func isHostish(s string) bool {
	ls := strings.ToLower(s)
	if strings.HasSuffix(ls, ".svc.cluster.local") {
		return true
	}
	labels := strings.Split(ls, ".")
	if len(labels) < 2 {
		return false
	}
	last := labels[len(labels)-1]
	switch last {
	case "internal", "local", "corp", "lan", "priv", "intra":
		return true
	}
	for _, ps := range publicSuffixes {
		if last == ps {
			return true
		}
	}
	return false
}

// shouldDropL0 filters obvious public roots at L0 (cheap, pre-decomposition).
//
// A bare common root (import "fmt") is dropped. But two shapes are KEPT even when
// the head segment is a common root, because dropping them would lose a real org
// fingerprint:
//
//   - dotted hosts with a path (github.com/<org>/...): the org lives after the
//     host; the dotted host is itself a legitimate FQDN candidate.
//   - dotted namespaces with an org segment beyond the common prefix+TLD
//     (com.orgcorp.app, org.example.billing): the head "com"/"org" is public but
//     the namespace carries the org token in a later segment. The reverse-DNS
//     Java/C# convention (com.<org>.<module>) is exactly the REQ-24-1 case.
func shouldDropL0(l0 l0Candidate) bool {
	head := l0.raw
	head = strings.TrimPrefix(head, "@")
	for _, sep := range []string{"/", ".", ":"} {
		if i := strings.Index(head, sep); i >= 0 {
			head = head[:i]
			break
		}
	}
	if _, ok := codeNoiseRoots[strings.ToLower(head)]; ok {
		// keep dotted hosts even if head is common (e.g. github.com/<org>/...).
		if l0.category == "import" && strings.Contains(l0.raw, "/") {
			return false
		}
		// keep reverse-DNS dotted namespaces that carry an org segment beyond the
		// common-root prefix and the (possible) TLD label (com.orgcorp.app). A bare
		// two-label public host (org.example) carries no extra org segment → dropped.
		if !strings.Contains(l0.raw, "/") && strings.Contains(l0.raw, ".") {
			if namespaceHasOrgSegment(l0.raw) {
				return false
			}
		}
		return true
	}
	return false
}

// namespaceHasOrgSegment reports whether a dotted namespace carries at least one
// non-noise, non-public-suffix segment beyond a leading common-root prefix —
// i.e. a real org token (com.ORGCORP.app → true; com.example → false; org → false).
func namespaceHasOrgSegment(raw string) bool {
	labels := strings.Split(strings.ToLower(raw), ".")
	if len(labels) < 2 {
		return false
	}
	for i, label := range labels {
		// skip the leading common-root prefix (com/org/io/...).
		if i == 0 {
			if _, isNoise := codeNoiseRoots[label]; isNoise {
				continue
			}
		}
		if _, isNoise := codeNoiseRoots[label]; isNoise {
			continue
		}
		if isPublicSuffixLabel(label) {
			continue
		}
		if isNumericOnly(label) || len(label) < 2 {
			continue
		}
		return true
	}
	return false
}

// isPublicSuffixLabel reports whether label is a single public-suffix token
// (com, ch, example, …). Used to discount TLD-shaped labels when deciding
// whether a dotted namespace carries an org segment.
func isPublicSuffixLabel(label string) bool {
	for _, ps := range publicSuffixes {
		if label == ps {
			return true
		}
	}
	return false
}

// shouldDropCand drops decomposed candidates that are pure noise / too short.
func shouldDropCand(c harvestCand) bool {
	v := strings.ToLower(c.value)
	if len(v) < 2 {
		return true
	}
	if isNumericOnly(v) {
		return true
	}
	if _, ok := codeNoiseRoots[v]; ok {
		// A bare common-root segment is noise — but a dotted host that survived to
		// here (e.g. github.com) is a legitimate FQDN candidate; keep it.
		if c.category == engine.CategoryFQDN {
			return false
		}
		return true
	}
	// path-alias / intra-repo roots.
	switch v {
	case "lib", "src", "app", "components", "utils":
		return true
	}
	return false
}
