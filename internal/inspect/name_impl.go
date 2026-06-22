package inspect

import (
	"strings"

	"github.com/brianvoe/gofakeit/v7"
	"github.com/zkarahacane/lethe/internal/engine"
)

// heuristicNamer implements the Namer interface using the engine's HMAC-SHA256
// seeding contract (engine.SeedForRoot) and gofakeit themed word generation.
//
// # Secret encapsulation
//
// heuristicNamer holds a reference to *engine.Engine rather than a raw secret
// []byte. The secret stays encapsulated on the Engine and is never passed as
// a raw byte slice through the CLI or inspect layer. This satisfies T-06.2-04
// (SeedForRoot is a METHOD, secret never crosses the package boundary as raw bytes).
//
// # Theme choice
//
// FakeRoot uses gofakeit.Noun() to generate themed single-word substitutes.
// Nouns (river, bridge, harbor, meadow, ...) produce plausible, non-suspicious
// infrastructure root tokens while being thematically neutral — suitable for
// FQDN labels, namespace prefixes, and hostname roots. This matches the
// generateFQDN/generateNamespace pattern already established in generator.go.
//
// Alternative: f.Animal() gives nature-themed tokens (atlas, cedar, falcon, ...).
// Noun is preferred because it is broader (geo + nature + object vocabulary),
// making collisions across many entities less likely. The choice is documented
// here so a future operator-configurable theme can swap f.Animal()/f.City()
// via a Namer constructor parameter.
//
// # Collision handling
//
// FakeRoot proposes a fake via probe offset (seed + probe). The caller is
// responsible for collision detection and retry — this is intentional (RESEARCH
// Pattern 6 CRITICAL). Bijection enforcement goes through engine.Store at
// freeze-time (plan 06); the Namer only proposes.
type heuristicNamer struct {
	eng *engine.Engine
}

// Compile-time assertion: heuristicNamer must satisfy Namer.
var _ Namer = heuristicNamer{}

// FakeRoot derives a deterministic, themed single-word fake root for an entity.
//
// Derivation:
//
//	seed = engine.SeedForRoot(realRoot) + probe
//	f    = gofakeit.New(seed)
//	return engine.SanitizeLabel(f.Noun())
//
// The seed contract is identical to the engine generators (generator.go:103) so
// the advisory suggestion agrees byte-for-byte with what a frozen Store entry
// would yield. This is the Pitfall 1 mitigation: no re-implemented HMAC.
//
// The probe parameter is a collision offset. FakeRoot(x, 0) != FakeRoot(x, 1),
// matching the getOrGenerate retry loop (generator.go:384) where each attempt
// uses seed+i.
//
// NEVER passes a zero seed to gofakeit.New: engine.SeedForRoot already guards
// against zero-valued HMAC output (seedFromValue, generator.go:108). The probe
// addition makes the effective seed non-zero in all practical cases; the engine's
// zero-guard handles the astronomically rare zero-HMAC edge case.
func (n heuristicNamer) FakeRoot(realRoot string, probe uint64) string {
	seed := n.eng.SeedForRoot(realRoot) + probe
	f := gofakeit.New(seed)
	return engine.SanitizeLabel(f.Noun())
}

// FakeIPv4 delegates to the engine's GEN-02 private-IP generator via the
// engine.FakeIPv4 accessor. The secret stays on the Engine; only the original
// IP and the collision probe cross the boundary. See engine/detect.go and the
// Namer interface doc for the structure-preservation contract.
func (n heuristicNamer) FakeIPv4(original string, probe uint64) string {
	return n.eng.FakeIPv4(original, probe)
}

// applyFakeRoot rebuilds a candidate value from its Shape, replacing the family
// root token (or, failing that, the best substitutable token present) with a
// fake derived from the Namer, and keeping all other tokens (convention tokens,
// numeric indices) and structural delimiters exactly as they appear in the
// original. It returns the rebuilt value and a bool reporting whether an actual
// substitution occurred (false means the result equals the original — a silent
// passthrough the caller must flag).
//
// # Shape-preserving substitution rules (from CONTEXT worked example)
//
//   - Convention tokens (prod, staging, svc, db, internal, ...) are KEPT verbatim.
//   - Numeric tokens (03, 42) are KEPT verbatim as positional indices.
//   - Delimiters (., -, _) are KEPT as recorded in each Token.Delim field.
//   - FQDN depth is preserved naturally because the token count does not change.
//   - Case: realRoot and fakeRoot are both lowercased by SanitizeLabel/extractTokens;
//     the original token text is replaced directly.
//
// # Round-trip worked example (CONTEXT)
//
//	realRoot="payment", fakeRoot="river"
//	  "payment-service-prod" → Shape{[payment'-', service'-', prod(0)]} → "river-service-prod"
//	  "payment.prod.internal" → Shape{[payment'.', prod'.', internal(0)]} → "river.prod.internal"
//	  "payment-db-03"         → Shape{[payment'-', db'-', 03(0)]}         → "river-db-03"
//
// # Substitutable-token fallback (requirement C)
//
// When realRoot does NOT appear as a token in this candidate's shape — because
// the family root was a whole-value fallback, a convention word, or a token only
// present in OTHER family members — a naive replacement would no-op and emit the
// raw value unchanged (the 81% k8s passthrough bug). Instead we substitute the
// FIRST substitutable token actually present in this candidate: the first token
// that is non-convention, non-numeric, and non-empty. The fake for that token is
// regenerated from the Namer keyed on the token's own text, so it stays coherent
// and deterministic.
//
// If the candidate has NO substitutable token at all (every label is a convention
// word or a numeric index — e.g. "test.cluster.local"), no substitution is
// possible; the original is reconstructed and substituted=false is returned so
// the caller can mark it low-confidence-manual (requirement A).
//
// # Multi-token org-gated substitution (D-03)
//
// applyFakeRootProbe rewrites EVERY org-classified token in the shape, not a
// single replaceIdx. A token is rewritten iff it passes the per-token org gate
// (orgTokenGate): it is substitutable (non-empty, non-convention, non-numeric)
// AND it is org-classified (NOT gazetteer/ecosystem noise, NOT a known namespace
// token). Ecosystem / structural / convention / numeric tokens — and every label
// of a public-SLD host — are preserved verbatim with their delimiters. This
// closes the compound leak: "Orgcorp.Billing" no longer keeps "Orgcorp" in the
// first segment; both org segments are pseudonymized while a structural tail
// (.svc.cluster.local) is kept exactly.
//
// # Probe (post-assembly uniqueness gate)
//
// probe is the collision offset propagated to each substituted token's fake. The
// orchestrator's uniqueness gate (inspect.go Stage 6) increments probe and
// re-assembles when the assembled fake collides with another already-claimed
// fake in the proposal, so two distinct real roots can never assemble to the
// same fake. The family-root token at probe==0 uses the supplied fakeRoot
// verbatim (no Namer call), which keeps the probe-0 single-org-token output
// byte-identical to the legacy path; every other org token (and the family root
// at probe>0) derives its fake from namer.FakeRoot keyed on the token's own
// lowercased text advanced by probe. probe==0 reproduces the prior single-token
// behaviour exactly when only one org token is present (back-compat for goldens).
func applyFakeRoot(shape Shape, realRoot, fakeRoot string, namer Namer) (string, bool) {
	return applyFakeRootProbe(shape, realRoot, fakeRoot, namer, 0)
}

// applyFakeRootProbe is applyFakeRoot with an explicit collision probe. See the
// applyFakeRoot doc for the multi-token substitution rules. It discards the
// per-segment decomposition; callers that need it (Stage 6) use
// applyFakeRootProbeDecomposed.
func applyFakeRootProbe(shape Shape, realRoot, fakeRoot string, namer Namer, probe uint64) (string, bool) {
	out, subbed, _ := applyFakeRootProbeDecomposed(shape, realRoot, fakeRoot, namer, probe)
	return out, subbed
}

// applyFakeRootProbeDecomposed is the core multi-token namer. It rewrites every
// org-classified token in shape and additionally returns the per-segment
// decomposition ([]SubMapping: original org segment → fake) so Stage 6 can record
// it on the Suggestion for freeze/preview (D-03). The returned SubMappings carry
// RAW org originals — they are server-side only and must never be serialized
// (the SubMapping.Original json:"-" leak guard).
//
// Determinism: tokens are processed left-to-right; each org token's fake is a
// pure function of (secret, lowercased token text, probe). The family root at
// probe 0 uses the supplied fakeRoot verbatim for byte-compat.
func applyFakeRootProbeDecomposed(shape Shape, realRoot, fakeRoot string, namer Namer, probe uint64) (string, bool, []SubMapping) {
	// Whole-host guard: a public-infra SLD host (microsoft.com, foo.apache.org)
	// carries no org fingerprint in any label — preserve it verbatim. The host
	// is the rebuilt value; we only apply this guard for dotted (FQDN-ish) shapes
	// so a bare org term is never mistaken for a host.
	if shapeIsPublicSLDHost(shape) {
		return rebuildShape(shape), false, nil
	}

	rootMatched := false
	var subs []SubMapping
	var b strings.Builder
	substituted := false

	for _, tok := range shape.Tokens {
		switch {
		case orgTokenGate(tok):
			var fake string
			isRoot := !rootMatched && strings.EqualFold(tok.Text, realRoot)
			if isRoot {
				rootMatched = true
				if probe == 0 {
					// Family root at probe 0: supplied fakeRoot verbatim (byte-compat).
					fake = fakeRoot
				} else {
					fake = namer.FakeRoot(strings.ToLower(realRoot), probe)
				}
			} else {
				// A non-root org token (a compound's other org segment): derive a
				// coherent, deterministic fake keyed on this token's own text.
				fake = namer.FakeRoot(strings.ToLower(tok.Text), probe)
			}
			b.WriteString(fake)
			substituted = true
			subs = append(subs, SubMapping{Original: tok.Text, Fake: fake})
		default:
			// Ecosystem / structural / convention / numeric / public token: keep verbatim.
			b.WriteString(tok.Text)
		}
		if tok.Delim != 0 {
			b.WriteByte(tok.Delim)
		}
	}

	if !substituted {
		subs = nil
	}
	return b.String(), substituted, subs
}

// orgTokenGate reports whether a token must be pseudonymized: it is a
// substitutable identifying token AND it is org-classified (D-03). It reuses the
// established per-token KEEP predicates via isOrgClassifiedToken
// (lookupGazetteerSet ∪ isKnownNamespaceToken ∪ convention ∪ numeric), so
// ecosystem / structural / convention / numeric tokens are preserved verbatim.
func orgTokenGate(tok Token) bool {
	return isSubstitutable(tok) && isOrgClassifiedToken(tok.Text, defaultConventionVocab)
}

// shapeIsPublicSLDHost reports whether the shape's rebuilt value is a public-infra
// SLD host (e.g. microsoft.com, foo.apache.org) whose labels carry no org
// fingerprint. Such a host is preserved verbatim during substitution (SC4). The
// guard only fires for dotted shapes (a registrable host has at least one dot),
// so a bare org term is never treated as a host.
func shapeIsPublicSLDHost(shape Shape) bool {
	host := rebuildShape(shape)
	if !strings.Contains(host, ".") {
		return false
	}
	return isPublicSLDChild(host)
}

// rebuildShape reconstructs the original value from a shape by concatenating each
// token's text and its recorded delimiter. It is the inverse of Tokenize and is
// byte-identical to the original (round-trip property).
func rebuildShape(shape Shape) string {
	var b strings.Builder
	for _, tok := range shape.Tokens {
		b.WriteString(tok.Text)
		if tok.Delim != 0 {
			b.WriteByte(tok.Delim)
		}
	}
	return b.String()
}

// isSubstitutable reports whether a token is an eligible anonymization target:
// it carries identifying content (not a convention word, not a numeric index,
// and not empty). Convention tokens and numeric indices are kept verbatim by the
// shape-preserving contract, so they are never valid substitution targets.
func isSubstitutable(tok Token) bool {
	return tok.Text != "" && !tok.IsConvention && !tok.IsNumeric
}
