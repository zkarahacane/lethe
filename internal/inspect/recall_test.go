package inspect

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zkarahacane/lethe/internal/engine"
	"github.com/zkarahacane/lethe/internal/mapping"
)

// recallTopN is the documented top-N window the organic-recall gate inspects.
// A labeled org token must appear among the top-N surfaced (AMBIGUOUS/STRIP)
// review candidates, ordered by org-specificity rank, for the fixture to count
// as a recall hit. N=10 is generous (the review queue is short) yet strict
// enough that a buried token (below 10 noise candidates) is a miss.
const recallTopN = 10

// recallFixture binds one synthetic fixture file to the hand-labeled org token
// the harness asserts is surfaced in the top-N review candidates. The fixtures
// reproduce the SPIKE-3 §6 failure shapes with INVENTED org names ONLY — no
// client repo content is ever committed (T-24-09 / CONTEXT decision 9 + risk).
type recallFixture struct {
	file        string // path under testdata/recall/
	labeled     string // hand-labeled real org token expected in top-N
	description string // the failure shape this fixture reproduces
}

// recallFixtures is the labeled corpus. Each row reproduces a distinct SPIKE-3
// recall hole. The gate (TestOrganicRecall) passes when ≥6 of these 7 labeled
// tokens are surfaced in the top-N review candidates.
var recallFixtures = []recallFixture{
	{"orgcorp_csharp.cs", "orgcorp", "C# reverse-DNS namespace (Orgcorp.Billing.*)"},
	{"orgcorp_email.md", "orgcorp", "org domain via user@orgcorp.example email"},
	{"xyz_resource.tf", "xyz", "ENV-CODE-ROLE-NN structured resource code (P-XYZ-RG-…)"},
	{"portefeuille_values.yaml", "portefeuille", "unknown org namespace (portefeuille-prod)"},
	{"recurring_token.yaml", "zorg", "recurring non-dictionary org token (zorg-*)"},
	{"org_fqdn.go", "orgmetrics", "full-FQDN org domain + RFC-2606 decoy de-prioritized"},
	{"zorg_lgtm.yaml", "zorg", "best-case .local svc FQDN carrying an org root (must stay caught)"},
}

// readRecallFixture loads a single synthetic fixture file from testdata/recall/.
func readRecallFixture(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", "recall", name))
	require.NoErrorf(t, err, "reading recall fixture %s", name)
	return string(b)
}

// surfacedReviewValues runs Inspect on a one-file fixture repo and returns the
// surfaced REVIEW candidate values (the AMBIGUOUS/STRIP queue) ordered by the
// production org-specificity rank (rankCandidates). "Surfaced for review" = any
// candidate whose suggestion was genuinely anonymized OR whose entity is the
// low-confidence/unchecked AMBIGUOUS band — i.e. the values a human reviewer
// would see, ordered most-org-specific first.
//
// It is a thin wrapper over surfacedReviewValuesForRepo (the ONE shared
// "surfaced review candidate" definition, D-09): a single-file corpus with the
// default Options{IncludeLow:true}, so the organic-recall behavior is exactly as
// before. TestPrecisionNoiseRatio (precision_noise_test.go) calls the same shared
// helper with a multi-file corpus and the DisableNoiseGazetteer toggle, so both
// metrics share one surfacing path.
func surfacedReviewValues(t *testing.T, fixtureFile, content string) []string {
	t.Helper()
	// Use the fixture's own extension so routeMode classifies it correctly
	// (e.g. .cs → code, .md → prose, .tf/.yaml → iac, .go → code).
	return surfacedReviewValuesForRepo(t,
		map[string]string{fixtureFile: content},
		Options{IncludeLow: true})
}

// surfacedReviewValuesForRepo is the ONE shared definition of "surfaced review
// candidate" (D-09). It builds a (possibly multi-file) fixture repo from corpus,
// runs Inspect with the given opts, and returns the surfaced AMBIGUOUS/STRIP
// review candidate values ordered by the production org-specificity rank
// (rankCandidates). Both the organic-recall gate (surfacedReviewValues, single
// file, gazetteer default) and the precision-noise gate (TestPrecisionNoiseRatio,
// four-file corpus, DisableNoiseGazetteer toggled) consume THIS function so a
// "surfaced for review" candidate means the same thing for both metrics.
//
// A candidate is "surfaced for review" when it is not a confident KEEP: either
// the entity is low-confidence (AMBIGUOUS) or the candidate was genuinely
// anonymized (Suggestion.Fake != Value, i.e. a STRIP).
func surfacedReviewValuesForRepo(t *testing.T, corpus map[string]string, opts Options) []string {
	t.Helper()

	repo := buildFixtureRepo(t, corpus)

	eng := newInspectTestEngine(t, "recall-harness-secret")
	p, err := Inspect(context.Background(), repo, eng, opts)
	require.NoError(t, err)
	require.NotNil(t, p)

	var review []Candidate
	for _, ent := range p.Entities {
		for _, c := range ent.Candidates {
			anonymized := c.Suggestion.Fake != "" && c.Suggestion.Fake != c.Value
			ambiguous := ent.Confidence == ConfidenceLow || !ent.Checked
			if anonymized || ambiguous {
				review = append(review, c)
			}
		}
	}

	ranked := rankCandidates(review)
	out := make([]string, 0, len(ranked))
	for _, c := range ranked {
		out = append(out, c.Value)
	}
	return out
}

// tokenSurfacedInTopN reports whether the labeled org token appears (as a token
// or substring) within any of the top-N surfaced review candidate values. The
// labeled token may be embedded in a larger value (orgmetrics inside
// logs-prod3.orgmetrics.net; xyz inside P-XYZ-RG-REACT-01), so containment over
// the dash/dot-delimited value is the recall test.
func tokenSurfacedInTopN(labeled string, ranked []string, n int) bool {
	if n > len(ranked) {
		n = len(ranked)
	}
	lt := strings.ToLower(labeled)
	for _, v := range ranked[:n] {
		lv := strings.ToLower(v)
		if lv == lt || strings.Contains(lv, lt) {
			return true
		}
	}
	return false
}

// TestOrganicRecall is the PHASE-24 SUCCESS GATE (REQ-24-7). For each of the 7
// labeled synthetic fixtures it runs the full Inspect pipeline, collects the
// surfaced AMBIGUOUS/STRIP review candidates ordered by org-specificity rank,
// and asserts the hand-labeled real org token appears in the top-N. The suite
// PASSES when ≥6 of 7 tokens are surfaced and FAILS — naming the regressed
// token — if a labeled token drops out of top-N. This REPLACES the injection-
// only metric (which scored 100% while organic surfacing was 0/4).
func TestOrganicRecall(t *testing.T) {
	hits := 0
	var missed []string

	for _, fx := range recallFixtures {
		fx := fx
		t.Run(fx.file, func(t *testing.T) {
			content := readRecallFixture(t, fx.file)
			ranked := surfacedReviewValues(t, fx.file, content)

			if tokenSurfacedInTopN(fx.labeled, ranked, recallTopN) {
				hits++
				return
			}
			missed = append(missed, fx.labeled)
			// A per-fixture failure that NAMES the regressed token (the gate must
			// fail loudly on regression). Not fatal at the subtest level so the
			// aggregate ≥6/7 gate below can still evaluate the whole corpus.
			t.Errorf("RECALL MISS: labeled org token %q (%s) not in top-%d surfaced review candidates; got top: %v",
				fx.labeled, fx.description, recallTopN, topNFor(ranked, recallTopN))
		})
	}

	// The aggregate gate: ≥6 of 7 labeled tokens must be surfaced.
	require.GreaterOrEqualf(t, hits, 6,
		"ORGANIC-RECALL GATE FAILED: only %d/7 labeled tokens surfaced in top-%d (need ≥6); missed: %v",
		hits, recallTopN, missed)
	t.Logf("organic-recall: %d/7 labeled tokens surfaced in top-%d (gate ≥6/7)", hits, recallTopN)
}

// topNFor returns the first n elements of ranked (or all if fewer) for failure
// diagnostics.
func topNFor(ranked []string, n int) []string {
	if n > len(ranked) {
		n = len(ranked)
	}
	return ranked[:n]
}

// TestRoundTripIdentity is the REQ-24-8 bijection guard: after Inspect produces
// a Proposal and Freeze promotes the checked suggestions into a Store-backed
// engine, anonymize→deanonymize must reproduce the original frozen values
// byte-for-byte. This proves the ranking/recall additions did NOT regress the
// suggest→freeze→Store bijective contract (the Freeze path is unchanged; the
// round-trip is delegated to engine.Store, mirroring freeze_test.go's idiom).
func TestRoundTripIdentity(t *testing.T) {
	dir := t.TempDir()
	store, err := mapping.Open(filepath.Join(dir, "roundtrip.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	eng, err := engine.New([]byte("recall-roundtrip-secret"), store)
	require.NoError(t, err)

	// A small fixture with a clearly-anonymizable org family (payment→fake).
	repo := buildFixtureRepo(t, map[string]string{
		"deploy/prod.yaml": strings.Join([]string{
			"namespace: payment-service-prod",
			"host: payment.prod.internal",
			"replica: payment-cache-prod",
		}, "\n") + "\n",
		"config/svc.yaml": strings.Join([]string{
			"namespace: payment-service-prod",
			"endpoint: payment.prod.internal",
		}, "\n") + "\n",
	})

	p, err := Inspect(context.Background(), repo, eng, Options{IncludeLow: true})
	require.NoError(t, err)
	require.NotNil(t, p)

	// Freeze the proposal into the store, simulating an operator who approved the
	// surfaced review candidates (IncludeLow=true freezes the AMBIGUOUS/low band
	// too — post-Plan-02 an org namespace like payment-service-prod is surfaced as
	// AMBIGUOUS, so a default freeze would persist nothing and there would be no
	// mapping to round-trip). The bijective Freeze→Store path is unchanged; this
	// test asserts that path is still identity-preserving after the ranking work.
	require.NoError(t, Freeze(store, p, FreezeOptions{IncludeLow: true}))

	// For every frozen (genuinely-anonymized) candidate, assert the round-trip:
	// anonymize(value) == fake AND deanonymize(fake) == value.
	frozen := 0
	for _, ent := range p.Entities {
		for _, c := range ent.Candidates {
			if c.Suggestion.Fake == "" || c.Suggestion.Fake == c.Value {
				continue // passthrough — nothing was frozen for this candidate
			}
			storedFake, found, err := store.Get(c.Value)
			require.NoError(t, err)
			if !found {
				continue // candidate not frozen
			}
			frozen++
			assert.Equalf(t, c.Suggestion.Fake, storedFake,
				"store must hold the frozen fake for %q", c.Value)

			// Round-trip: anonymize the original yields the fake; deanonymize the
			// fake recovers the original byte-for-byte.
			anon, err := eng.Anonymize([]byte(c.Value))
			require.NoError(t, err)
			assert.Equalf(t, storedFake, string(anon),
				"anonymize(%q) must == frozen fake %q", c.Value, storedFake)

			deanon, err := eng.Deanonymize([]byte(storedFake))
			require.NoError(t, err)
			assert.Equalf(t, c.Value, string(deanon),
				"deanonymize(%q) must == %q (byte-identical round-trip)", storedFake, c.Value)
		}
	}

	require.Greaterf(t, frozen, 0,
		"the round-trip fixture must freeze at least one anonymized candidate (got %d)", frozen)
}

// TestSuggestionOnly_NothingAutoApplied is the REQ-24-8 suggestion-only closure
// gate: the ranking/recall additions must NOT auto-apply any mapping. With the
// DEFAULT FreezeOptions (IncludeLow=false), an org family that surfaces as
// AMBIGUOUS (post-Plan-02, an unknown org namespace is low/unchecked) must NOT be
// persisted — the human reviewer's opt-in (IncludeLow) is the ONLY path that
// freezes it. This proves nothing in Plans 01–03 strips/applies a binding without
// passing through an operator-approved Freeze (the goal-backward suggestion-only
// invariant — detection/ranking changes feed the SAME suggest→validate→freeze flow).
func TestSuggestionOnly_NothingAutoApplied(t *testing.T) {
	dir := t.TempDir()
	store, err := mapping.Open(filepath.Join(dir, "suggestonly.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	eng, err := engine.New([]byte("suggestion-only-secret"), store)
	require.NoError(t, err)

	repo := buildFixtureRepo(t, map[string]string{
		"infra/values.yaml": strings.Join([]string{
			"namespace: portefeuille-prod",
			"namespace: portefeuille-prod",
		}, "\n") + "\n",
	})

	p, err := Inspect(context.Background(), repo, eng, Options{IncludeLow: true})
	require.NoError(t, err)
	require.NotNil(t, p)

	// The unknown org namespace MUST be surfaced for review (recall), but as the
	// AMBIGUOUS band (ConfidenceLow + Checked=false) — never as a confident KEEP
	// and never auto-applied.
	var surfaced bool
	for _, ent := range p.Entities {
		for _, c := range ent.Candidates {
			if strings.Contains(strings.ToLower(c.Value), "portefeuille") {
				surfaced = true
				assert.Equal(t, ConfidenceLow, ent.Confidence,
					"surfaced unknown org namespace must be AMBIGUOUS (ConfidenceLow)")
				assert.False(t, ent.Checked,
					"surfaced unknown org namespace must be unchecked (operator must opt in)")
			}
		}
	}
	require.True(t, surfaced,
		"the unknown org namespace must be SURFACED for review (recall), not dropped")

	// DEFAULT freeze (IncludeLow=false): the AMBIGUOUS family is NOT auto-applied.
	require.NoError(t, Freeze(store, p, FreezeOptions{}))

	entries, err := store.List()
	require.NoError(t, err)
	assert.Lenf(t, entries, 0,
		"DEFAULT freeze must auto-apply NOTHING for an AMBIGUOUS-only proposal (suggestion-only); store had %d entries", len(entries))

	_, found, err := store.Get("portefeuille-prod")
	require.NoError(t, err)
	assert.False(t, found,
		"the AMBIGUOUS org namespace must NOT be in the store after a default freeze (nothing auto-applied)")
}
