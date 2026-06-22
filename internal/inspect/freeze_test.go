package inspect

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zkarahacane/lethe/internal/engine"
	"github.com/zkarahacane/lethe/internal/mapping"
)

// paymentProposal returns a minimal Proposal modelling the "payment" → "river" worked
// example from CONTEXT. Two entities, each with one candidate.
func paymentProposal() *Proposal {
	return &Proposal{
		Version: ProposalVersion,
		Repo:    "test-repo",
		Entities: []Entity{
			{
				ID:         "ent-1",
				RealRoot:   "payment",
				FakeRoot:   "river",
				Confidence: ConfidenceHigh,
				Why:        "high frequency across multiple files",
				Checked:    true,
				Candidates: []Candidate{
					{
						Value:      "payment-service-prod",
						Category:   engine.CategoryNamespace,
						Frequency:  10,
						FileSpread: 5,
						Suggestion: Suggestion{
							Fake:       "river-service-prod",
							Confidence: ConfidenceHigh,
							Why:        "shape-preserving substitution",
						},
					},
				},
			},
			{
				ID:         "ent-2",
				RealRoot:   "payment",
				FakeRoot:   "river",
				Confidence: ConfidenceMedium,
				Why:        "seen in config files",
				Checked:    true,
				Candidates: []Candidate{
					{
						Value:      "payment-db-01",
						Category:   engine.CategoryHostname,
						Frequency:  3,
						FileSpread: 2,
						Suggestion: Suggestion{
							Fake:       "river-db-01",
							Confidence: ConfidenceMedium,
							Why:        "shape-preserving substitution",
						},
					},
				},
			},
		},
	}
}

// openTestBoltStore opens a fresh bolt store in a temp dir and registers cleanup.
func openTestBoltStore(t *testing.T) *mapping.BoltStore {
	t.Helper()
	store, err := mapping.Open(filepath.Join(t.TempDir(), "x.db"))
	require.NoError(t, err, "mapping.Open failed")
	t.Cleanup(func() { _ = store.Close() })
	return store
}

// ----- TestFreeze: core behaviour (write + idempotency + conflict + unchecked-skip) -----

// TestFreeze_WritesChecked asserts that Freeze writes exactly the checked candidates
// to the store and that store.List() returns exactly those entries.
func TestFreeze_WritesChecked(t *testing.T) {
	store := openTestBoltStore(t)
	p := paymentProposal()

	err := Freeze(store, p, FreezeOptions{})
	require.NoError(t, err, "Freeze must succeed on a fresh store")

	entries, err := store.List()
	require.NoError(t, err)
	// Two candidates from two checked entities.
	assert.Len(t, entries, 2, "exactly 2 entries must be in the store after freeze")

	// Verify the mapping values are correct.
	fake, found, err := store.Get("payment-service-prod")
	require.NoError(t, err)
	assert.True(t, found)
	assert.Equal(t, "river-service-prod", fake)

	fake2, found2, err := store.Get("payment-db-01")
	require.NoError(t, err)
	assert.True(t, found2)
	assert.Equal(t, "river-db-01", fake2)
}

// TestFreeze_Idempotent asserts that calling Freeze twice with the same proposal
// produces the same table with no error (Get-before-Put no-op on second pass).
func TestFreeze_Idempotent(t *testing.T) {
	store := openTestBoltStore(t)
	p := paymentProposal()

	require.NoError(t, Freeze(store, p, FreezeOptions{}), "first Freeze must succeed")
	require.NoError(t, Freeze(store, p, FreezeOptions{}), "second Freeze must be a no-op (idempotent)")

	entries, err := store.List()
	require.NoError(t, err)
	assert.Len(t, entries, 2, "idempotent re-apply must not duplicate entries")
}

// TestFreeze_Conflict asserts that if a value is already mapped to a DIFFERENT fake,
// Freeze returns an error containing "freeze conflict".
func TestFreeze_Conflict(t *testing.T) {
	store := openTestBoltStore(t)

	// Pre-seed the store with a DIFFERENT mapping for "payment-service-prod".
	require.NoError(t, store.Put("payment-service-prod", "other-service-prod", engine.CategoryNamespace))

	p := paymentProposal()
	err := Freeze(store, p, FreezeOptions{})
	require.Error(t, err, "Freeze must return an error on conflict")
	assert.Contains(t, err.Error(), "freeze conflict",
		"error message must contain 'freeze conflict'")
}

// TestFreeze_SkipsUnchecked asserts that entities with Checked=false are skipped
// when IncludeLow is false (the default).
func TestFreeze_SkipsUnchecked(t *testing.T) {
	store := openTestBoltStore(t)

	// Build a proposal where one entity is checked and one is not.
	p := &Proposal{
		Version: ProposalVersion,
		Repo:    "test-repo",
		Entities: []Entity{
			{
				ID:         "ent-checked",
				RealRoot:   "payment",
				FakeRoot:   "river",
				Confidence: ConfidenceHigh,
				Checked:    true,
				Candidates: []Candidate{
					{
						Value:    "payment-service-prod",
						Category: engine.CategoryNamespace,
						Suggestion: Suggestion{
							Fake:       "river-service-prod",
							Confidence: ConfidenceHigh,
						},
					},
				},
			},
			{
				ID:         "ent-unchecked",
				RealRoot:   "analytics",
				FakeRoot:   "cascade",
				Confidence: ConfidenceLow,
				Checked:    false, // explicitly unchecked
				Candidates: []Candidate{
					{
						Value:    "analytics-svc",
						Category: engine.CategoryNamespace,
						Suggestion: Suggestion{
							Fake:       "cascade-svc",
							Confidence: ConfidenceLow,
						},
					},
				},
			},
		},
	}

	require.NoError(t, Freeze(store, p, FreezeOptions{}))

	entries, err := store.List()
	require.NoError(t, err)
	assert.Len(t, entries, 1, "only the checked entity must be frozen")

	_, found, err := store.Get("analytics-svc")
	require.NoError(t, err)
	assert.False(t, found, "unchecked candidate must not be in store")
}

// TestFreeze_IncludeLow asserts that when IncludeLow=true, unchecked entities
// are also frozen.
func TestFreeze_IncludeLow(t *testing.T) {
	store := openTestBoltStore(t)

	p := &Proposal{
		Version: ProposalVersion,
		Repo:    "test-repo",
		Entities: []Entity{
			{
				ID:         "ent-unchecked",
				RealRoot:   "analytics",
				FakeRoot:   "cascade",
				Confidence: ConfidenceLow,
				Checked:    false,
				Candidates: []Candidate{
					{
						Value:    "analytics-svc",
						Category: engine.CategoryNamespace,
						Suggestion: Suggestion{
							Fake:       "cascade-svc",
							Confidence: ConfidenceLow,
						},
					},
				},
			},
		},
	}

	require.NoError(t, Freeze(store, p, FreezeOptions{IncludeLow: true}))

	_, found, err := store.Get("analytics-svc")
	require.NoError(t, err)
	assert.True(t, found, "IncludeLow=true must freeze unchecked entities")
}

// TestFreeze_VersionMismatch asserts that a proposal with a wrong version is rejected
// before any store mutation.
func TestFreeze_VersionMismatch(t *testing.T) {
	store := openTestBoltStore(t)

	p := &Proposal{
		Version:  "inspect.v0-old",
		Repo:     "test-repo",
		Entities: []Entity{},
	}

	err := Freeze(store, p, FreezeOptions{})
	require.Error(t, err, "Freeze must reject an unsupported proposal version")
	assert.Contains(t, err.Error(), "unsupported proposal version",
		"error must mention unsupported proposal version")
}

// ----- TestFreeze_RoundTrip_Bolt: deanonymize(anonymize(X)) == X after freeze -----

// TestFreeze_RoundTrip_Bolt builds an engine over a fresh bolt store, freezes the
// payment proposal, then asserts that for each frozen value V:
//   - Anonymize(V) yields the frozen fake.
//   - Deanonymize(frozen_fake) == V (byte-identical round-trip).
func TestFreeze_RoundTrip_Bolt(t *testing.T) {
	store := openTestBoltStore(t)
	eng, err := engine.New([]byte("test-secret-roundtrip"), store)
	require.NoError(t, err)

	p := paymentProposal()
	require.NoError(t, Freeze(store, p, FreezeOptions{}))

	// For each candidate in the proposal, assert round-trip.
	for _, ent := range p.Entities {
		for _, cand := range ent.Candidates {
			ent, cand := ent, cand // capture for subtest
			t.Run(cand.Value, func(t *testing.T) {
				// After freeze, the store already has the mapping.
				// Deanonymize uses store.List() to find fakes, so we verify
				// the round-trip: content containing the fake deanonymizes to original.
				_ = ent

				// Verify Get returns the frozen fake.
				storedFake, found, err := store.Get(cand.Value)
				require.NoError(t, err)
				require.True(t, found, "frozen value %q must be in store", cand.Value)
				assert.Equal(t, cand.Suggestion.Fake, storedFake,
					"store must hold the frozen fake for %q", cand.Value)

				// Deanonymize a blob containing the fake to verify round-trip.
				deanonBytes, err := eng.Deanonymize([]byte(cand.Suggestion.Fake))
				require.NoError(t, err)
				assert.Equal(t, cand.Value, string(deanonBytes),
					"deanonymize(%q) must == %q (byte-identical round-trip)", cand.Suggestion.Fake, cand.Value)
			})
		}
	}
}

// TestFreeze_RoundTrip_Bolt_FullContent tests the round-trip on a blob of text
// containing the frozen values (simulating a clone → deanonymize flow).
func TestFreeze_RoundTrip_Bolt_FullContent(t *testing.T) {
	store := openTestBoltStore(t)
	eng, err := engine.New([]byte("test-secret-content"), store)
	require.NoError(t, err)

	p := paymentProposal()
	require.NoError(t, Freeze(store, p, FreezeOptions{}))

	// Simulate anonymized content: a blob that already contains the fake values
	// (as if it arrived from a clone through the gateway with these fakes).
	anonContent := "service: river-service-prod\ndb: river-db-01\n"

	// Deanonymize: should restore the originals.
	deanonBytes, err := eng.Deanonymize([]byte(anonContent))
	require.NoError(t, err)
	expected := "service: payment-service-prod\ndb: payment-db-01\n"
	assert.Equal(t, expected, string(deanonBytes),
		"deanonymize(anon_content) must restore original values (byte-identical)")
}

// ----- TestFreeze_RoundTrip_Postgres: same round-trip against testcontainers Postgres -----

// TestFreeze_RoundTrip_Postgres mirrors TestFreeze_RoundTrip_Bolt using a
// PostgresStore via the existing testcontainers harness. Skips when Docker is
// unavailable, matching the existing 02.1 harness skip behavior.
func TestFreeze_RoundTrip_Postgres(t *testing.T) {
	dsn := os.Getenv("LETHE_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("LETHE_TEST_POSTGRES_DSN not set — skipping Postgres round-trip test")
	}

	store, err := mapping.NewPostgresStore(context.Background())
	require.NoError(t, err, "NewPostgresStore failed")
	t.Cleanup(func() { _ = store.Close() })

	// Truncate any residual rows from prior tests.
	truncatePostgresMappings(t, dsn)

	eng, err := engine.New([]byte("test-secret-postgres-rt"), store)
	require.NoError(t, err)

	p := paymentProposal()
	require.NoError(t, Freeze(store, p, FreezeOptions{}))

	for _, ent := range p.Entities {
		for _, cand := range ent.Candidates {
			_, cand := ent, cand // capture for subtest
			t.Run(cand.Value, func(t *testing.T) {
				// Verify Get returns the frozen fake.
				storedFake, found, err := store.Get(cand.Value)
				require.NoError(t, err)
				require.True(t, found, "frozen value %q must be in postgres store", cand.Value)
				assert.Equal(t, cand.Suggestion.Fake, storedFake)

				// Round-trip: deanonymize the fake to recover the original.
				deanonBytes, err := eng.Deanonymize([]byte(cand.Suggestion.Fake))
				require.NoError(t, err)
				assert.Equal(t, cand.Value, string(deanonBytes),
					"deanonymize(%q) must == %q (postgres round-trip)", cand.Suggestion.Fake, cand.Value)
			})
		}
	}
}

// truncatePostgresMappings wipes the mappings table using a fresh pgxpool connection.
// This mirrors the truncateMappings helper in internal/mapping/postgres_test.go but
// lives here as a free function to avoid cross-package test dependency.
func truncatePostgresMappings(t *testing.T, dsn string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*1e9) // 5s
	_ = cancel
	pool, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err, "truncatePostgresMappings: open pool")
	defer pool.Close()
	_, err = pool.Exec(ctx, "TRUNCATE mappings")
	require.NoError(t, err, "truncatePostgresMappings: TRUNCATE")
}

// ----- NoRawValue guard -----

// TestFreeze_ErrorsDoNotLeakRawValue asserts the freeze conflict error does not
// contain the raw infrastructure value (Security V7 / opaqueRef discipline).
func TestFreeze_ErrorsDoNotLeakRawValue(t *testing.T) {
	store := openTestBoltStore(t)

	// Pre-seed a different fake.
	require.NoError(t, store.Put("payment-service-prod", "totally-different-fake", engine.CategoryNamespace))

	p := paymentProposal()
	err := Freeze(store, p, FreezeOptions{})
	require.Error(t, err)

	// The error must NOT contain the raw value "payment-service-prod".
	assert.NotContains(t, strings.ToLower(err.Error()), "payment-service-prod",
		"freeze conflict error must not contain the raw infrastructure value")
}

// ----- Task 1 (Plan 02): utf8 guard (D-07 / WR-02) + bare-root over-match gate (D-06) -----

// TestFreeze_RejectsNonUTF8Value asserts that Freeze rejects a candidate whose
// Value is not valid UTF-8, returning an opaque-ref error that does NOT contain
// the raw (malformed) bytes (D-07 / Phase-26 review WR-02).
func TestFreeze_RejectsNonUTF8Value(t *testing.T) {
	store := openTestBoltStore(t)

	// 0xff is never a valid UTF-8 lead byte.
	badValue := "org\xffcorp"
	p := &Proposal{
		Version: ProposalVersion,
		Repo:    "test-repo",
		Entities: []Entity{
			{
				ID:         "ent-bad-value",
				RealRoot:   "orgcorp",
				FakeRoot:   "skyhaven",
				Confidence: ConfidenceHigh,
				Checked:    true,
				Candidates: []Candidate{
					{
						Value:    badValue,
						Category: engine.CategoryNamespace,
						Suggestion: Suggestion{
							Fake:       "skyhaven",
							Confidence: ConfidenceHigh,
						},
					},
				},
			},
		},
	}

	err := Freeze(store, p, FreezeOptions{})
	require.Error(t, err, "Freeze must reject a non-UTF-8 Value")
	assert.Contains(t, err.Error(), "UTF-8", "error must describe the UTF-8 rejection")
	assert.NotContains(t, err.Error(), badValue,
		"error must not contain the raw malformed value (opaque-ref discipline)")

	// Nothing must have been written.
	entries, listErr := store.List()
	require.NoError(t, listErr)
	assert.Empty(t, entries, "no row must be written when the value is rejected")
}

// TestFreeze_RejectsNonUTF8Fake asserts that Freeze rejects a candidate whose
// Suggestion.Fake is not valid UTF-8 (D-07). The error stays opaque.
func TestFreeze_RejectsNonUTF8Fake(t *testing.T) {
	store := openTestBoltStore(t)

	badFake := "sky\xffhaven"
	p := &Proposal{
		Version: ProposalVersion,
		Repo:    "test-repo",
		Entities: []Entity{
			{
				ID:         "ent-bad-fake",
				RealRoot:   "orgcorp",
				FakeRoot:   "skyhaven",
				Confidence: ConfidenceHigh,
				Checked:    true,
				Candidates: []Candidate{
					{
						Value:    "orgcorp",
						Category: engine.CategoryNamespace,
						Suggestion: Suggestion{
							Fake:       badFake,
							Confidence: ConfidenceHigh,
						},
					},
				},
			},
		},
	}

	err := Freeze(store, p, FreezeOptions{})
	require.Error(t, err, "Freeze must reject a non-UTF-8 Fake")
	assert.Contains(t, err.Error(), "UTF-8", "error must describe the UTF-8 rejection")
	assert.NotContains(t, err.Error(), badFake,
		"error must not contain the raw malformed fake (opaque-ref discipline)")

	entries, listErr := store.List()
	require.NoError(t, listErr)
	assert.Empty(t, entries, "no row must be written when the fake is rejected")
}

// TestFreeze_ValidUTF8Passes asserts the utf8 guard does NOT regress normal
// multi-byte UTF-8 values (a guard that rejected valid UTF-8 would be a leak of
// availability). A valid value/fake must still freeze.
func TestFreeze_ValidUTF8Passes(t *testing.T) {
	store := openTestBoltStore(t)
	require.NoError(t, Freeze(store, paymentProposal(), FreezeOptions{}),
		"valid UTF-8 proposal must freeze without the utf8 guard tripping")
}

// TestEligibleBareRoot_ShortRootDeferred pins the D-06 over-match gate's
// conservative length floor: a 2-3 char root is NOT eligible for a bare-root row
// (the accepted-deferred D-08 residual), while a sufficiently long org-classified
// root IS eligible.
func TestEligibleBareRoot_ShortRootDeferred(t *testing.T) {
	// 2-3 char roots: deferred (D-08), never emitted as a bare row.
	assert.False(t, eligibleBareRoot("zo"), "2-char root must be ineligible (D-08)")
	assert.False(t, eligibleBareRoot("zor"), "3-char root must be ineligible (D-08)")

	// A sufficiently long, org-classified root is eligible.
	assert.True(t, eligibleBareRoot("orgcorp"), "a long org-classified root must be eligible")
	assert.True(t, eligibleBareRoot("zorg"), "a 4-char org-classified root must be eligible (floor=4)")
}

// TestEligibleBareRoot_NonOrgNeverEligible asserts that a convention / ecosystem /
// known-namespace / public-SLD root is NEVER eligible for the bare-root gate,
// even if it is long (it carries no org fingerprint, so a bare row would corrupt
// unrelated code with no leak-prevention benefit).
func TestEligibleBareRoot_NonOrgNeverEligible(t *testing.T) {
	// Convention word (in defaultConventionVocab): long but not org.
	assert.False(t, eligibleBareRoot("production"),
		"a long convention word must be ineligible (org-classification fails)")
	// Ecosystem / known-namespace token.
	assert.False(t, eligibleBareRoot("argocd"),
		"a known ecosystem/namespace token must be ineligible")
	// Numeric-only (degenerate): never eligible.
	assert.False(t, eligibleBareRoot("12345"), "a numeric root must be ineligible")
	// Empty: never eligible.
	assert.False(t, eligibleBareRoot(""), "an empty root must be ineligible")
}

// TestEligibleBareRoot_Deterministic asserts the gate is a pure function of its
// input: the same root yields the same decision on repeated calls.
func TestEligibleBareRoot_Deterministic(t *testing.T) {
	for _, root := range []string{"orgcorp", "zo", "production", "argocd", "zorg"} {
		first := eligibleBareRoot(root)
		for i := 0; i < 5; i++ {
			assert.Equal(t, first, eligibleBareRoot(root),
				"eligibleBareRoot(%q) must be deterministic", root)
		}
	}
}

// ----- Task 2 (Plan 02): freeze emits the decomposed table — root + compound (D-01) -----

// compoundOrgProposal models an approved compound org candidate as Plan 01's
// namer would produce it: a dotted compound (Orgcorp.Billing) whose every org
// segment is decomposed in SubMappings. The org root is "orgcorp". Both org
// segments are long enough to pass the D-06 gate.
func compoundOrgProposal() *Proposal {
	return &Proposal{
		Version: ProposalVersion,
		Repo:    "test-repo",
		Entities: []Entity{
			{
				ID:         "ent-compound",
				RealRoot:   "orgcorp",
				FakeRoot:   "skyhaven",
				Confidence: ConfidenceHigh,
				Why:        "compound org identifier",
				Checked:    true,
				Candidates: []Candidate{
					{
						Value:      "Orgcorp.Billing",
						Category:   engine.CategoryNamespace,
						Frequency:  9,
						FileSpread: 4,
						Suggestion: Suggestion{
							Fake:       "skyhaven.ledger",
							Confidence: ConfidenceHigh,
							Why:        "shape-preserving multi-segment substitution",
							SubMappings: []SubMapping{
								{Original: "Orgcorp", Fake: "skyhaven"},
								{Original: "Billing", Fake: "ledger"},
							},
						},
					},
				},
			},
		},
	}
}

// TestFreeze_EmitsDecomposedRows asserts that freezing an approved compound org
// candidate emits MORE THAN ONE store.Put: the compound row PLUS one bare row per
// gated org segment (SUBST-02 / D-01). store.List() after freeze must contain the
// compound original AND the bare org-root original.
func TestFreeze_EmitsDecomposedRows(t *testing.T) {
	store := openTestBoltStore(t)
	require.NoError(t, Freeze(store, compoundOrgProposal(), FreezeOptions{}))

	entries, err := store.List()
	require.NoError(t, err)
	require.Greater(t, len(entries), 1,
		"a compound org candidate must emit >1 row (compound + bare segment rows)")

	// The compound row.
	fake, found, err := store.Get("Orgcorp.Billing")
	require.NoError(t, err)
	assert.True(t, found, "compound row must be present")
	assert.Equal(t, "skyhaven.ledger", fake)

	// The bare org-root row (lowercased canonical form) — this is what makes the
	// sweep substitute the root everywhere, incl. inside concatenated forms.
	rootFake, rootFound, err := store.Get("orgcorp")
	require.NoError(t, err)
	assert.True(t, rootFound, "bare org-root row (orgcorp) must be present")
	assert.Equal(t, "skyhaven", rootFake)
}

// TestFreeze_BareRowGatedByEligibility asserts the bare-root row is emitted ONLY
// when eligibleBareRoot(segment) is true: a short (2-3 char, deferred D-08) org
// segment yields the compound row only, no bare segment row.
func TestFreeze_BareRowGatedByEligibility(t *testing.T) {
	store := openTestBoltStore(t)

	// Compound with a SHORT org root "zo" (2 chars, ineligible per D-08) and a
	// short tail "go". Neither segment is eligible for a bare row.
	p := &Proposal{
		Version: ProposalVersion,
		Repo:    "test-repo",
		Entities: []Entity{
			{
				ID:         "ent-short",
				RealRoot:   "zo",
				FakeRoot:   "qx",
				Confidence: ConfidenceHigh,
				Checked:    true,
				Candidates: []Candidate{
					{
						Value:    "Zo.Go",
						Category: engine.CategoryNamespace,
						Suggestion: Suggestion{
							Fake:       "qx.yz",
							Confidence: ConfidenceHigh,
							SubMappings: []SubMapping{
								{Original: "Zo", Fake: "qx"},
								{Original: "Go", Fake: "yz"},
							},
						},
					},
				},
			},
		},
	}
	require.NoError(t, Freeze(store, p, FreezeOptions{}))

	entries, err := store.List()
	require.NoError(t, err)
	assert.Len(t, entries, 1, "a short/ineligible compound emits the compound row only (D-08)")

	_, found, err := store.Get("zo")
	require.NoError(t, err)
	assert.False(t, found, "a 2-char root must NOT get a bare row (deferred D-08)")
}

// TestFreeze_DecomposedIdempotent asserts each emitted row passes the existing
// Get-before-Put idempotency: re-freezing the same compound proposal is a no-op
// (no duplicate rows, no error).
func TestFreeze_DecomposedIdempotent(t *testing.T) {
	store := openTestBoltStore(t)
	require.NoError(t, Freeze(store, compoundOrgProposal(), FreezeOptions{}), "first freeze")

	first, err := store.List()
	require.NoError(t, err)

	require.NoError(t, Freeze(store, compoundOrgProposal(), FreezeOptions{}), "second freeze must be a no-op")
	second, err := store.List()
	require.NoError(t, err)
	assert.Len(t, second, len(first), "idempotent re-freeze must not duplicate any row")
}

// TestFreeze_BareRootReverseCollisionOpaque asserts a bare-root row reverse
// collision (the root's fake already claimed by a different original) is reported
// with an opaque ref — never the raw value.
func TestFreeze_BareRootReverseCollisionOpaque(t *testing.T) {
	store := openTestBoltStore(t)

	// Pre-claim the bare-root fake "skyhaven" for a DIFFERENT original.
	require.NoError(t, store.Put("different-real", "skyhaven", engine.CategoryNamespace))

	err := Freeze(store, compoundOrgProposal(), FreezeOptions{})
	require.Error(t, err, "a bare-root reverse collision must error")
	assert.Contains(t, err.Error(), "collision", "must describe the collision")
	assert.NotContains(t, err.Error(), "different-real",
		"reverse collision error must not leak the existing owner's raw value")
	assert.NotContains(t, err.Error(), "orgcorp",
		"reverse collision error must not leak the candidate's raw root")
}

// TestFreeze_SweepCleansAllCompoundForms is the SC2 proof under the
// quick-260612-hyz FIX-4 contract: bare rows are emitted ONLY for the entity's
// org ROOT (RealRoot), never for tail segments. After freezing the compound
// proposal, an engine.Anonymize over the frozen store:
//
//   - substitutes the exact detected compound (Orgcorp.Billing → skyhaven.ledger,
//     the compound row, longest-match-first);
//   - substitutes the org ROOT everywhere, including inside concatenated/URL
//     forms (orgcorp_billing → skyhaven_billing, orgcorp.internal →
//     skyhaven.internal — the bare ROOT row);
//   - DELIBERATELY leaves the generic tail ("billing") in clear inside
//     non-detected concatenations — the OLD tail-bare-row contract is retired
//     because a repo-wide tail sweep corrupts unrelated identifiers
//     (the ManagedIdentityCredential hazard, T-Q12-04).
func TestFreeze_SweepCleansAllCompoundForms(t *testing.T) {
	store := openTestBoltStore(t)
	eng, err := engine.New([]byte("test-secret-sc2"), store)
	require.NoError(t, err)

	require.NoError(t, Freeze(store, compoundOrgProposal(), FreezeOptions{}))

	// (1) the exact dotted compound, (2) the bare lowercase root, (3) a lowercase
	// concatenated form, (4) a lowercase URL/path form.
	input := "ns: Orgcorp.Billing\nteam: orgcorp\nslug: orgcorp_billing\nurl: https://orgcorp.internal/billing\n"
	anon, err := eng.Anonymize([]byte(input))
	require.NoError(t, err)
	out := string(anon)

	// The detected compound and EVERY occurrence of the org root are substituted.
	assert.NotContains(t, out, "Orgcorp.Billing", "the dotted compound must be substituted")
	assert.NotContains(t, out, "orgcorp", "no lowercase org root may survive (incl. inside concat/URL forms)")

	// The org root inside the concatenated form is substituted (root row), while
	// the generic tail survives — the new, deliberate FIX-4 contract.
	assert.Contains(t, out, "skyhaven_billing",
		"the org root must be substituted inside the concatenated form (tail survives)")
	assert.Contains(t, out, "/billing",
		"a generic tail in a non-detected form deliberately survives (no repo-wide tail sweep)")

	// No bare tail row may exist in the table.
	for _, tail := range []string{"billing", "Billing"} {
		_, found, gerr := store.Get(tail)
		require.NoError(t, gerr)
		assert.Falsef(t, found, "no bare tail row %q may be written (FIX 4)", tail)
	}

	// Round-trip must still hold (bijection preserved — sweep unchanged).
	restored, err := eng.Deanonymize(anon)
	require.NoError(t, err)
	assert.Equal(t, input, string(restored), "deanonymize(anonymize(X)) must equal X")
}

// TestFreeze_TailIntegrity_ManagedIdentityCredential (quick-260612-hyz FIX 4 /
// T-Q12-04) is the table-corruption hazard proof: freezing a compound whose
// TAIL is a generic word (Orgcorp.Identity — the Azure.Identity shape with a
// synthetic org root) must NOT write a bare "identity"/"Identity" row, so an
// unrelated identifier embedding that word (ManagedIdentityCredential) stays
// byte-intact at clone time.
func TestFreeze_TailIntegrity_ManagedIdentityCredential(t *testing.T) {
	store := openTestBoltStore(t)
	eng, err := engine.New([]byte("test-secret-tail-integrity"), store)
	require.NoError(t, err)

	p := &Proposal{
		Version: ProposalVersion,
		Repo:    "test-repo",
		Entities: []Entity{
			{
				ID:         "ent-tail",
				RealRoot:   "orgcorp",
				FakeRoot:   "skyhaven",
				Confidence: ConfidenceHigh,
				Checked:    true,
				Candidates: []Candidate{
					{
						Value:    "Orgcorp.Identity",
						Category: engine.CategoryNamespace,
						Suggestion: Suggestion{
							Fake:       "skyhaven.dollar",
							Confidence: ConfidenceHigh,
							SubMappings: []SubMapping{
								{Original: "Orgcorp", Fake: "skyhaven"},
								{Original: "Identity", Fake: "dollar"},
							},
						},
					},
				},
			},
		},
	}
	require.NoError(t, Freeze(store, p, FreezeOptions{}))

	// No bare tail row in any casing.
	for _, tail := range []string{"identity", "Identity"} {
		_, found, gerr := store.Get(tail)
		require.NoError(t, gerr)
		assert.Falsef(t, found, "no bare tail row %q may be written (FIX 4)", tail)
	}

	input := "cred := ManagedIdentityCredential{}\nns: Orgcorp.Identity\n"
	anon, err := eng.Anonymize([]byte(input))
	require.NoError(t, err)
	out := string(anon)

	// The unrelated identifier survives byte-intact; the detected compound is
	// still substituted by its compound row.
	assert.Contains(t, out, "ManagedIdentityCredential",
		"an unrelated identifier embedding the generic tail must stay byte-intact")
	assert.NotContains(t, out, "Orgcorp.Identity", "the detected compound must be substituted")

	restored, err := eng.Deanonymize(anon)
	require.NoError(t, err)
	assert.Equal(t, input, string(restored), "round-trip must hold")
}

// TestFreeze_RESTPathEmitsNoBareRows (quick-260612-hyz FIX 4, neutrality pin):
// a proposal round-tripped through JSON loses RealRoot AND SubMapping.Original
// (both json:"-" leak guards), so the REST freeze path emits ZERO bare rows —
// exactly today's behavior; FIX 4 changes nothing on the wire.
func TestFreeze_RESTPathEmitsNoBareRows(t *testing.T) {
	store := openTestBoltStore(t)

	raw, err := json.Marshal(compoundOrgProposal())
	require.NoError(t, err)
	var decoded Proposal
	require.NoError(t, json.Unmarshal(raw, &decoded))
	require.Empty(t, decoded.Entities[0].RealRoot, "RealRoot must be stripped by json:\"-\"")

	require.NoError(t, Freeze(store, &decoded, FreezeOptions{}))

	entries, err := store.List()
	require.NoError(t, err)
	assert.Len(t, entries, 1, "the REST-shaped proposal emits the compound row only (no bare rows)")
	_, found, err := store.Get("orgcorp")
	require.NoError(t, err)
	assert.False(t, found, "no bare row may be derived without the server-side RealRoot")
}

// TestFreeze_ConventionOnlyNoBareRow asserts a convention-only / non-org candidate
// emits NO bare-root row (only the compound row, if any segment were org — here
// none is). test.cluster.local has no org segment.
func TestFreeze_ConventionOnlyNoBareRow(t *testing.T) {
	store := openTestBoltStore(t)

	p := &Proposal{
		Version: ProposalVersion,
		Repo:    "test-repo",
		Entities: []Entity{
			{
				ID:         "ent-conv",
				RealRoot:   "test",
				FakeRoot:   "demo",
				Confidence: ConfidenceLow,
				Checked:    true,
				Candidates: []Candidate{
					{
						Value:    "test.cluster.local",
						Category: engine.CategoryFQDN,
						Suggestion: Suggestion{
							Fake:        "demo.cluster.local",
							Confidence:  ConfidenceLow,
							SubMappings: nil, // no org segment was substituted
						},
					},
				},
			},
		},
	}
	require.NoError(t, Freeze(store, p, FreezeOptions{}))

	entries, err := store.List()
	require.NoError(t, err)
	assert.Len(t, entries, 1, "a convention-only candidate emits only the compound row, no bare row")

	for _, conv := range []string{"test", "cluster", "local"} {
		_, found, err := store.Get(conv)
		require.NoError(t, err)
		assert.False(t, found, "convention/structural segment %q must NOT get a bare row", conv)
	}
}

// TestFreeze_ReverseCollisionDoesNotLeakRealValue verifies that a bijection
// reverse-collision (two distinct real values mapped to the same fake word by
// the namer's vocabulary) does NOT expose the competing real value in the
// returned error (Security V7 / T-06.2-21).
//
// The scenario: "payment-service-prod" is already in the store mapped to "river-service-prod".
// A second proposal tries to freeze "billing-service-prod" → "river-service-prod"
// (fake "river" collides because the namer produced the same word for two distinct roots).
// The error must contain only opaque refs, never "payment-service-prod" (the existing owner).
func TestFreeze_ReverseCollisionDoesNotLeakRealValue(t *testing.T) {
	store := openTestBoltStore(t)

	// Seed the forward mapping: payment-service-prod → river-service-prod.
	require.NoError(t, store.Put("payment-service-prod", "river-service-prod", engine.CategoryNamespace))

	// Build a proposal that tries to freeze a DIFFERENT real value to the same fake.
	// This simulates a namer vocabulary collision (two roots map to the same fake word).
	colliding := &Proposal{
		Version: ProposalVersion,
		Repo:    "test-repo",
		Entities: []Entity{
			{
				ID:         "ent-collide",
				RealRoot:   "billing",
				FakeRoot:   "river", // same fake root as the already-frozen "payment" entity
				Confidence: ConfidenceHigh,
				Checked:    true,
				Candidates: []Candidate{
					{
						Value:    "billing-service-prod",
						Category: engine.CategoryNamespace,
						Suggestion: Suggestion{
							Fake:       "river-service-prod", // same fake as the already-frozen candidate
							Confidence: ConfidenceHigh,
						},
					},
				},
			},
		},
	}

	err := Freeze(store, colliding, FreezeOptions{})
	require.Error(t, err, "Freeze must return an error on reverse collision")

	// The error must NOT contain either raw value.
	assert.NotContains(t, err.Error(), "payment-service-prod",
		"reverse collision error must not contain the existing owner's raw real value")
	assert.NotContains(t, err.Error(), "billing-service-prod",
		"reverse collision error must not contain the new candidate's raw real value")
	// It should contain the opaque collision marker.
	assert.Contains(t, err.Error(), "collision",
		"reverse collision error must describe the collision")
}

// ----- Task 1 (Plan 04): per-detected-casing case-matched bare rows (SC2 gap-closure) -----

// multiCasingOrgProposal models an approved org candidate whose SubMappings carry
// the SAME org root in MULTIPLE detected casings — lowercase (orgcorp), Title
// (Orgcorp) and UPPER (ORGCORP) — exactly the multi-casing reality of a real repo
// (a dotted namespace + a Title-snake constant + an UPPER env-var). Each detected
// casing must yield a DISTINCT, case-matched bare row so the case-sensitive engine
// sweep substitutes every casing at clone time (SUBST-02 / WR-01 fix #2).
//
// Bijection-safe: orgcorp→skyhaven, Orgcorp→Skyhaven, ORGCORP→SKYHAVEN are three
// distinct originals → three distinct fakes (no two casings share a fake).
func multiCasingOrgProposal() *Proposal {
	return &Proposal{
		Version: ProposalVersion,
		Repo:    "test-repo",
		Entities: []Entity{
			{
				ID:         "ent-multicasing",
				RealRoot:   "orgcorp",
				FakeRoot:   "skyhaven",
				Confidence: ConfidenceHigh,
				Why:        "org root detected in multiple casings",
				Checked:    true,
				Candidates: []Candidate{
					{
						Value:      "Orgcorp.Billing",
						Category:   engine.CategoryNamespace,
						Frequency:  9,
						FileSpread: 4,
						Suggestion: Suggestion{
							Fake:       "skyhaven.ledger",
							Confidence: ConfidenceHigh,
							Why:        "shape-preserving multi-segment substitution",
							SubMappings: []SubMapping{
								// Same org root AND tail detected in three casings each
								// (the multi-casing reality: a dotted namespace + a
								// Title-snake constant + an UPPER env-var). bareRows emits
								// the lowercase-canonical row + a case-matched row per
								// detected UPPER/Title casing for BOTH segments, so every
								// casing of the COMPOUND forms (dotted/snake/hyphen) is
								// cleaned, not just the bare root.
								{Original: "orgcorp", Fake: "skyhaven"},
								{Original: "Orgcorp", Fake: "skyhaven"},
								{Original: "ORGCORP", Fake: "skyhaven"},
								{Original: "billing", Fake: "ledger"},
								{Original: "Billing", Fake: "ledger"},
								{Original: "BILLING", Fake: "ledger"},
							},
						},
					},
				},
			},
		},
	}
}

// TestApplyCasing is the direct unit test of the pure casing-transform helper:
// it re-cases the lowercase canonical fake WORD to match the detected original's
// casing CLASS. UPPER→ToUpper, Title→leading-cap, all-lower→unchanged(ok=false),
// mixed/other→ok=false (no fabricated row — the D-08 residual fall-back).
func TestApplyCasing(t *testing.T) {
	cases := []struct {
		name      string
		fakeLower string
		detected  string
		wantFake  string
		wantOK    bool
	}{
		{"all-upper", "skyhaven", "ORGCORP", "SKYHAVEN", true},
		{"title", "skyhaven", "Orgcorp", "Skyhaven", true},
		{"all-lower-no-extra-row", "skyhaven", "orgcorp", "", false},
		{"mixed-camel-no-extra-row", "skyhaven", "OrgCorp", "", false},
		{"mixed-internal-cap-no-row", "skyhaven", "orgCorp", "", false},
		{"empty-detected-no-row", "skyhaven", "", "", false},
		{"single-upper-letter-is-upper", "x", "A", "X", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := applyCasing(tc.fakeLower, tc.detected)
			assert.Equal(t, tc.wantOK, ok, "ok mismatch for detected=%q", tc.detected)
			if tc.wantOK {
				assert.Equal(t, tc.wantFake, got, "case-matched fake mismatch for detected=%q", tc.detected)
			}
		})
	}
}

// TestApplyCasing_Deterministic asserts the helper is pure: repeated calls yield
// identical results.
func TestApplyCasing_Deterministic(t *testing.T) {
	for _, detected := range []string{"ORGCORP", "Orgcorp", "orgcorp", "OrgCorp"} {
		f0, ok0 := applyCasing("skyhaven", detected)
		for i := 0; i < 5; i++ {
			f, ok := applyCasing("skyhaven", detected)
			assert.Equal(t, ok0, ok, "applyCasing ok must be deterministic for %q", detected)
			assert.Equal(t, f0, f, "applyCasing fake must be deterministic for %q", detected)
		}
	}
}

// TestFreeze_EmitsCaseMatchedBareRows is the core SC2 gap-closure proof at the
// freeze layer: freezing a proposal whose SubMappings carry the org root in
// UPPER and Title casing (in addition to lowercase) emits THREE distinct,
// bijection-safe bare rows — orgcorp→skyhaven, Orgcorp→Skyhaven, ORGCORP→SKYHAVEN
// — so the case-sensitive engine sweep cleans every detected casing.
func TestFreeze_EmitsCaseMatchedBareRows(t *testing.T) {
	store := openTestBoltStore(t)
	require.NoError(t, Freeze(store, multiCasingOrgProposal(), FreezeOptions{}))

	// Three distinct, case-matched bare rows for the org root.
	for original, wantFake := range map[string]string{
		"orgcorp": "skyhaven",
		"Orgcorp": "Skyhaven",
		"ORGCORP": "SKYHAVEN",
	} {
		fake, found, err := store.Get(original)
		require.NoError(t, err)
		assert.True(t, found, "case-matched bare row for %q must be present", original)
		assert.Equal(t, wantFake, fake, "case-matched fake for %q", original)
	}

	// Bijection: each distinct fake maps back to its own original (no two casings
	// share a fake — the reverse-collision guard never fired).
	for fake, wantOriginal := range map[string]string{
		"skyhaven": "orgcorp",
		"Skyhaven": "Orgcorp",
		"SKYHAVEN": "ORGCORP",
	} {
		original, found, err := store.GetReverse(fake)
		require.NoError(t, err)
		assert.True(t, found, "reverse row for fake %q must be present", fake)
		assert.Equal(t, wantOriginal, original, "reverse mapping for fake %q", fake)
	}
}

// TestFreeze_CaseMatchedRowsDeterministic asserts two freezes of the same
// multi-casing proposal produce an identical store (the sorted-key emit makes the
// Put sequence stable; re-freeze is an idempotent no-op).
func TestFreeze_CaseMatchedRowsDeterministic(t *testing.T) {
	store := openTestBoltStore(t)
	require.NoError(t, Freeze(store, multiCasingOrgProposal(), FreezeOptions{}), "first freeze")
	first, err := store.List()
	require.NoError(t, err)

	require.NoError(t, Freeze(store, multiCasingOrgProposal(), FreezeOptions{}), "second freeze must be a no-op")
	second, err := store.List()
	require.NoError(t, err)
	assert.Len(t, second, len(first), "re-freezing the multi-casing proposal must not duplicate any row")
}

// TestFreeze_ShortRootNoCaseMatchedRow asserts the over-match gate (D-08) still
// holds for the case-matched rows: a short (2-3 char) org root emits NO bare row
// in ANY casing — the eligibility gate is applied to the lowercased form before
// any casing variant is considered.
func TestFreeze_ShortRootNoCaseMatchedRow(t *testing.T) {
	store := openTestBoltStore(t)

	p := &Proposal{
		Version: ProposalVersion,
		Repo:    "test-repo",
		Entities: []Entity{
			{
				ID:         "ent-short-casing",
				RealRoot:   "zo",
				FakeRoot:   "qx",
				Confidence: ConfidenceHigh,
				Checked:    true,
				Candidates: []Candidate{
					{
						Value:    "ZO.Go",
						Category: engine.CategoryNamespace,
						Suggestion: Suggestion{
							Fake:       "qx.yz",
							Confidence: ConfidenceHigh,
							SubMappings: []SubMapping{
								{Original: "ZO", Fake: "qx"},
								{Original: "Zo", Fake: "qx"},
								{Original: "Go", Fake: "yz"},
							},
						},
					},
				},
			},
		},
	}
	require.NoError(t, Freeze(store, p, FreezeOptions{}))

	entries, err := store.List()
	require.NoError(t, err)
	assert.Len(t, entries, 1, "a short/ineligible root emits the compound row only — no bare row in any casing (D-08)")

	for _, casing := range []string{"zo", "Zo", "ZO"} {
		_, found, err := store.Get(casing)
		require.NoError(t, err)
		assert.False(t, found, "a 2-char root must NOT get a bare row in casing %q (deferred D-08)", casing)
	}
}

// ----- Task 2 (Plan 04): the case-sensitive multi-casing SC2 proof (engine-unchanged) -----

// TestFreeze_SweepCleansAllCasings is the Plan-04 SC2 gap-closure proof at the
// inspect layer (sibling to TestFreeze_SweepCleansAllCompoundForms, which stays
// intact). After freezing a proposal whose SubMappings carry the org root AND tail
// in UPPER and Title casing, an engine.Anonymize over the frozen store leaves ZERO
// surviving org-token segments for ALL SIX previously-leaking casings —
// CASE-SENSITIVELY asserted:
//
//	bare Title  "Orgcorp"
//	bare UPPER  "ORGCORP"
//	UPPER dot   "ORGCORP.BILLING"
//	Title snake "Orgcorp_Billing"
//	UPPER snake "ORGCORP_BILLING"
//	UPPER hyph  "ORGCORP-BILLING"
//
// Round-trip stays byte-identical (bijection preserved; the engine sweep is
// UNCHANGED).
//
// PascalCase-concatenated (OrgcorpBilling) note: under the multi-casing table that
// closes the six-casing gap, the case-matched Title rows (Orgcorp→Skyhaven,
// Billing→Ledger) ALSO clean the PascalCase-concatenated form as a beneficial
// side-effect (the case-sensitive sweep matches Orgcorp + Billing inside it). This
// is a strict superset of D-08's "accept" disposition (cleaned ⊃ accepted-surviving).
// The GENUINE D-08 residual — a PascalCase-concatenated form whose casing the scan
// did NOT detect (lowercase-only detection) — is proven to survive separately in
// TestFreeze_PascalConcat_D08Residual. (See the SUMMARY deviation note.)
func TestFreeze_SweepCleansAllCasings(t *testing.T) {
	store := openTestBoltStore(t)
	eng, err := engine.New([]byte("test-secret-sc2-casing"), store)
	require.NoError(t, err)

	require.NoError(t, Freeze(store, multiCasingOrgProposal(), FreezeOptions{}))

	// An input embedding all six leaking casings PLUS the lowercase bare form
	// (canonical-row proof). The lowercase DOTTED form (orgcorp.billing) is
	// deliberately omitted: its bare-row sweep image (skyhaven.ledger) coincides
	// with the compound row's fake, an inherent ambiguity of the lowercase-canonical
	// + compound design (27-02), out of scope for this casing gap-closure.
	input := "" +
		"title_bare: Orgcorp\n" +
		"upper_bare: ORGCORP\n" +
		"upper_dot: ORGCORP.BILLING\n" +
		"title_snake: Orgcorp_Billing\n" +
		"upper_snake: ORGCORP_BILLING\n" +
		"upper_hyphen: ORGCORP-BILLING\n" +
		"lower_bare: orgcorp\n"
	anon, err := eng.Anonymize([]byte(input))
	require.NoError(t, err)
	out := string(anon)

	// The six previously-leaking casings must be ABSENT (case-sensitive).
	leaking := []string{
		"Orgcorp",         // bare Title (substring of Orgcorp.* / Orgcorp_*; all must be gone)
		"ORGCORP",         // bare UPPER (substring of ORGCORP.* / ORGCORP_* / ORGCORP-*)
		"ORGCORP.BILLING", // UPPER dotted
		"Orgcorp_Billing", // Title snake
		"ORGCORP_BILLING", // UPPER snake
		"ORGCORP-BILLING", // UPPER hyphen
	}
	for _, form := range leaking {
		assert.NotContains(t, out, form,
			"previously-leaking casing %q must be substituted at clone time (SC2)", form)
	}

	// Lowercase forms also cleaned (the canonical row).
	assert.NotContains(t, out, "orgcorp",
		"no lowercase org root may survive")

	// Round-trip must hold byte-identically (bijection preserved; sweep unchanged).
	restored, err := eng.Deanonymize(anon)
	require.NoError(t, err)
	assert.Equal(t, input, string(restored),
		"deanonymize(anonymize(X)) must equal X byte-for-byte over the multi-casing input")
}

// TestFreeze_PascalConcat_D08Residual proves the GENUINE D-08 accepted residual:
// when the org root is detected ONLY in lowercase (no Title/UPPER occurrences in
// the repo), the case-sensitive sweep does NOT clean a PascalCase-concatenated
// form (OrgcorpBilling) — it is a single delimiter-free token whose casing the
// scan never saw. Asserted as SURVIVING (not cleaned), per D-08. This is the
// faithful enforcement of the documented accepted residual; round-trip holds.
func TestFreeze_PascalConcat_D08Residual(t *testing.T) {
	store := openTestBoltStore(t)
	eng, err := engine.New([]byte("test-secret-d08"), store)
	require.NoError(t, err)

	// Lowercase-ONLY detection: the SubMappings carry the org segments in lowercase
	// only (the org root never appeared Title/UPPER in the repo). bareRows emits the
	// canonical lowercase rows and NO case-matched rows, so the case-sensitive sweep
	// never matches the Title-cased segments inside OrgcorpBilling.
	lowerOnly := &Proposal{
		Version: ProposalVersion,
		Repo:    "test-repo",
		Entities: []Entity{
			{
				ID:         "ent-loweronly",
				RealRoot:   "orgcorp",
				FakeRoot:   "skyhaven",
				Confidence: ConfidenceHigh,
				Checked:    true,
				Candidates: []Candidate{
					{
						Value:    "orgcorp.billing",
						Category: engine.CategoryNamespace,
						Suggestion: Suggestion{
							Fake:       "skyhaven.ledger",
							Confidence: ConfidenceHigh,
							SubMappings: []SubMapping{
								{Original: "orgcorp", Fake: "skyhaven"},
								{Original: "billing", Fake: "ledger"},
							},
						},
					},
				},
			},
		},
	}
	require.NoError(t, Freeze(store, lowerOnly, FreezeOptions{}))

	input := "concat: OrgcorpBilling\nlower: orgcorp\n"
	anon, err := eng.Anonymize([]byte(input))
	require.NoError(t, err)
	out := string(anon)

	// The lowercase bare root IS cleaned by the canonical row...
	assert.NotContains(t, out, "\norgcorp", "the lowercase bare org root must be cleaned")
	// ...but the PascalCase-concatenated form SURVIVES (D-08 accepted residual):
	// no Title row exists (lowercase-only detection), so the case-sensitive sweep
	// leaves OrgcorpBilling in clear. Documented, accepted; NOT asserted cleaned.
	assert.Contains(t, out, "OrgcorpBilling",
		"with lowercase-only detection the PascalCase-concatenated form is the documented D-08 accepted residual (survives)")

	restored, err := eng.Deanonymize(anon)
	require.NoError(t, err)
	assert.Equal(t, input, string(restored), "round-trip must hold over the D-08 residual input")
}

// TestFreeze_SkipsEcosystemRow (Phase-28 / D-04 / D-05 / SUGG-04) is the freeze-side
// ecosystem guard: a proposal with ONE Checked ecosystem/import-derived candidate
// plus TWO legit org tokens must FREEZE the two org rows and SKIP the ecosystem row
// (continue, not return) — a bulk approve with one noise term must still freeze
// every legit org token. The refused count is surfaced via FreezeWithStats. No raw
// value appears in any error (none expected here).
func TestFreeze_SkipsEcosystemRow(t *testing.T) {
	store := openTestBoltStore(t)

	p := &Proposal{
		Version: ProposalVersion,
		Repo:    "test-repo",
		Entities: []Entity{
			{
				ID: "ent-ecosystem", RealRoot: "microsoft", FakeRoot: "microsoft",
				Confidence: ConfidenceHigh, Checked: true,
				Candidates: []Candidate{{
					Value: "microsoft.extensions.logging", Category: engine.CategoryTerm,
					Suggestion: Suggestion{Fake: "skyhaven.extensions.logging", Confidence: ConfidenceHigh},
				}},
			},
			{
				ID: "ent-org-1", RealRoot: "orgcorp", FakeRoot: "skyhaven",
				Confidence: ConfidenceHigh, Checked: true,
				Candidates: []Candidate{{
					Value: "orgcorp-billing", Category: engine.CategoryTerm,
					Suggestion: Suggestion{Fake: "skyhaven-billing", Confidence: ConfidenceHigh},
				}},
			},
			{
				ID: "ent-org-2", RealRoot: "zorg", FakeRoot: "maple",
				Confidence: ConfidenceHigh, Checked: true,
				Candidates: []Candidate{{
					Value: "zorg-payments", Category: engine.CategoryTerm,
					Suggestion: Suggestion{Fake: "maple-payments", Confidence: ConfidenceHigh},
				}},
			},
		},
	}

	stats, err := FreezeWithStats(store, p, FreezeOptions{})
	require.NoError(t, err, "a single ecosystem term must not fail the whole freeze")
	assert.Equal(t, 1, stats.Refused, "exactly one ecosystem-derived row must be refused")

	entries, err := store.List()
	require.NoError(t, err)

	// The two legit org rows were frozen.
	got := map[string]string{}
	for _, e := range entries {
		got[e.Original] = e.Fake
	}
	assert.Equal(t, "skyhaven-billing", got["orgcorp-billing"], "org row 1 must be frozen")
	assert.Equal(t, "maple-payments", got["zorg-payments"], "org row 2 must be frozen")

	// The ecosystem row was NOT frozen (verified by store contents — no raw value in errors).
	_, found, err := store.Get("microsoft.extensions.logging")
	require.NoError(t, err)
	assert.False(t, found, "the ecosystem/import-derived row must NOT be frozen (SUGG-04)")
}

// boolPtr returns a pointer to b (the tri-state Candidate.Checked helper).
func boolPtr(b bool) *bool { return &b }

// TestFreeze_CandidateNilBackCompat (quick-260612-hyz FIX 3 / T-Q12-01): a
// proposal whose candidates carry NO Checked field (nil) behaves byte-identically
// to the entity-level contract — every candidate of a checked entity is written,
// exactly like before the per-candidate gate existed. An explicit Checked=true
// behaves identically to nil.
func TestFreeze_CandidateNilBackCompat(t *testing.T) {
	// nil candidates (legacy payload).
	storeNil := openTestBoltStore(t)
	require.NoError(t, Freeze(storeNil, paymentProposal(), FreezeOptions{}))
	nilEntries, err := storeNil.List()
	require.NoError(t, err)

	// Explicit Checked=true on every candidate — must produce the SAME table.
	storeTrue := openTestBoltStore(t)
	pTrue := paymentProposal()
	for ei := range pTrue.Entities {
		for ci := range pTrue.Entities[ei].Candidates {
			pTrue.Entities[ei].Candidates[ci].Checked = boolPtr(true)
		}
	}
	require.NoError(t, Freeze(storeTrue, pTrue, FreezeOptions{}))
	trueEntries, err := storeTrue.List()
	require.NoError(t, err)

	require.Equal(t, len(nilEntries), len(trueEntries),
		"explicit Checked=true must be byte-identical to nil (inherit)")
	assert.Len(t, nilEntries, 2, "the legacy entity-level contract writes both candidates")
}

// TestFreeze_CandidateUncheckedSkippedSilently (quick-260612-hyz FIX 3): inside
// a CHECKED entity, a candidate with explicit Checked=false is skipped silently —
// its rows (compound AND bare) are not written, it is NOT Refused-counted — while
// the other candidates' rows (including their bare rows) are still written.
func TestFreeze_CandidateUncheckedSkippedSilently(t *testing.T) {
	store := openTestBoltStore(t)

	p := &Proposal{
		Version: ProposalVersion,
		Repo:    "test-repo",
		Entities: []Entity{
			{
				ID: "ent-mixed", RealRoot: "orgcorp", FakeRoot: "skyhaven",
				Confidence: ConfidenceHigh, Checked: true,
				Candidates: []Candidate{
					{
						// Approved candidate (nil = inherit the checked entity).
						Value: "orgcorp-billing", Category: engine.CategoryNamespace,
						Suggestion: Suggestion{
							Fake: "skyhaven-ledger", Confidence: ConfidenceHigh,
							SubMappings: []SubMapping{{Original: "orgcorp", Fake: "skyhaven"}},
						},
					},
					{
						// Explicitly UNCHECKED candidate — skipped silently.
						Value: "orgcorp.payments", Category: engine.CategoryNamespace,
						Checked: boolPtr(false),
						Suggestion: Suggestion{
							Fake: "skyhaven.rivulet", Confidence: ConfidenceHigh,
							SubMappings: []SubMapping{
								{Original: "orgcorp", Fake: "skyhaven"},
								{Original: "payments", Fake: "rivulet"},
							},
						},
					},
				},
			},
		},
	}

	stats, err := FreezeWithStats(store, p, FreezeOptions{})
	require.NoError(t, err)
	assert.Equal(t, 0, stats.Refused,
		"an explicitly-unchecked candidate is skipped, never Refused-counted")

	// The approved candidate's compound row AND its bare org-root row are written.
	fake, found, err := store.Get("orgcorp-billing")
	require.NoError(t, err)
	require.True(t, found, "the approved candidate must be frozen")
	assert.Equal(t, "skyhaven-ledger", fake)
	_, rootFound, err := store.Get("orgcorp")
	require.NoError(t, err)
	assert.True(t, rootFound, "the approved candidate's bare org-root row must be written")

	// The unchecked candidate's compound row is absent.
	_, found, err = store.Get("orgcorp.payments")
	require.NoError(t, err)
	assert.False(t, found, "the unchecked candidate must NOT be frozen")
	// Its tail bare row is absent too (no row of the unchecked candidate emits).
	_, found, err = store.Get("payments")
	require.NoError(t, err)
	assert.False(t, found, "no bare row of the unchecked candidate may be written")
}

// TestFreeze_SkipsDotNetVendorRow (quick-260612-hyz FIX 1, freeze-level): a
// Checked entity whose candidate Value is a .NET/NuGet vendor namespace
// (Azure.Identity) must be REFUSED at freeze (stats.Refused++, no store row),
// while a legit org token in the same batch is still frozen.
func TestFreeze_SkipsDotNetVendorRow(t *testing.T) {
	store := openTestBoltStore(t)

	p := &Proposal{
		Version: ProposalVersion,
		Repo:    "test-repo",
		Entities: []Entity{
			{
				ID: "ent-azure", RealRoot: "azure", FakeRoot: "azure",
				Confidence: ConfidenceHigh, Checked: true,
				Candidates: []Candidate{{
					Value: "Azure.Identity", Category: engine.CategoryTerm,
					Suggestion: Suggestion{Fake: "skyhaven.identity", Confidence: ConfidenceHigh},
				}},
			},
			{
				ID: "ent-org", RealRoot: "orgcorp", FakeRoot: "skyhaven",
				Confidence: ConfidenceHigh, Checked: true,
				Candidates: []Candidate{{
					Value: "orgcorp-billing", Category: engine.CategoryTerm,
					Suggestion: Suggestion{Fake: "skyhaven-billing", Confidence: ConfidenceHigh},
				}},
			},
		},
	}

	stats, err := FreezeWithStats(store, p, FreezeOptions{})
	require.NoError(t, err, "a vendor-namespace row must not fail the whole freeze")
	assert.Equal(t, 1, stats.Refused, "the Azure.Identity row must be refused")

	_, found, err := store.Get("Azure.Identity")
	require.NoError(t, err)
	assert.False(t, found, "a .NET vendor namespace must never be frozen")

	fake, found, err := store.Get("orgcorp-billing")
	require.NoError(t, err)
	assert.True(t, found)
	assert.Equal(t, "skyhaven-billing", fake, "the legit org token must still be frozen")
}

// TestFreeze_SkipsKeywordRow (Phase-28 / D-03 / D-05): a language-keyword candidate
// (string) approved by accident is refused at freeze time, never written to the
// store, while a legit org token in the same batch is frozen.
func TestFreeze_SkipsKeywordRow(t *testing.T) {
	store := openTestBoltStore(t)

	p := &Proposal{
		Version: ProposalVersion,
		Repo:    "test-repo",
		Entities: []Entity{
			{
				ID: "ent-keyword", RealRoot: "string", FakeRoot: "string",
				Confidence: ConfidenceHigh, Checked: true,
				Candidates: []Candidate{{
					Value: "string", Category: engine.CategoryTerm,
					Suggestion: Suggestion{Fake: "willow", Confidence: ConfidenceHigh},
				}},
			},
			{
				ID: "ent-org", RealRoot: "orgcorp", FakeRoot: "skyhaven",
				Confidence: ConfidenceHigh, Checked: true,
				Candidates: []Candidate{{
					Value: "orgcorp", Category: engine.CategoryTerm,
					Suggestion: Suggestion{Fake: "skyhaven", Confidence: ConfidenceHigh},
				}},
			},
		},
	}

	stats, err := FreezeWithStats(store, p, FreezeOptions{})
	require.NoError(t, err)
	assert.Equal(t, 1, stats.Refused, "the keyword row must be refused")

	_, found, err := store.Get("string")
	require.NoError(t, err)
	assert.False(t, found, "a language keyword must never be frozen")

	fake, found, err := store.Get("orgcorp")
	require.NoError(t, err)
	assert.True(t, found)
	assert.Equal(t, "skyhaven", fake, "the legit org token must still be frozen")
}
