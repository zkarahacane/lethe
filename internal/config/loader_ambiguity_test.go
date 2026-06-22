// loader_ambiguity_test.go covers the foo vs foo.git ambiguity check
// added to config.LoadAndInject in Plan 03-01 (D-04). The check fires
// inside the existing duplicate-path loop and rejects the degenerate
// case where both forms appear because the gateway's routing layer
// (Phase 3) tolerates a trailing `.git` and would otherwise resolve to
// two different RepoEntries for the same inbound URL.
//
// Test surface:
//   - both orderings ([foo, foo.git] and [foo.git, foo]) rejected.
//   - the error message contains the literal token "ambiguous" plus
//     both path strings so operators can grep shipped logs for the
//     conflict pair.
//   - single-form configs ([foo] or [foo.git] alone) succeed — no
//     false positives.
//   - differing path prefixes (org/foo vs team/foo.git) succeed —
//     they don't collide.
//   - the ambiguity error fires BEFORE injectOverrides so a malformed
//     repos.yaml never partially mutates the mapping store (D-04
//     fail-closed before side effects).
package config_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zkarahacane/lethe/internal/config"
	"github.com/zkarahacane/lethe/internal/engine"
)

// countingPutStore is a minimal engine.Store stub used to assert that
// no forced-override Put call occurs when the loader rejects the input.
// It records the number of Put invocations under an atomic counter and
// returns nil for every operation (no real persistence). Only Put and
// the no-op methods required to satisfy engine.Store are implemented.
type countingPutStore struct {
	puts int
}

func (s *countingPutStore) Get(string) (string, bool, error)         { return "", false, nil }
func (s *countingPutStore) GetReverse(string) (string, bool, error)  { return "", false, nil }
func (s *countingPutStore) Put(_, _ string, _ engine.Category) error { s.puts++; return nil }
func (s *countingPutStore) List() ([]engine.Entry, error)            { return nil, nil }
func (s *countingPutStore) Export() (map[string]engine.Entry, error) { return nil, nil }
func (s *countingPutStore) Close() error                             { return nil }

// TestLoadAndInject_RejectsAmbiguousFooAndFooGit covers both orderings
// (foo then foo.git, and foo.git then foo) — the check must be
// symmetric. Error message must contain "ambiguous" and both paths.
func TestLoadAndInject_RejectsAmbiguousFooAndFooGit(t *testing.T) {
	cases := []struct {
		name string
		yaml string
	}{
		{
			name: "bare-form first, dot-git second",
			yaml: `
repos:
  - path: foo
    upstream: https://git.acme.com/a.git
  - path: foo.git
    upstream: https://git.acme.com/b.git
`,
		},
		{
			name: "dot-git first, bare-form second",
			yaml: `
repos:
  - path: foo.git
    upstream: https://git.acme.com/a.git
  - path: foo
    upstream: https://git.acme.com/b.git
`,
		},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			dir := writeConfigFiles(t, map[string]string{"repos.yaml": tc.yaml})
			store := freshStore(t)
			_, err := config.LoadAndInject(dir, store)
			require.Error(t, err)
			assert.Contains(t, err.Error(), "ambiguous", "error must contain 'ambiguous' so grep on shipped logs surfaces the conflict")
			assert.Contains(t, err.Error(), "foo", "error must name the bare-form path")
			assert.Contains(t, err.Error(), "foo.git", "error must name the dot-git path")
		})
	}
}

// TestLoadAndInject_AllowsOnlyFooGit verifies behaviour 2: a single
// `foo.git` entry succeeds — the ambiguity rule never fires for a
// well-formed single-path repos.yaml.
func TestLoadAndInject_AllowsOnlyFooGit(t *testing.T) {
	dir := writeConfigFiles(t, map[string]string{
		"repos.yaml": `
repos:
  - path: foo.git
    upstream: https://git.acme.com/a.git
`,
	})
	store := freshStore(t)
	_, err := config.LoadAndInject(dir, store)
	require.NoError(t, err, "single foo.git entry must succeed")
}

// TestLoadAndInject_AllowsOnlyFoo verifies the symmetric case: a single
// `foo` (no .git suffix) entry succeeds.
func TestLoadAndInject_AllowsOnlyFoo(t *testing.T) {
	dir := writeConfigFiles(t, map[string]string{
		"repos.yaml": `
repos:
  - path: foo
    upstream: https://git.acme.com/a.git
`,
	})
	store := freshStore(t)
	_, err := config.LoadAndInject(dir, store)
	require.NoError(t, err, "single foo entry must succeed")
}

// TestLoadAndInject_AllowsDifferentPrefixes verifies that path prefix
// matters: org/foo and team/foo.git do NOT collide because the
// ambiguity rule compares full paths, not just the basename.
func TestLoadAndInject_AllowsDifferentPrefixes(t *testing.T) {
	dir := writeConfigFiles(t, map[string]string{
		"repos.yaml": `
repos:
  - path: org/foo
    upstream: https://git.acme.com/a.git
  - path: team/foo.git
    upstream: https://git.acme.com/b.git
`,
	})
	store := freshStore(t)
	_, err := config.LoadAndInject(dir, store)
	require.NoError(t, err, "different-prefix paths must NOT collide (org/foo vs team/foo.git)")
}

// TestLoadAndInject_AmbiguityFiresBeforePut uses a stub store that
// counts Put invocations. When the ambiguity error fires, the count
// must stay at 0 — a malformed repos.yaml MUST NOT partially mutate
// the mapping store.
func TestLoadAndInject_AmbiguityFiresBeforePut(t *testing.T) {
	dir := writeConfigFiles(t, map[string]string{
		// global.yaml carries an override; if loader reached injectOverrides,
		// the stub store would observe a Put call.
		"global.yaml": `
overrides:
  payment-service-prod: river-cascade-staging
`,
		"repos.yaml": `
repos:
  - path: foo
    upstream: https://git.acme.com/a.git
  - path: foo.git
    upstream: https://git.acme.com/b.git
`,
	})
	store := &countingPutStore{}
	_, err := config.LoadAndInject(dir, store)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "ambiguous")
	assert.Equal(t, 0, store.puts, "ambiguity error must fire BEFORE any store.Put — no partial mutation on rejection")
}
