package inspect

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zkarahacane/lethe/internal/engine"
	"github.com/zkarahacane/lethe/internal/mapping"
)

// newInspectTestEngine creates a deterministic engine backed by a fixed secret
// and a fresh temporary bbolt store. The fixed secret ensures the golden
// fixture is reproducible across machines (RESEARCH Pitfall 3).
func newInspectTestEngine(t *testing.T, secret string) *engine.Engine {
	t.Helper()
	dir := t.TempDir()
	store, err := mapping.Open(filepath.Join(dir, "inspect-test.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	eng, err := engine.New([]byte(secret), store)
	require.NoError(t, err)
	return eng
}

// paymentFixtureFiles returns the canonical payment-family fixture files used
// by both TestInspect and TestProposal_Golden (single source of truth to
// prevent fixture drift).
//
// The fixture deliberately contains:
//   - Three payment-family members (namespace, FQDN, hostname) across 2+ files
//     to ensure file-spread > 1 (CONTEXT worked example: payment→river)
//   - An "acme"-everywhere file to test the acme-leak regression (RESEARCH
//     Pitfall 4: acme must be a RENAME, never KEEP)
func paymentFixtureFiles() map[string]string {
	return map[string]string{
		"deploy/production.yaml": strings.Join([]string{
			"namespace: payment-service-prod",
			"host: payment.prod.internal",
			// third member: FQDN with payment root so clustering picks it up
			"replica: payment-cache-prod",
			"env: prod",
		}, "\n") + "\n",
		"config/services.yaml": strings.Join([]string{
			"namespace: payment-service-prod",
			"endpoint: payment.prod.internal",
		}, "\n") + "\n",
		"docs/acme-notes.txt": strings.Join([]string{
			"namespace: acme-service-prod",
			"host: acme.prod.internal",
		}, "\n") + "\n",
	}
}

// TestInspect_Payment verifies the full pipeline on the canonical payment fixture:
//   - Returns a non-nil Proposal with version "inspect.v1"
//   - Contains at least one entity (the payment family)
//   - Entity IDs are opaque (no raw value like "payment" leaked)
//   - The Proposal is deterministic (stable across -count=5)
func TestInspect_Payment(t *testing.T) {
	eng := newInspectTestEngine(t, "golden-secret-for-payment-test")
	repo := buildFixtureRepo(t, paymentFixtureFiles())

	p, err := Inspect(context.Background(), repo, eng, Options{})
	require.NoError(t, err, "Inspect must not error on a valid repo with infra identifiers")
	require.NotNil(t, p)

	// Version envelope must be set.
	assert.Equal(t, ProposalVersion, p.Version, "Version must be ProposalVersion")

	// There must be at least one entity.
	assert.NotEmpty(t, p.Entities, "expected at least one entity from the payment fixture")

	// Entity IDs must be opaque — non-empty and not equal to any raw root value.
	for _, ent := range p.Entities {
		assert.NotEmpty(t, ent.ID, "entity ID must be set")
		// The ID must not be the real root itself (opaque ID invariant T-06.2-23).
		assert.NotEqual(t, ent.RealRoot, ent.ID, "entity ID must not be the raw real root")
	}

	// Serialized JSON must not contain "real_root" key (json:"-" invariant).
	// Note: raw RealRoot values may legitimately appear inside candidate.Value
	// strings (e.g. "acme-service-prod" contains "acme"). What must NOT appear
	// is the JSON key "real_root" which would indicate the json:"-" tag was removed.
	jsonBytes, err := json.Marshal(p)
	require.NoError(t, err)
	require.NotContains(t, string(jsonBytes), `"real_root"`,
		"LEAK GUARD: 'real_root' JSON key must never appear in Proposal output")
}

// TestInspect_Deterministic verifies two Inspect runs on identical input produce
// byte-identical JSON (RESEARCH Pitfall 3 — no timestamps, all collections sorted).
func TestInspect_Deterministic(t *testing.T) {
	// Two engines with the same secret on independent stores.
	eng1 := newInspectTestEngine(t, "determ-secret")
	eng2 := newInspectTestEngine(t, "determ-secret")
	repo := buildFixtureRepo(t, paymentFixtureFiles())

	p1, err := Inspect(context.Background(), repo, eng1, Options{})
	require.NoError(t, err)
	p2, err := Inspect(context.Background(), repo, eng2, Options{})
	require.NoError(t, err)

	j1, _ := json.MarshalIndent(p1, "", "  ")
	j2, _ := json.MarshalIndent(p2, "", "  ")
	assert.Equal(t, string(j1), string(j2), "two Inspect runs on the same fixture must produce identical JSON")
}

// TestProposal_Golden is the golden-fixture test for the canonical payment
// fixture. It asserts:
//   - The Proposal JSON matches the committed golden (payment_proposal.golden.json)
//   - The golden shows: payment family with coherent fake root, acme as RENAME
//     suggestion (not kept), version "inspect.v1", no RealRoot leak
//
// Run with -update to regenerate the golden:
//
//	go test ./internal/inspect -run TestProposal_Golden -update
func TestProposal_Golden(t *testing.T) {
	// Fixed secret: must be identical every time so the golden is reproducible
	// on any machine with any gofakeit version (RESEARCH Pitfall 3).
	const fixedSecret = "lethe-golden-secret-v1"

	eng := newInspectTestEngine(t, fixedSecret)
	repo := buildFixtureRepo(t, paymentFixtureFiles())

	p, err := Inspect(context.Background(), repo, eng, Options{IncludeLow: true})
	require.NoError(t, err)
	require.NotNil(t, p)

	// Set Repo to a stable value so the golden doesn't encode the temp path.
	p.Repo = "test/payment-fixture"

	got, err := json.MarshalIndent(p, "", "  ")
	require.NoError(t, err)

	assertGolden(t, got, "payment_proposal.golden.json")
}

// crossStackFixtureFiles returns a SYNTHETIC mixed-stack fixture exercising the
// Phase-24 harvest stage: a Go import carrying a dotted org host, a C# namespace
// carrying an org segment, an email address carrying an org domain — alongside
// the canonical payment IaC files so the existing IaC proposal can be asserted
// unchanged. All org names are invented (acme / orgcorp / zorg / portefeuille);
// NO client repo content is committed (CONTEXT risk).
func crossStackFixtureFiles() map[string]string {
	m := paymentFixtureFiles()
	// Go import → dotted org host candidate (git.zorg.internal).
	m["svc/client/foo.go"] = strings.Join([]string{
		"package client",
		"",
		`import "git.zorg.internal/team/sdk"`,
	}, "\n") + "\n"
	// C# namespace → dotted org namespace (Orgcorp.Billing).
	m["billing/Billing.cs"] = strings.Join([]string{
		"namespace Orgcorp.Billing",
		"{",
		"}",
	}, "\n") + "\n"
	// Prose email → org FQDN domain (acmecorp.example).
	m["docs/contact.md"] = "# Contact\n\nReach the team at: a.b@acmecorp.example\n"
	return m
}

// TestInspect_CrossStackHarvest is the Phase-24 integration assertion: the full
// inspect pipeline surfaces code-import / C#-namespace / email-domain candidates
// from a mixed-stack fixture (REQ-24-1, REQ-24-2), while the existing payment IaC
// proposal and all prior invariants still hold. Determinism is checked via
// -count=5 at the package level; this test additionally asserts two independent
// runs are byte-identical.
func TestInspect_CrossStackHarvest(t *testing.T) {
	eng := newInspectTestEngine(t, "cross-stack-secret")
	repo := buildFixtureRepo(t, crossStackFixtureFiles())

	p, err := Inspect(context.Background(), repo, eng, Options{IncludeLow: true})
	require.NoError(t, err)
	require.NotNil(t, p)
	assert.Equal(t, ProposalVersion, p.Version)

	// Collect every candidate value across all entities (lower-cased).
	var values []string
	paymentSeen := false
	for _, ent := range p.Entities {
		for _, c := range ent.Candidates {
			lv := strings.ToLower(c.Value)
			values = append(values, lv)
			if strings.Contains(lv, "payment") {
				paymentSeen = true
			}
		}
	}

	// containsToken reports whether any candidate value contains the given org
	// token as a substring (the harvested value may be the full dotted host or
	// namespace; the token is the org fingerprint within it).
	containsToken := func(tok string) bool {
		for _, v := range values {
			if strings.Contains(v, tok) {
				return true
			}
		}
		return false
	}

	// REQ-24-1: Go import dotted host surfaces the org segment.
	assert.Truef(t, containsToken("zorg"),
		"expected a candidate surfacing the Go-import org token 'zorg'; values=%v", values)
	// REQ-24-1: C# namespace surfaces the org segment.
	assert.Truef(t, containsToken("orgcorp"),
		"expected a candidate surfacing the C#-namespace org token 'orgcorp'; values=%v", values)
	// REQ-24-2: email domain surfaces the org FQDN.
	assert.Truef(t, containsToken("acmecorp"),
		"expected a candidate surfacing the email-domain org token 'acmecorp'; values=%v", values)

	// The existing payment IaC family is still surfaced unchanged (additive).
	assert.Truef(t, paymentSeen,
		"existing payment IaC candidate must still be surfaced after the additive harvest; values=%v", values)

	// No raw real_root key may ever leak (core invariant unchanged).
	jsonBytes, err := json.Marshal(p)
	require.NoError(t, err)
	require.NotContains(t, string(jsonBytes), `"real_root"`,
		"LEAK GUARD: 'real_root' key must never appear in Proposal output")

	// Determinism: a second run on an independent engine with the same secret must
	// produce byte-identical JSON (no map-order non-determinism in the harvest).
	eng2 := newInspectTestEngine(t, "cross-stack-secret")
	p2, err := Inspect(context.Background(), repo, eng2, Options{IncludeLow: true})
	require.NoError(t, err)
	j1, _ := json.MarshalIndent(p, "", "  ")
	j2, _ := json.MarshalIndent(p2, "", "  ")
	assert.Equal(t, string(j1), string(j2),
		"cross-stack harvest must be deterministic across runs")
}

// TestInspect_HarvestPreservesPayment asserts the additive harvest does NOT
// change the payment-only proposal: running Inspect on the canonical payment
// fixture (no code/email files) must yield the same entity set as before the
// harvest stage existed — the harvest contributes zero candidates here, so the
// IaC proposal is untouched.
func TestInspect_HarvestPreservesPayment(t *testing.T) {
	eng := newInspectTestEngine(t, "harvest-preserves-payment")
	repo := buildFixtureRepo(t, paymentFixtureFiles())

	p, err := Inspect(context.Background(), repo, eng, Options{})
	require.NoError(t, err)
	require.NotNil(t, p)

	// The payment family must still be present (additive harvest adds nothing on a
	// pure-IaC repo: there are no code imports or emails to harvest).
	assert.NotEmpty(t, p.Entities, "payment fixture must still produce its IaC entity after the harvest stage")

	paymentSeen := false
	for _, ent := range p.Entities {
		for _, c := range ent.Candidates {
			if strings.Contains(strings.ToLower(c.Value), "payment") {
				paymentSeen = true
			}
		}
	}
	assert.True(t, paymentSeen, "payment IaC candidate must be preserved unchanged by the additive harvest")
}

// multiCategoryFixtureFiles returns a synthetic fixture spanning every category
// that previously suffered silent passthrough, plus the genuinely-unanonymizable
// convention-only case:
//
//   - FQDN with a compound identifying label + a convention tail
//     ("redis-master.cache.svc.cluster.local") — the multi-ubiquitous-label case
//     that the whole-value pickFamilyRoot fallback used to pass through.
//   - FQDN with an identifying root + convention labels ("billing.prod.internal").
//   - Namespace with an identifying root ("billing-service-prod") and one whose
//     identifying token is NOT the family root ("auth-cache-prod").
//   - Private IPv4 in each of the three RFC-1918 ranges (10/8, 172.16/12,
//     192.168/16) — these were 100% passthrough before req B.
//   - Convention-only namespace ("svc-test") and FQDN ("svc.cluster.local") whose
//     every label is a convention word — the unanonymizable req-A case that must
//     be emitted low-confidence with a manual-attention why.
func multiCategoryFixtureFiles() map[string]string {
	return map[string]string{
		"infra/a.yaml": strings.Join([]string{
			"host: redis-master.cache.svc.cluster.local",
			"fqdn: billing.prod.internal",
			"namespace: billing-service-prod",
			"ip: 10.42.3.15",
		}, "\n") + "\n",
		"infra/b.yaml": strings.Join([]string{
			"host: redis-master.cache.svc.cluster.local",
			"namespace: auth-cache-prod",
			"ip172: 172.16.0.5",
			"ip192: 192.168.1.1",
		}, "\n") + "\n",
		"infra/c.yaml": strings.Join([]string{
			// Convention-only values: every label is a convention word, so there
			// is no substitutable token — must be flagged low + manual.
			"ns: svc-test",
			"host: svc.cluster.local",
		}, "\n") + "\n",
	}
}

// TestInspect_NoSilentPassthrough is the requirement-A invariant: across a
// multi-category fixture, NO candidate may be emitted with a fake that equals
// its value UNLESS it is marked ConfidenceLow with a manual-attention why. This
// is the regression test for the 81%-passthrough bug on real repositories.
//
// For each candidate exactly one of the following must hold:
//
//	(1) suggestion.fake != value         — genuinely anonymized; OR
//	(2) confidence == low AND why signals manual attention — unanonymizable.
//
// Additionally every IPv4 candidate MUST satisfy (1) — there is no excuse for an
// IP passthrough after req B (the private generator always changes octets 2-4).
func TestInspect_NoSilentPassthrough(t *testing.T) {
	eng := newInspectTestEngine(t, "no-passthrough-secret")
	repo := buildFixtureRepo(t, multiCategoryFixtureFiles())

	// IncludeLow so the unanonymizable convention-only candidates are present in
	// the proposal and can be asserted on.
	p, err := Inspect(context.Background(), repo, eng, Options{IncludeLow: true})
	require.NoError(t, err)
	require.NotNil(t, p)

	seenCategories := map[engine.Category]bool{}
	total := 0
	for _, ent := range p.Entities {
		for _, c := range ent.Candidates {
			total++
			seenCategories[c.Category] = true
			anonymized := c.Suggestion.Fake != c.Value

			if anonymized {
				continue // case (1): genuinely different fake — OK.
			}

			// case (2): a passthrough is only acceptable if it is explicitly
			// flagged low-confidence AND the why asks for manual attention.
			assert.Equalf(t, ConfidenceLow, c.Suggestion.Confidence,
				"passthrough candidate %q (cat=%s) must be ConfidenceLow, got %s",
				c.Value, c.Category, c.Suggestion.Confidence)
			assert.Containsf(t, c.Suggestion.Why, "manual attention",
				"passthrough candidate %q (cat=%s) must carry a manual-attention why, got %q",
				c.Value, c.Category, c.Suggestion.Why)

			// An IPv4 candidate must NEVER pass through (req B is unconditional).
			assert.NotEqualf(t, engine.CategoryIPv4, c.Category,
				"IPv4 candidate %q must be anonymized — IP passthrough is forbidden", c.Value)
		}
	}

	require.Positive(t, total, "fixture must yield candidates")
	// Guard that the fixture actually exercised the IPv4 path (the 100%-passthrough
	// category before this fix); otherwise the IP assertion above is vacuous.
	require.Truef(t, seenCategories[engine.CategoryIPv4],
		"fixture must contain at least one IPv4 candidate to exercise req B")

	// No raw real_root key may ever leak (core invariant unchanged).
	jsonBytes, err := json.Marshal(p)
	require.NoError(t, err)
	require.NotContains(t, string(jsonBytes), `"real_root"`,
		"LEAK GUARD: 'real_root' key must never appear in Proposal output")
}

// TestInspect_IPv4Anonymized verifies requirement B end-to-end: every private
// IPv4 candidate is anonymized to a different, valid IP that preserves the
// private /8 prefix, and the result is deterministic across repeated runs.
func TestInspect_IPv4Anonymized(t *testing.T) {
	eng1 := newInspectTestEngine(t, "ipv4-secret")
	eng2 := newInspectTestEngine(t, "ipv4-secret")
	repo := buildFixtureRepo(t, multiCategoryFixtureFiles())

	p1, err := Inspect(context.Background(), repo, eng1, Options{IncludeLow: true})
	require.NoError(t, err)
	p2, err := Inspect(context.Background(), repo, eng2, Options{IncludeLow: true})
	require.NoError(t, err)

	collect := func(p *Proposal) map[string]string {
		m := map[string]string{}
		for _, ent := range p.Entities {
			for _, c := range ent.Candidates {
				if c.Category == engine.CategoryIPv4 {
					m[c.Value] = c.Suggestion.Fake
				}
			}
		}
		return m
	}

	ips1 := collect(p1)
	require.NotEmpty(t, ips1, "fixture must yield IPv4 candidates")

	ips2 := collect(p2)
	for original, fake := range ips1 {
		// Prefix preserved.
		assert.Equal(t, strings.SplitN(original, ".", 2)[0], strings.SplitN(fake, ".", 2)[0],
			"IPv4 %q → %q must preserve the private /8 first octet", original, fake)
		// Anonymized.
		assert.NotEqual(t, original, fake, "IPv4 %q must be anonymized", original)
		// 4 octets.
		assert.Len(t, strings.Split(fake, "."), 4, "IPv4 fake %q must keep 4 octets", fake)
		// Deterministic across engines with the same secret.
		assert.Equal(t, fake, ips2[original], "IPv4 anonymization must be deterministic for %q", original)
	}
}

// wave2FixtureFiles returns a SYNTHETIC fixture exercising the three Wave-2
// (24-02) recall arms together: RFC1918/RFC5737 IPs in .py + .md (REQ-24-3), a
// P-XYZ-RG-REACT-01-style structured resource code in a .tf (REQ-24-4), an
// unknown org namespace (portefeuille-prod) AND an allowlisted system namespace
// (kube-system) in the same IaC file (REQ-24-5). All org names are invented
// (xyz / portefeuille / zorg) — NO client repo content is committed (CONTEXT risk).
func wave2FixtureFiles() map[string]string {
	return map[string]string{
		// IaC: an unknown org namespace + an allowlisted system namespace, and the
		// structured resource code repeated across enough resources to also exercise
		// arm (b) recurrence (>= recurrenceThreshold distinct values).
		"infra/main.tf": strings.Join([]string{
			`namespace = "portefeuille-prod"`,
			`system_ns = "kube-system"`,
			`resource_a = "P-XYZ-RG-REACT-01"`,
			`resource_b = "P-XYZ-DB-API-02"`,
			`resource_c = "P-XYZ-NET-CORE-03"`,
			`region = "ch-gva-2"`,
		}, "\n") + "\n",
		// Code: RFC1918 IP in a Python string.
		"app/net.py": "PEER_IP = \"10.20.30.40\"  # internal peer\n",
		// Prose: RFC1918 + RFC5737 IPs in Markdown.
		"docs/network.md": "The node lives at 192.168.1.5 and the doc example is 192.0.2.10.\n",
	}
}

// TestInspect_Wave2_NamespaceDisposition is the REQ-24-5 integration assertion:
// an unknown namespace (portefeuille-prod) is surfaced for review as AMBIGUOUS
// (ConfidenceLow + Checked=false), while an allowlisted system namespace
// (kube-system) is NOT downgraded. The unknown namespace must appear in the
// proposal (surfaced, not dropped) but stay unchecked (never auto-applied).
func TestInspect_Wave2_NamespaceDisposition(t *testing.T) {
	eng := newInspectTestEngine(t, "wave2-nsdisp-secret")
	repo := buildFixtureRepo(t, wave2FixtureFiles())

	// IncludeLow so the AMBIGUOUS (low/unchecked) namespace entity is present.
	p, err := Inspect(context.Background(), repo, eng, Options{IncludeLow: true})
	require.NoError(t, err)
	require.NotNil(t, p)

	var portefeuilleEnt *Entity
	for i := range p.Entities {
		for _, c := range p.Entities[i].Candidates {
			if strings.Contains(strings.ToLower(c.Value), "portefeuille") {
				portefeuilleEnt = &p.Entities[i]
			}
		}
	}
	require.NotNilf(t, portefeuilleEnt,
		"unknown namespace portefeuille-prod must be SURFACED (not silently dropped/KEPT)")
	// AMBIGUOUS = surfaced but ConfidenceLow + unchecked (suggestion-only).
	assert.Equal(t, ConfidenceLow, portefeuilleEnt.Confidence,
		"unknown namespace entity must be ConfidenceLow (AMBIGUOUS)")
	assert.False(t, portefeuilleEnt.Checked,
		"unknown namespace entity must default Checked=false (operator must opt in)")
	assert.Containsf(t, portefeuilleEnt.Why, "manual review",
		"unknown namespace why must flag manual review; got %q", portefeuilleEnt.Why)

	// kube-system is allowlisted → its disposition is KEEP. The classifier confirms
	// the policy directly (the engine may not even surface kube-system as a
	// namespace candidate, since it lacks an env suffix; the disposition is the
	// load-bearing REQ-24-5 contract).
	assert.Equal(t, dispKeep, classifyNamespaceDisposition("kube-system"),
		"allowlisted kube-system must stay KEEP")
	assert.Equal(t, dispAmbiguous, classifyNamespaceDisposition("portefeuille-prod"),
		"unknown portefeuille-prod must be AMBIGUOUS")

	// Leak guard unchanged.
	jsonBytes, err := json.Marshal(p)
	require.NoError(t, err)
	require.NotContains(t, string(jsonBytes), `"real_root"`,
		"LEAK GUARD: 'real_root' key must never appear in Proposal output")
}

// TestInspect_Wave2_AmbiguousNotFrozenByDefault is the suggestion-only invariant
// (T-24-05): an AMBIGUOUS-only namespace is surfaced but NOT frozen by default.
// Freeze with default options must skip the unchecked AMBIGUOUS entity; the
// store must contain no mapping for the unknown namespace.
func TestInspect_Wave2_AmbiguousNotFrozenByDefault(t *testing.T) {
	dir := t.TempDir()
	store, err := mapping.Open(filepath.Join(dir, "freeze-test.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	eng, err := engine.New([]byte("wave2-freeze-secret"), store)
	require.NoError(t, err)

	repo := buildFixtureRepo(t, wave2FixtureFiles())
	p, err := Inspect(context.Background(), repo, eng, Options{IncludeLow: true})
	require.NoError(t, err)

	// Freeze with DEFAULT options (IncludeLow=false): unchecked AMBIGUOUS entities
	// must be skipped — nothing about the unknown namespace is persisted.
	require.NoError(t, Freeze(store, p, FreezeOptions{}))

	// The portefeuille-prod namespace must NOT be in the store (not auto-applied).
	_, found, err := store.Get("portefeuille-prod")
	require.NoError(t, err)
	assert.False(t, found,
		"AMBIGUOUS namespace portefeuille-prod must NOT be frozen by default (suggestion-only)")
}

// TestInspect_Wave2_IPInCodeAndProse is the REQ-24-3 integration assertion:
// RFC1918/RFC5737 IPs in .py (code) and .md (prose) files surface as IPv4
// candidates and are anonymized (not passed through).
func TestInspect_Wave2_IPInCodeAndProse(t *testing.T) {
	eng := newInspectTestEngine(t, "wave2-ip-secret")
	repo := buildFixtureRepo(t, wave2FixtureFiles())

	p, err := Inspect(context.Background(), repo, eng, Options{IncludeLow: true})
	require.NoError(t, err)
	require.NotNil(t, p)

	ipSeen := map[string]bool{}
	for _, ent := range p.Entities {
		for _, c := range ent.Candidates {
			if c.Category == engine.CategoryIPv4 {
				ipSeen[c.Value] = true
				// IPv4 candidates are always anonymized (req B, unconditional).
				assert.NotEqualf(t, c.Value, c.Suggestion.Fake,
					"IPv4 candidate %q must be anonymized", c.Value)
			}
		}
	}
	assert.Truef(t, ipSeen["10.20.30.40"],
		"RFC1918 IP from the .py code file must surface; got IPs=%v", keysOf(ipSeen))
	assert.Truef(t, ipSeen["192.168.1.5"],
		"RFC1918 IP from the .md prose file must surface; got IPs=%v", keysOf(ipSeen))
	assert.Truef(t, ipSeen["192.0.2.10"],
		"RFC5737 doc IP from the .md prose file must surface; got IPs=%v", keysOf(ipSeen))
}

// TestInspect_Wave2_StructuredCodeSurfaced is the REQ-24-4 integration assertion:
// a P-XYZ-RG-REACT-01-style IaC value surfaces the org code XYZ as a candidate.
func TestInspect_Wave2_StructuredCodeSurfaced(t *testing.T) {
	eng := newInspectTestEngine(t, "wave2-struct-secret")
	repo := buildFixtureRepo(t, wave2FixtureFiles())

	p, err := Inspect(context.Background(), repo, eng, Options{IncludeLow: true})
	require.NoError(t, err)
	require.NotNil(t, p)

	swnSeen := false
	for _, ent := range p.Entities {
		for _, c := range ent.Candidates {
			if strings.Contains(strings.ToLower(c.Value), "xyz") {
				swnSeen = true
			}
		}
	}
	assert.True(t, swnSeen,
		"the XYZ org code from P-XYZ-RG-REACT-01 must surface as a candidate (REQ-24-4)")
}

// TestInspect_Wave2_Deterministic asserts the full Wave-2 pipeline is byte-stable
// across runs (the new detector arms iterate in sorted order — no map-order bug).
func TestInspect_Wave2_Deterministic(t *testing.T) {
	repo := buildFixtureRepo(t, wave2FixtureFiles())
	eng1 := newInspectTestEngine(t, "wave2-determinism")
	eng2 := newInspectTestEngine(t, "wave2-determinism")

	p1, err := Inspect(context.Background(), repo, eng1, Options{IncludeLow: true})
	require.NoError(t, err)
	p2, err := Inspect(context.Background(), repo, eng2, Options{IncludeLow: true})
	require.NoError(t, err)

	j1, _ := json.MarshalIndent(p1, "", "  ")
	j2, _ := json.MarshalIndent(p2, "", "  ")
	assert.Equal(t, string(j1), string(j2),
		"Wave-2 pipeline must be deterministic across runs")
}

// keysOf returns the keys of a bool-set in unspecified order (test diagnostics).
func keysOf(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}
