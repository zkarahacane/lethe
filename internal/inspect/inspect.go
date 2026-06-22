// Package inspect — inspect.go
//
// Inspect is the top-level orchestrator for the full advisory pipeline:
//
//	extractOccurrences → aggregate → tokenize+classify → docFreq+idf →
//	Cluster → (per entity) FakeRoot + applyFakeRoot + score → Proposal
//
// Design decisions:
//
//   - Dependency injection over three seams (Classifier, Clusterer, Namer):
//     Options carries zero-value-safe overrides. Nil fields default to the
//     tier-0 heuristic implementations. This is the SC-6 seam: future ML/LLM
//     tiers are drop-in (RESEARCH Pattern 6).
//
//   - Opaque entity IDs (T-06.2-23 / RESEARCH Open Question 3): Entity.ID is
//     the base32 encoding of the first 8 bytes of SHA-256(SeedForRoot(realRoot)),
//     which is non-reversible and deterministic. The real root value NEVER appears
//     in the ID, in any error message, or in the serialized JSON (json:"-" on
//     Entity.RealRoot is the primary leak guard; ID is the secondary).
//
//   - Deterministic emit (RESEARCH Pitfall 3): every collection is sorted before
//     returning — entities by ID, candidates within each entity by (Category, Value).
//     No wall-clock timestamp is included anywhere in the Proposal struct (see dto.go
//     comment for rationale).
//
//   - Errors (T-06.2-10): raw infrastructure values never appear in error messages;
//     all error strings use opaque refs or neutral context.
//
//   - Advisory only: Inspect calls engine.Detect (read-only, no Store writes).
//     The only Store-write path is Freeze (freeze.go), which is a separate call
//     made after human review of the Proposal.
package inspect

import (
	"context"
	"crypto/sha256"
	"encoding/base32"
	"fmt"
	"sort"

	"github.com/zkarahacane/lethe/internal/engine"
)

// Options controls the behaviour of Inspect. Zero value is valid and uses all
// tier-0 defaults (heuristicClassifier, unionFindClusterer, heuristicNamer).
type Options struct {
	// Classifier overrides the keep/rename classifier. If nil, a
	// newHeuristicClassifier(ConventionExtra) is used.
	Classifier Classifier

	// Clusterer overrides the family-clustering algorithm. If nil,
	// unionFindClusterer{anchorMaxSpread: 0.5} is used.
	Clusterer Clusterer

	// Namer overrides the fake-root generator. If nil, heuristicNamer{eng}
	// is used (requires the Engine passed to Inspect).
	Namer Namer

	// ConventionExtra is a list of operator-supplied extra convention words
	// merged into the vocabulary used by the default heuristicClassifier.
	// Ignored when Classifier is non-nil.
	ConventionExtra []string

	// IncludeLow, when true, includes low-confidence entities (Checked=false)
	// in the returned Proposal. False by default: the review UI hides them
	// until the operator opts in (CONTEXT Open Question 2).
	IncludeLow bool

	// IgnoreGlobs is an optional set of gitignore/glob-ish patterns. Any
	// HEAD-tracked file whose repo-relative path matches one of these patterns
	// is skipped during extraction (engine.Detect is never run on it), so it
	// contributes no candidates to the proposal. This is the analysis-time half
	// of the letheignore feature — it lets the operator exclude noisy or
	// dependency files (vendored deps, lockfiles, Dockerfiles, generated code)
	// from the scan.
	//
	// Matching semantics (see ignore.go): patterns containing '/' match the full
	// repo-relative path, patterns without '/' match the basename, and `**`
	// matches across path segments (e.g. "vendor/**", "third_party/**",
	// "**/*.lock", "Dockerfile*", "*.pb.go").
	//
	// Default empty slice = no filtering (full back-compat).
	IgnoreGlobs []string

	// DisableNoiseGazetteer, when true, short-circuits the Phase-25 noise
	// gazetteer KEEP/suppression branch in filterOccurrences (Stage 1b),
	// reproducing the pre-gazetteer SPIKE-3 baseline condition: gazetteer-noise
	// terms, public-infra-SLD FQDN labels, and RFC-2606/localhost/example.*
	// endpoints are NOT auto-dropped. The phase-24 build-artifact-namespace and
	// well-known-host filters still apply.
	//
	// Default false = gazetteer ON. Used by TestPrecisionNoiseRatio to measure
	// the baseline-vs-gazetteer noise ratio on the same corpus in one run. No
	// applyDefaults entry is needed (the bool zero value is the intended default).
	DisableNoiseGazetteer bool
}

// applyDefaults returns a copy of opts with nil seam fields replaced by their
// tier-0 implementations.
func applyDefaults(opts Options, eng *engine.Engine) Options {
	if opts.Classifier == nil {
		opts.Classifier = NewHeuristicClassifier(opts.ConventionExtra)
	}
	if opts.Clusterer == nil {
		opts.Clusterer = unionFindClusterer{
			anchorMaxSpread: 0.5,
			vocab:           MergeConvention(opts.ConventionExtra),
		}
	}
	if opts.Namer == nil {
		opts.Namer = heuristicNamer{eng: eng}
	}
	return opts
}

// entityOpaqueID derives an opaque deterministic identifier for an entity from
// the engine seed of its real root. The ID is the base32-encoded first 8 bytes
// of SHA-256(seed_bytes), where seed_bytes is the big-endian encoding of the
// uint64 returned by eng.SeedForRoot(realRoot).
//
// Properties:
//   - Deterministic: same realRoot + same engine secret → same ID.
//   - Non-reversible: SHA-256 of the seed (not of the realRoot itself) prevents
//     brute-forcing even with knowledge of the seed space.
//   - Collision-resistant: 64-bit SHA-256 prefix over a 64-bit space gives
//     negligible collision probability for the small entity counts in practice.
//   - Compact: 13-char base32 (8 bytes, no padding stripped) — usable as a URL
//     slug or log correlation token.
//
// T-06.2-23: this value NEVER contains the raw realRoot.
func entityOpaqueID(eng *engine.Engine, realRoot string) string {
	seed := eng.SeedForRoot(realRoot)
	// Encode seed as big-endian bytes then SHA-256 hash to prevent reversibility.
	seedBytes := [8]byte{
		byte(seed >> 56), byte(seed >> 48), byte(seed >> 40), byte(seed >> 32),
		byte(seed >> 24), byte(seed >> 16), byte(seed >> 8), byte(seed),
	}
	h := sha256.Sum256(seedBytes[:])
	return base32.StdEncoding.EncodeToString(h[:8])
}

// Inspect runs the full advisory pipeline on repoPath and returns a frozen
// Proposal DTO. It is the SC-1 integration entry point: HEAD scan → aggregate
// → tokenize/classify → cluster → name → score → sorted Proposal.
//
// Parameters:
//   - ctx:      cancellation / deadline for the git subprocess calls.
//   - repoPath: path to a git work tree (must pass `git rev-parse --is-inside-work-tree`).
//   - eng:      engine instance providing detection and seeding; never mutated by Inspect.
//   - opts:     DI seam overrides; zero value uses all tier-0 defaults.
//
// Errors:
//   - If repoPath is not a git work tree: "inspect: <path> is not a git work tree: …"
//   - Any other extraction error is wrapped "inspect: …"
//   - No raw infrastructure value appears in any error message (T-06.2-10).
func Inspect(ctx context.Context, repoPath string, eng *engine.Engine, opts Options) (*Proposal, error) {
	opts = applyDefaults(opts, eng)

	// --- Stage 1: EXTRACT ---
	// extractOccurrences walks HEAD-tracked files and calls eng.Detect on each.
	// IgnoreGlobs filters files out of the scan before detection (letheignore).
	occs, err := extractOccurrences(ctx, repoPath, eng, opts.IgnoreGlobs)
	if err != nil {
		return nil, fmt.Errorf("inspect: extract: %w", err)
	}

	// --- Stage 1a: CROSS-STACK HARVEST (Phase 24, additive) ---
	// harvestCandidates walks the SAME HEAD-tracked file set, routes each file by
	// mode, and mines org candidates the K8s-shaped engine.Detect path misses:
	// code imports / package+namespace declarations / dependency manifests
	// (REQ-24-1) and email domains user@DOMAIN (REQ-24-2). These advisory
	// candidates are appended to the occurrence stream BEFORE filterOccurrences/
	// aggregate, so they flow through the identical aggregate→classify→cluster→
	// name→score pipeline. The harvest is additive: engine, freeze, and the
	// Proposal DTO are untouched; the suggest→freeze→Store contract is preserved.
	harvested, err := harvestCandidates(ctx, repoPath, eng, opts.IgnoreGlobs)
	if err != nil {
		return nil, fmt.Errorf("inspect: harvest: %w", err)
	}
	occs = append(occs, harvested...)

	// --- Stage 1b: PRECISION FILTER ---
	// Drop occurrences that are almost certainly detection false positives:
	// Debian/apt package names and Dockerfile build artifacts mis-typed as
	// namespaces, and well-known non-secret system FQDNs such as
	// host.docker.internal / metadata.google.internal (phase 24). Additionally
	// (phase 25, gated on DisableNoiseGazetteer): auto-KEEP gazetteer-noise terms,
	// public-infra-SLD FQDN labels, and RFC-2606/localhost/example.* endpoints.
	// Dropped occurrences never become candidates and are passed through verbatim.
	occs = filterOccurrences(occs, opts.DisableNoiseGazetteer)

	if len(occs) == 0 {
		return &Proposal{
			Version:  ProposalVersion,
			Repo:     repoPath,
			Entities: []Entity{},
		}, nil
	}

	// --- Stage 2: AGGREGATE ---
	// aggregate deduplicates occurrences by value, computing frequency and
	// file-spread. Returns []Candidate sorted by (Category, Value).
	cands := aggregate(occs)

	// --- Stage 3: TOKENIZE + CLASSIFY ---
	// For each candidate, tokenize its value into a Shape and mark convention
	// tokens (IsConvention=true) via the Classifier. The Shape is used later
	// by applyFakeRoot (Stage 6) for shape-preserving substitution.
	shapes := make([]Shape, len(cands))
	for i, c := range cands {
		sh := Tokenize(c.Value, c.Category)
		// Apply the Classifier to each token in the shape.
		for j, tok := range sh.Tokens {
			ctx2 := ClassifyContext{
				Category:   c.Category,
				Frequency:  c.Frequency,
				FileSpread: c.FileSpread,
				// IDF not yet computed; use 0 for classify pass (tier-0 ignores it).
				IDF: 0,
			}
			sh.Tokens[j].IsConvention = opts.Classifier.Keep(tok.Text, ctx2)
		}
		shapes[i] = sh
	}

	// --- Stage 4: IDF ---
	// Compute inverse document frequency over the candidate set. IDF is used as
	// an advisory signal for clustering anchor weighting and confidence scoring.
	// It must NOT be consulted for the keep/rename gate (RESEARCH Pitfall 4).
	df := DocFreq(cands)
	n := len(cands)
	// Build the idf map (token → float64) for use by the Clusterer and scorer.
	idfMap := make(map[string]float64)
	for tok := range df {
		idfMap[tok] = IDF(tok, df, n)
	}

	// --- Stage 5: CLUSTER ---
	// Group candidates into Entity families by shared identifying tokens.
	// The Clusterer sets Entity.RealRoot (highest-IDF token) and sorts each
	// Entity.Candidates slice. FakeRoot, ID, Confidence, Why, Checked are NOT
	// set by the Clusterer.
	entities := opts.Clusterer.Cluster(cands, idfMap)

	// Build a lookup: candidate value → shape index so applyFakeRoot can find
	// the precomputed Shape for each candidate without re-tokenizing.
	shapeByValue := make(map[string]int, len(cands))
	for i, c := range cands {
		shapeByValue[c.Value] = i
	}

	// --- Stage 6a: ASSIGN ROOTS + IDS, THEN SORT ---
	// Derive each entity's FakeRoot and opaque ID first, then sort entities by ID
	// BEFORE assembling candidate fakes. Sorting here (rather than at Stage 8)
	// makes the post-assembly uniqueness gate (Stage 6b) deterministic: the order
	// in which fakes are "claimed" is the final, stable emit order, so the same
	// repo + secret always resolves collisions identically (T-06.2 determinism).
	for ei := range entities {
		realRoot := entities[ei].RealRoot
		entities[ei].FakeRoot = opts.Namer.FakeRoot(realRoot, 0)
		// Opaque deterministic entity ID (T-06.2-23, RESEARCH Open Question 3).
		entities[ei].ID = entityOpaqueID(eng, realRoot)
	}
	sort.Slice(entities, func(i, j int) bool {
		return entities[i].ID < entities[j].ID
	})

	// --- Stage 6b: APPLY FAKE ROOT + POST-ASSEMBLY UNIQUENESS GATE ---
	// For each candidate, assemble the full fake string and ENFORCE that the
	// assembled fake is unique across the WHOLE proposal (Task 1). Two distinct
	// real values must never assemble to the same fake — otherwise a
	// "select-all → freeze" batch would hit the Store's reverse-collision guard
	// mid-batch and leave a partial freeze. On a collision we deterministically
	// advance the substitution probe and re-assemble until the assembled fake is
	// unique. Determinism is preserved because (i) entities/candidates are
	// processed in a fixed sorted order and (ii) the probe advance is a pure
	// function of the inputs.
	//
	// Category routing (requirement B): IPv4 candidates go through the engine's
	// structure-preserving private-IP generator (Namer.FakeIPv4) — applyFakeRoot
	// is a no-op on numeric octets and would silently pass the IP through. All
	// other categories use applyFakeRootProbe, which substitutes the best present
	// token when the family root is absent from a candidate's shape (requirement C).
	//
	// passthrough[ei][ci] records candidates whose suggestion still equals their
	// value (no genuine anonymization was possible) so Stage 7 can downgrade them
	// to low confidence with a manual-attention why (requirement A/E). A
	// passthrough is NOT entered into the claimed set: the value is the real
	// string (left verbatim for manual attention), not a minted fake, so it
	// cannot collide a real fake and must not block a legitimate identical fake.
	const maxProbe = 1 << 16 // bound the collision-resolution loop (defensive)
	claimed := make(map[string]struct{}, len(cands))
	passthrough := make([][]bool, len(entities))
	for ei := range entities {
		realRoot := entities[ei].RealRoot
		fakeRoot := entities[ei].FakeRoot

		passthrough[ei] = make([]bool, len(entities[ei].Candidates))
		for ci := range entities[ei].Candidates {
			val := entities[ei].Candidates[ci].Value
			cat := entities[ei].Candidates[ci].Category

			var fake string
			var subMappings []SubMapping
			isPassthrough := false

			if cat == engine.CategoryIPv4 {
				// Route through the engine generator (GEN-02): preserves the
				// private /8 prefix, randomizes the rest, valid + deterministic.
				// Advance the probe on collision so two distinct source IPs never
				// map to the same fake IP within the proposal.
				probe := uint64(0)
				for {
					fake = opts.Namer.FakeIPv4(val, probe)
					if _, taken := claimed[fake]; !taken || probe >= maxProbe {
						break
					}
					probe++
				}
			} else {
				shapeIdx, ok := shapeByValue[val]
				if !ok {
					// A custom Clusterer returned a candidate value not present in
					// the aggregate set — there is no precomputed Shape for it.
					// Falling through to shapes[0] would silently apply the wrong
					// tokenization shape to this candidate (WR-03).
					return nil, fmt.Errorf("inspect: clusterer returned unknown candidate value (ref=%s): not in aggregate set", inspectOpaqueRef(val))
				}
				sh := shapes[shapeIdx]

				probe := uint64(0)
				var substituted bool
				for {
					// D-03: applyFakeRootProbeDecomposed rewrites EVERY org-classified
					// token and returns the per-segment decomposition (org root +
					// compound segments → fakes) so Freeze (Plan 02) can emit one Store
					// row per segment — including the bare org-root row that lets the
					// store-driven sweep substitute the root everywhere, inside
					// compounds too.
					fake, substituted, subMappings = applyFakeRootProbeDecomposed(sh, realRoot, fakeRoot, opts.Namer, probe)
					// A non-substituted result equals the value (no anonymization
					// was possible). Such a passthrough cannot be made unique by
					// advancing the probe — there is no token to vary — so stop and
					// flag it for manual attention.
					if !substituted {
						isPassthrough = true
						break
					}
					if _, taken := claimed[fake]; !taken || probe >= maxProbe {
						break
					}
					probe++
				}
			}

			entities[ei].Candidates[ci].Suggestion = Suggestion{
				Fake: fake,
				// SubMappings carries the per-segment decomposition (D-03) consumed
				// by Freeze/preview. Empty for IPv4 and single-token shapes.
				SubMappings: subMappings,
				// Confidence and Why on Suggestion are filled after entity-level
				// scoring below; we need the entity confidence first.
			}

			// Passthrough = the proposed fake is byte-identical to the real value:
			// no anonymization happened (requirement A). This is the signal the
			// scorer uses to force low-confidence-manual on this candidate.
			passthrough[ei][ci] = isPassthrough || fake == val

			// Claim genuinely-minted fakes only so the uniqueness gate can detect
			// future collisions. Passthroughs are real values, not fakes.
			if !passthrough[ei][ci] {
				claimed[fake] = struct{}{}
			}
		}
	}

	// --- Stage 7: SCORE ---
	// Assign Confidence, Why, and Checked to each entity. Also propagate
	// Confidence/Why down to each Candidate.Suggestion. Passthrough candidates
	// are overridden to low confidence with a manual-attention why so a
	// non-anonymized value is never presented as a confident suggestion.
	for ei := range entities {
		conf, why, checked := score(entities[ei], idfMap)
		entities[ei].Confidence = conf
		entities[ei].Why = why
		entities[ei].Checked = checked

		// IncludeLow=false: mark low-confidence entities unchecked.
		// (already set by score, but enforce the IncludeLow opt-in gate here too)
		if conf == ConfidenceLow && !opts.IncludeLow {
			entities[ei].Checked = false
		}

		// Propagate confidence/why to each Suggestion, with a per-candidate
		// passthrough override (requirement E).
		for ci := range entities[ei].Candidates {
			if passthrough[ei][ci] {
				entities[ei].Candidates[ci].Suggestion.Confidence = ConfidenceLow
				entities[ei].Candidates[ci].Suggestion.Why = passthroughWhy
				continue
			}
			entities[ei].Candidates[ci].Suggestion.Confidence = conf
			entities[ei].Candidates[ci].Suggestion.Why = why
		}
	}

	// --- Stage 7a: NAMESPACE DISPOSITION (Phase 24, REQ-24-5) ---
	// An entity carrying a CategoryNamespace candidate whose value is NOT an
	// allowlisted tool/system namespace, ecosystem entity, or fully-conventional
	// namespace is surfaced for review as AMBIGUOUS: forced to ConfidenceLow +
	// Checked=false so it appears in the Proposal but Freeze skips it unless
	// IncludeLow. This inverts the prior blanket-keep-unknown default
	// (surface-unless-known). A recognized namespace (kube-system, ingress-nginx)
	// classifies dispKeep and is left exactly as the pipeline scored it — never
	// downgraded. This pass is additive and suggestion-only: it only LOWERS
	// confidence + UNCHECKS; it never auto-applies anything (T-24-05).
	for ei := range entities {
		ambiguousNS := false
		for _, c := range entities[ei].Candidates {
			if c.Category == engine.CategoryNamespace &&
				classifyNamespaceDisposition(c.Value) == dispAmbiguous {
				ambiguousNS = true
				break
			}
		}
		if !ambiguousNS {
			continue
		}
		entities[ei].Confidence = ConfidenceLow
		entities[ei].Checked = false
		entities[ei].Why = namespaceAmbiguousWhy
		for ci := range entities[ei].Candidates {
			// Preserve a per-candidate passthrough why (a non-anonymizable value
			// already carries the manual-attention signal); otherwise flag the
			// candidate for namespace review at low confidence.
			if passthrough[ei][ci] {
				continue
			}
			entities[ei].Candidates[ci].Suggestion.Confidence = ConfidenceLow
			entities[ei].Candidates[ci].Suggestion.Why = namespaceAmbiguousWhy
		}
	}

	// --- Stage 7b: PER-CANDIDATE CHECKED INIT (quick-260612-hyz FIX 3) ---
	// Runs AFTER the LAST stages that mutate entity Checked (Stage 7 scoring +
	// the Stage 7a namespace disposition). Each candidate of a CHECKED entity
	// gets a FRESH explicit Checked=true (never one shared pointer across
	// candidates — a client toggling one row must not flip its siblings).
	//
	// DELIBERATE asymmetry: candidates of an UNCHECKED entity stay nil. nil =
	// "inherit the entity decision" (the dto.go tri-state), so the documented
	// entity-flip flow — an operator/raw-API client setting ONLY
	// entity.checked=true on a previously-unchecked entity before posting back
	// to freeze — keeps working byte-identically. Propagating an explicit
	// false here would make that flow silently freeze NOTHING (the explicit
	// per-candidate false would veto every row of the re-checked entity).
	for ei := range entities {
		if !entities[ei].Checked {
			continue
		}
		for ci := range entities[ei].Candidates {
			v := true
			entities[ei].Candidates[ci].Checked = &v
		}
	}

	// --- Stage 8: EMIT (deterministic, RESEARCH Pitfall 3) ---
	// Entities were already sorted by ID at Stage 6a (so the uniqueness gate's
	// claim order equals the emit order); the slice is not reordered afterwards.
	// The Clusterer already sorted candidates within each entity by (Category,
	// Value). No further sort is needed here.

	return &Proposal{
		Version:  ProposalVersion,
		Repo:     repoPath,
		Entities: entities,
	}, nil
}
