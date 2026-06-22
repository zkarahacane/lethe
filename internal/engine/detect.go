// Package engine — detect.go
//
// Exported accessor surface for the inspect package.
//
// This file is the ONLY change to existing engine code required by Phase 06.2.
// It exposes three thin, pure, side-effect-free functions so internal/inspect
// can reach unexported engine primitives without duplicating them:
//
//   - Occurrence type:     exported analogue of the internal match struct.
//   - (*Engine).Detect:   runs the same filter chain as Anonymize, stops
//     BEFORE generation/persistence — advisory, read-only.
//   - (*Engine).SeedForRoot: re-exports seedFromValue via a method so the
//     server secret stays encapsulated on *Engine and is
//     never passed as raw []byte through the CLI (T-06.2-04).
//   - SanitizeLabel:      thin exported re-export of sanitizeLabel so the
//     inspect Namer produces DNS-safe labels by the same
//     rule as the engine generators, avoiding a divergent copy.
//
// Security posture:
//   - Detect is read-only: it never touches any persistence path (T-06.2-06).
//   - SeedForRoot is a METHOD, not a package function — the secret never
//     crosses the package boundary as a raw []byte (T-06.2-04).
//   - Detect reuses the four existing primitives verbatim (detectAllWith,
//     filterAllowlist, filterImportPathContext, deduplicateMatches) so the
//     advisory candidate set is byte-identical to Anonymize's mask set
//     (T-06.2-07).
package engine

import "fmt"

// Occurrence is one detected infrastructure identifier with its category and
// byte span — the exported, side-effect-free analogue of the internal match
// struct (detector.go:283-288).
//
// Category is the engine.Category alias for types.Category; callers need not
// import internal/types directly.
//
// Start and End are byte offsets into the content slice passed to Detect —
// content[Start:End] == Value (guaranteed by the detection pipeline).
type Occurrence struct {
	Value    string
	Category Category
	Start    int
	End      int
}

// Detect runs the same detection + allowlist + import-path-context filters
// the Anonymize pipeline uses (engine.go:198-218), but stops BEFORE
// generation/persistence. It mints no mappings and touches no Store — safe
// for the advisory inspect path (T-06.2-06).
//
// Binary content (any NUL byte) returns (nil, nil), mirroring Anonymize's
// ENG-05 gate so the binary-skip behaviour is consistent across both paths.
//
// Filter chain applied (identical to Anonymize, order preserved):
//  1. isBinary gate (ENG-05)
//  2. detectAllWith — raw matches across all categories
//  3. filterAllowlist — drop allowlisted infrastructure names (DET-05)
//  4. filterAllowlistedSubdomain — drop a match whose enclosing hostname token is
//     (a subdomain of) an allowlisted DOMAIN (the `acme-staging` inside
//     `acme-staging-v02.api.letsencrypt.org` clone-time FP guard)
//  5. filterImportPathContext — drop namespace/FQDN/hostname matches inside
//     Go import-path / package-clause / go.mod contexts (kubernetes FP guard)
//  6. deduplicateMatches — longest-match-first, no overlap (DET-06)
//
// The caller receives one Occurrence per surviving match; the byte span
// [Start:End] indexes into content and equals Value verbatim.
func (e *Engine) Detect(content []byte) ([]Occurrence, error) {
	if isBinary(content) {
		return nil, nil
	}
	input := string(content)
	matches, err := detectAllWith(input, e.fqdnRE, e.namespaceRE, e.customTermRE, e.disabledCategories)
	if err != nil {
		return nil, fmt.Errorf("engine: detect: %w", err)
	}
	matches = filterAllowlist(matches, e.allowlist)
	matches = filterAllowlistedSubdomain(input, matches, e.allowlist)
	matches = filterImportPathContext(input, matches)
	matches = deduplicateMatches(matches)
	out := make([]Occurrence, len(matches))
	for i, m := range matches {
		out[i] = Occurrence{
			Value:    m.original,
			Category: m.category,
			Start:    m.start,
			End:      m.end,
		}
	}
	return out, nil
}

// SeedForRoot re-exports the HMAC-SHA256 seeding contract for the inspect
// Namer via a METHOD on *Engine so the server secret stays encapsulated and
// is never passed as raw []byte through the CLI layer (T-06.2-04).
//
// The returned uint64 is identical to what generator.go:seedFromValue would
// produce for the same root and this engine's secret (T-06.2-05). Advisory
// inspect suggestions and eventual frozen Store entries therefore agree: the
// same Namer input produces the same fake root regardless of whether inspect
// or the runtime engine derives it.
//
// The zero-seed guard from seedFromValue applies: the result is always
// non-zero, so gofakeit.New(result) is always deterministic.
func (e *Engine) SeedForRoot(root string) uint64 {
	return seedFromValue(root, e.secret)
}

// SanitizeLabel is a thin exported re-export of the unexported sanitizeLabel
// (generator.go:55) so the inspect Namer produces DNS-safe labels by the
// same rule the engine generators use — avoiding a divergent copy.
//
// The conversion rules (generator.go:55-84):
//   - Lowercased.
//   - Spaces, underscores, and hyphens become hyphens.
//   - Any other rune outside [a-z0-9-] is dropped.
//   - Consecutive hyphens are collapsed; leading/trailing hyphens trimmed.
//   - Empty result falls back to "x" (defensive; gofakeit word lists are
//     non-empty in practice, but an all-punctuation edge case is handled).
func SanitizeLabel(s string) string {
	return sanitizeLabel(s)
}

// FakeIPv4 re-exports the GEN-02 structure-preserving private-IP generator
// (generateIPv4, generator.go:149) via a METHOD on *Engine so the inspect
// Namer can anonymize IPv4 candidates without re-implementing the octet
// preservation logic. The secret stays encapsulated on *Engine — the caller
// passes only the original IP string and a collision probe; the seed is
// derived internally via SeedForRoot, mirroring the SeedForRoot/SanitizeLabel
// accessor pattern (T-06.2-04).
//
// Behaviour (identical to generateIPv4, so the advisory suggestion agrees
// byte-for-byte with what a frozen Store entry would yield):
//   - The private /8 first octet is preserved (10.x stays 10.x, 192.168 stays
//     192.168, 172.16-31 stays 172.x). A non-canonical or malformed first
//     octet (leading zeros like "010", out-of-range values) defaults to "10".
//   - Octets 2-4 are randomized into [1,254] from the seeded faker, so the
//     output is a valid IPv4 that differs from the original.
//   - Octet count is preserved (always 4 octets, no leading-zero octets).
//   - Deterministic: same (secret, original, probe) → same fake IP.
//
// The probe parameter is the collision offset, matching FakeRoot's contract.
func (e *Engine) FakeIPv4(original string, probe uint64) string {
	seed := e.SeedForRoot(original) + probe
	return generateIPv4(original, seed)
}
