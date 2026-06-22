package inspect

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zkarahacane/lethe/internal/engine"
)

// collidingNamer is a stub Namer that deliberately reproduces the external-dns
// root cause (Task 1): at probe 0 it returns the SAME fake noun for DISTINCT
// real roots, so substituting only the distinctive root while keeping the
// `-test` env suffix makes two different real namespaces assemble to the SAME
// fake string. The collisions are wired to match the reported pairs exactly:
//
//	go      → "man"     latency → "man"      (both assemble to "man-test")
//	under   → "number"  router  → "number"   (both assemble to "number-test")
//
// At probe > 0 it returns a probe-suffixed, root-suffixed noun so the
// orchestrator's post-assembly uniqueness gate can deterministically advance to
// a distinct fake. This proves the gate resolves assembled-string collisions
// regardless of the underlying Namer's collision behaviour.
type collidingNamer struct{}

var _ Namer = collidingNamer{}

func (collidingNamer) FakeRoot(realRoot string, probe uint64) string {
	if probe == 0 {
		switch strings.ToLower(realRoot) {
		case "go", "latency":
			return "man"
		case "under", "router":
			return "number"
		}
		// Any other root: a stable per-root noun at probe 0.
		return "root" + sanitizeForTest(realRoot)
	}
	// probe > 0: a distinct, deterministic fake per (root, probe) so the gate
	// can escape the collision. Keyed on the real root so it stays coherent.
	return fmt.Sprintf("p%d%s", probe, sanitizeForTest(realRoot))
}

func (collidingNamer) FakeIPv4(original string, probe uint64) string {
	// Not exercised by the namespace-only external-dns fixture, but the
	// interface requires it. Return a deterministic, probe-varying private IP.
	return fmt.Sprintf("10.0.0.%d", probe%254+1)
}

// sanitizeForTest reduces a root to a DNS-label-safe token for the stub.
func sanitizeForTest(s string) string {
	return engine.SanitizeLabel(s)
}

// externalDNSFixtureFiles reproduces the four external-dns namespace roots that
// triggered the in-proposal bijection collision. Each value is a distinct real
// namespace that keeps the `-test` env suffix.
func externalDNSFixtureFiles() map[string]string {
	return map[string]string{
		"deploy/a.yaml": strings.Join([]string{
			"ns1: go-test",
			"ns2: latency-test",
		}, "\n") + "\n",
		"deploy/b.yaml": strings.Join([]string{
			"ns3: under-test",
			"ns4: router-test",
		}, "\n") + "\n",
	}
}

// TestInspect_ExternalDNS_UniquenessGate is the Task 1 regression test. With a
// Namer that collides go/latency → "man" and under/router → "number" at probe 0,
// the NAIVE assembly would produce two pairs of identical assembled fakes
// ("man-test" twice, "number-test" twice) — a bijection collision inside a
// single proposal. The post-assembly uniqueness gate must resolve these so that
// every assembled fake in the proposal is DISTINCT, and specifically the two
// reported pairs must not collide.
func TestInspect_ExternalDNS_UniquenessGate(t *testing.T) {
	eng := newInspectTestEngine(t, "external-dns-secret")
	repo := buildFixtureRepo(t, externalDNSFixtureFiles())

	p, err := Inspect(context.Background(), repo, eng, Options{
		Namer:      collidingNamer{},
		IncludeLow: true,
	})
	require.NoError(t, err)
	require.NotNil(t, p)

	// Collect every assembled fake across the whole proposal, mapped from value.
	fakeByValue := map[string]string{}
	seen := map[string][]string{} // fake → list of source values
	for _, ent := range p.Entities {
		for _, c := range ent.Candidates {
			fakeByValue[c.Value] = c.Suggestion.Fake
			seen[c.Suggestion.Fake] = append(seen[c.Suggestion.Fake], c.Value)
		}
	}

	// All four roots must be present.
	for _, v := range []string{"go-test", "latency-test", "under-test", "router-test"} {
		require.Contains(t, fakeByValue, v, "fixture value %q must appear in the proposal", v)
	}

	// PRIMARY ASSERTION: every assembled fake in the proposal is DISTINCT.
	for fake, sources := range seen {
		assert.Lenf(t, sources, 1,
			"assembled fake %q must map from exactly ONE real value, but maps from %v "+
				"(in-proposal bijection collision — the uniqueness gate failed)", fake, sources)
	}

	// SPECIFIC ASSERTION: the two reported colliding pairs must NOT collide.
	assert.NotEqual(t, fakeByValue["go-test"], fakeByValue["latency-test"],
		"go-test and latency-test must NOT assemble to the same fake (was both 'man-test')")
	assert.NotEqual(t, fakeByValue["under-test"], fakeByValue["router-test"],
		"under-test and router-test must NOT assemble to the same fake (was both 'number-test')")

	// The `-test` convention suffix must be preserved on every assembled fake
	// (the gate only varies the distinctive root, not the env suffix).
	for v, fake := range fakeByValue {
		assert.Truef(t, strings.HasSuffix(fake, "-test"),
			"assembled fake %q for value %q must preserve the -test env suffix", fake, v)
	}
}

// TestInspect_ExternalDNS_UniquenessGate_Deterministic verifies the gate's
// collision resolution is stable: two runs with the same secret + fixture +
// Namer produce byte-identical assembled fakes.
func TestInspect_ExternalDNS_UniquenessGate_Deterministic(t *testing.T) {
	eng1 := newInspectTestEngine(t, "external-dns-determ")
	eng2 := newInspectTestEngine(t, "external-dns-determ")
	repo := buildFixtureRepo(t, externalDNSFixtureFiles())

	run := func(eng *engine.Engine) map[string]string {
		p, err := Inspect(context.Background(), repo, eng, Options{
			Namer:      collidingNamer{},
			IncludeLow: true,
		})
		require.NoError(t, err)
		out := map[string]string{}
		for _, ent := range p.Entities {
			for _, c := range ent.Candidates {
				out[c.Value] = c.Suggestion.Fake
			}
		}
		return out
	}

	a := run(eng1)
	b := run(eng2)
	assert.Equal(t, a, b, "the uniqueness gate must resolve collisions deterministically")
}
