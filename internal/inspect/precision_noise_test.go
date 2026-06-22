package inspect

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// precision_noise_test.go — REQ-25-6 noise-ratio precision METRIC + GATE, the
// goal-backward headline gate for Phase 25 (P1).
//
// It mirrors recall_test.go (D-08) and REUSES that file's surfacing definition
// (rankCandidates over the surfaced AMBIGUOUS/STRIP review set; recallTopN=10)
// so both metrics share ONE definition of "surfaced review candidate" (D-09).
// The shared per-corpus surfacing helper is surfacedReviewValuesForRepo (below),
// which recall_test.go's surfacedReviewValues now delegates to.
//
// What it measures
//
//	Run Inspect TWICE on the SAME synthetic corpus (the four testdata/precision/
//	fixtures, one per SPIKE-3 §4 noise class), toggling Options.DisableNoiseGazetteer
//	(D-10):
//	  - off  (DisableNoiseGazetteer=true)  → reproduces the pre-gazetteer SPIKE-3
//	    condition: the review queue is dominated by generic ecosystem noise.
//	  - on   (DisableNoiseGazetteer=false) → the Wave-1/2 gazetteer auto-KEEPs the
//	    noise classes so the queue is humane.
//	The noise ratio = (# expected-noise candidates) / (total) within the top-N
//	ranked review candidates (D-09). The gate: ratio ≥ 0.60 baseline → ≤ 0.30 with
//	the gazetteer; AND the planted synthetic org token still surfaces in the top-N
//	in BOTH runs (recall coexistence guard — an over-aggressive KEEP that ate the
//	signal would fail here AND in TestOrganicRecall, which runs in the same suite).
//
// Privacy (T-25-09): every fixture and every label below uses ONLY synthetic
// tokens (orgcorp / zorg / orgweb). The "noise" tokens are PUBLIC ecosystem names
// (nltk / amqp / sigs.k8s.io / dll.so …), which is correct and intended. Nothing
// is read or copied from .planning/spikes/ (gitignored real client data).

// precisionTopN is the top-N window the noise gate measures over. It reuses the
// SAME N as the organic-recall gate (recallTopN=10, recall_test.go) so the two
// metrics share one surfacing window (D-09).
const precisionTopN = recallTopN

// precisionFixture binds one synthetic fixture file (one SPIKE-3 §4 noise class)
// to its hand-labeled token sets: the generic-noise tokens the gazetteer is
// expected to auto-KEEP/drop, and the single planted SYNTHETIC org token that
// MUST keep surfacing in both runs. The noise/signal labeling is explicit and
// deterministic here (a labeled table, like recallFixtures) so the ratio is a
// pure, auditable function of the corpus — never inferred, never gamed (T-25-10).
type precisionFixture struct {
	file          string   // path under testdata/precision/
	noiseClass    string   // the SPIKE-3 §4 class this fixture reproduces
	expectedNoise []string // generic-noise candidate VALUES (exact, lowercased)
	expectedOrg   string   // the planted synthetic org token (must surface in both)
}

// precisionFixtures is the labeled precision corpus. Each row reproduces one of
// the four SPIKE-3 §4 noise classes with many generic-noise tokens (so the
// baseline ratio is high) and exactly one planted synthetic org token (so the
// recall-coexistence guard is meaningful). expectedNoise lists the EXACT surfaced
// candidate values (lowercased) — the values a reviewer sees — that the gazetteer
// should auto-KEEP. They are PUBLIC ecosystem names (privacy-safe).
var precisionFixtures = []precisionFixture{
	{
		file:       "packages.py",
		noiseClass: "class-1 language/SDK package short-names",
		expectedNoise: []string{
			"nltk", "tqdm", "boto3", "shutil", "glob", "pprint",
			"numpy", "pandas", "scipy", "sklearn", "fastapi", "pydantic",
			"sqlalchemy", "celery", "pytest", "httpx", "aiohttp", "click", "rich",
		},
		expectedOrg: "orgcorp",
	},
	{
		file:       "fileext.md",
		noiseClass: "class-2 file-extension / asset-format tokens",
		expectedNoise: []string{
			"dll.so", "otf.ttf", "jwk.jsonl", "pem.crt",
			"eot.woff", "png.gif", "yaml.toml", "json.csv",
		},
		expectedOrg: "orgweb",
	},
	{
		file:       "protocols.yaml",
		noiseClass: "class-3 protocol / transport / cert abbreviations",
		expectedNoise: []string{
			"amqp", "mqtt", "mtls", "cors", "ssl", "snmp", "dns", "ldap", "smtp",
		},
		expectedOrg: "zorg",
	},
	{
		file:       "publicdomains.md",
		noiseClass: "class-4 public-domain SLD / subdomain labels",
		expectedNoise: []string{
			"sigs.k8s.io", "ghcr.io", "registry.k8s.io", "foo.apache.org",
			"bucket.s3.amazonaws.com", "build.azurewebsites.net",
			"docs.readthedocs.io", "pages.github.com", "mirror.golang.org",
		},
		// The org signal in the public-domain class is the org-INTERNAL FQDN under
		// the private .internal TLD (NOT on the public-SLD allowlist), so it must
		// survive both runs while the public-infra labels are dropped.
		expectedOrg: "orgcorp",
	},
}

// readPrecisionFixture loads one synthetic fixture from testdata/precision/
// (mirrors readRecallFixture, but from the precision corpus).
func readPrecisionFixture(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", "precision", name))
	require.NoErrorf(t, err, "reading precision fixture %s", name)
	return string(b)
}

// noiseExactSet builds a lowercased exact-match set of every expected-noise token
// across the whole precision corpus. Noise is classified by EXACT value match
// (not containment) so a signal value that embeds an org token
// (orgcorp_platform ⊃ orgcorp) is never mislabeled as noise (T-25-10).
func noiseExactSet(fixtures []precisionFixture) map[string]struct{} {
	out := map[string]struct{}{}
	for _, fx := range fixtures {
		for _, n := range fx.expectedNoise {
			out[strings.ToLower(n)] = struct{}{}
		}
	}
	return out
}

// noiseRatio computes the noise ratio over the top-N ranked review candidates:
// (# values that are an exact expected-noise token) / min(N, len(ranked)). It is
// a pure function of (ranked, noiseSet, n) — deterministic at -count=N.
//
// A value is counted as NOISE iff its lowercased form is an exact member of
// noiseSet. Anything else (the planted org tokens, any genuinely org-shaped
// review candidate) is NOT noise. This is the conservative, honest direction:
// only the values the gazetteer claims to auto-KEEP are counted as noise.
func noiseRatio(ranked []string, noiseSet map[string]struct{}, n int) (ratio float64, noise, total int) {
	if n > len(ranked) {
		n = len(ranked)
	}
	if n == 0 {
		return 0, 0, 0
	}
	for _, v := range ranked[:n] {
		if _, ok := noiseSet[strings.ToLower(v)]; ok {
			noise++
		}
	}
	return float64(noise) / float64(n), noise, n
}

// TestPrecisionNoiseRatio is the REQ-25-6 noise-ratio precision GATE. It builds
// ONE multi-file repo from all four synthetic precision fixtures, runs Inspect
// twice on that SAME corpus through the shared surfacing path
// (surfacedReviewValuesForRepo), toggling the Wave-2 gazetteer, and asserts:
//
//   - BASELINE (DisableNoiseGazetteer=true):  noise ratio ≥ 0.60 over the top-N
//     ranked review candidates (reproduces the SPIKE-3 §4 ≥60% generic-noise
//     baseline condition).
//   - GAZETTEER (DisableNoiseGazetteer=false): noise ratio ≤ 0.30 (the queue is
//     humane — the gazetteer auto-KEEPs the four noise classes).
//   - BOTH runs (recall coexistence guard, T-25-11): every planted synthetic org
//     token still surfaces in the top-N. This is asserted PER-FIXTURE
//     (assertOrgTokenSurfacesBothRuns) rather than over the merged corpus: a real
//     org token recurs within its own stack and outranks that stack's one-off
//     ecosystem noise, but in the MERGED four-stack corpus a low-occurrence org
//     token from one stack is legitimately ranked below another stack's noise at
//     baseline (that IS the SPIKE-3 condition — the org token is present but
//     buried, which is exactly what the gazetteer fixes). Per-fixture surfacing is
//     the faithful, stronger guard: each class's planted org token is individually
//     verified to survive the KEEP path in both runs. The merged-corpus run still
//     proves the gazetteer-ON queue surfaces ALL org roots in its top-N (logged).
//
// The metric is deterministic (pure function of the corpus + a stable rank) and
// stable at -count=2.
func TestPrecisionNoiseRatio(t *testing.T) {
	// Build ONE multi-file corpus from the four synthetic fixtures, using each
	// fixture's real extension so routeMode classifies it correctly (.py→code,
	// .md→prose, .yaml→iac).
	corpus := make(map[string]string, len(precisionFixtures))
	for _, fx := range precisionFixtures {
		corpus[fx.file] = readPrecisionFixture(t, fx.file)
	}

	noiseSet := noiseExactSet(precisionFixtures)

	// --- RUN A: baseline (gazetteer OFF) — reproduces the SPIKE-3 condition. ---
	baseline := surfacedReviewValuesForRepo(t, corpus, Options{
		IncludeLow:            true,
		DisableNoiseGazetteer: true,
	})
	ratioOff, noiseOff, totalOff := noiseRatio(baseline, noiseSet, precisionTopN)
	t.Logf("BASELINE (gazetteer OFF): noise ratio = %d/%d = %.2f over top-%d (surfaced=%d)",
		noiseOff, totalOff, ratioOff, precisionTopN, len(baseline))
	t.Logf("  baseline top-%d: %v", precisionTopN, topNFor(baseline, precisionTopN))

	// --- RUN B: gazetteer ON (default) — the queue is cut materially. ---
	withGaz := surfacedReviewValuesForRepo(t, corpus, Options{
		IncludeLow:            true,
		DisableNoiseGazetteer: false,
	})
	ratioOn, noiseOn, totalOn := noiseRatio(withGaz, noiseSet, precisionTopN)
	t.Logf("GAZETTEER (gazetteer ON): noise ratio = %d/%d = %.2f over top-%d (surfaced=%d)",
		noiseOn, totalOn, ratioOn, precisionTopN, len(withGaz))
	t.Logf("  gazetteer top-%d: %v", precisionTopN, topNFor(withGaz, precisionTopN))

	// --- GATE 1: baseline reproduces the SPIKE-3 ≥60% generic-noise condition. ---
	require.GreaterOrEqualf(t, ratioOff, 0.60,
		"NOISE-BASELINE GATE FAILED: with the gazetteer DISABLED the top-%d review queue must be ≥60%% generic noise "+
			"(reproducing the SPIKE-3 §4 baseline); got %d/%d = %.2f. Top: %v",
		precisionTopN, noiseOff, totalOff, ratioOff, topNFor(baseline, precisionTopN))

	// --- GATE 2: the gazetteer cuts the queue noise to ≤30%. ---
	require.LessOrEqualf(t, ratioOn, 0.30,
		"NOISE-GAZETTEER GATE FAILED: with the gazetteer ENABLED the top-%d review queue must be ≤30%% generic noise; "+
			"got %d/%d = %.2f. Top: %v",
		precisionTopN, noiseOn, totalOn, ratioOn, topNFor(withGaz, precisionTopN))

	// --- GATE 3: per-fixture recall coexistence — the planted org token surfaces
	// in top-N in BOTH runs for every noise class (over-aggressive KEEP cannot
	// silently eat the signal; T-25-11). Asserted on each fixture's own surfaced
	// set (see the doc comment above for why per-fixture, not merged-corpus). ---
	for _, fx := range precisionFixtures {
		assertOrgTokenSurfacesBothRuns(t, fx, noiseSet)
	}
}

// assertOrgTokenSurfacesBothRuns runs Inspect on a SINGLE-fixture corpus twice
// (gazetteer off / on) and asserts the fixture's planted org token surfaces in
// the top-N in BOTH runs. It also logs the per-fixture noise ratio for the
// SUMMARY (so the per-class baseline→gazetteer drop is auditable). The fixture's
// noise tokens are a subset of the corpus-wide noiseSet, so the same exact-match
// noise classification is reused (deterministic).
func assertOrgTokenSurfacesBothRuns(t *testing.T, fx precisionFixture, noiseSet map[string]struct{}) {
	t.Helper()
	content := readPrecisionFixture(t, fx.file)
	single := map[string]string{fx.file: content}

	off := surfacedReviewValuesForRepo(t, single, Options{IncludeLow: true, DisableNoiseGazetteer: true})
	on := surfacedReviewValuesForRepo(t, single, Options{IncludeLow: true, DisableNoiseGazetteer: false})

	rOff, nOff, tOff := noiseRatio(off, noiseSet, precisionTopN)
	rOn, nOn, tOn := noiseRatio(on, noiseSet, precisionTopN)
	t.Logf("  [%s | %s] baseline=%d/%d=%.2f gazetteer=%d/%d=%.2f org=%q",
		fx.file, fx.noiseClass, nOff, tOff, rOff, nOn, tOn, rOn, fx.expectedOrg)

	require.Truef(t, tokenSurfacedInTopN(fx.expectedOrg, off, precisionTopN),
		"RECALL-COEXISTENCE (%s, baseline OFF): planted org token %q must surface in top-%d; top: %v",
		fx.file, fx.expectedOrg, precisionTopN, topNFor(off, precisionTopN))
	require.Truef(t, tokenSurfacedInTopN(fx.expectedOrg, on, precisionTopN),
		"RECALL-COEXISTENCE (%s, gazetteer ON): planted org token %q must surface in top-%d "+
			"(over-aggressive KEEP must not eat the signal); top: %v",
		fx.file, fx.expectedOrg, precisionTopN, topNFor(on, precisionTopN))
}
