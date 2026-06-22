package inspect

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// =============================================================================
// Task 4 — IgnoreGlobs matcher unit tests
// =============================================================================

// TestIgnoreGlob_Match exercises the `**`-aware matcher across basename-vs-path,
// globstar, character-class, and edge-case patterns.
func TestIgnoreGlob_Match(t *testing.T) {
	cases := []struct {
		name    string
		pattern string
		path    string
		want    bool
	}{
		// --- basename matching (pattern has no '/') ---
		{"basename literal", "Dockerfile", "Dockerfile", true},
		{"basename literal nested", "Dockerfile", "build/Dockerfile", true},
		{"basename star prefix", "Dockerfile*", "build/Dockerfile.prod", true},
		{"basename star suffix", "*.pb.go", "api/v1/types.pb.go", true},
		{"basename star suffix root", "*.pb.go", "types.pb.go", true},
		{"basename no match", "*.pb.go", "api/v1/types.go", false},
		{"basename star not crossing slash", "*.lock", "a/b/go.lock", true},

		// --- full-path matching (pattern has '/') ---
		{"path prefix subtree", "vendor/**", "vendor/x", true},
		{"path prefix subtree deep", "vendor/**", "vendor/a/b/c.go", true},
		{"path prefix not matched outside", "vendor/**", "pkg/vendor/x", false},
		{"path exact", "go.mod", "go.mod", true}, // no slash → basename, still matches
		{"path nested exact", "cmd/main.go", "cmd/main.go", true},
		{"path nested no match", "cmd/main.go", "cmd/other.go", false},

		// --- globstar variants ---
		{"globstar suffix anywhere", "**/*.lock", "go.lock", true},
		{"globstar suffix nested", "**/*.lock", "a/b/go.lock", true},
		{"globstar middle", "third_party/**/BUILD", "third_party/a/b/BUILD", true},
		{"globstar middle zero segments", "third_party/**/BUILD", "third_party/BUILD", true},
		{"globstar middle no match", "third_party/**/BUILD", "third_party/a/b/OTHER", false},
		{"leading globstar dir", "**/vendor/**", "pkg/vendor/x", true},
		{"double globstar collapse", "a/**/**/b", "a/x/y/b", true},

		// --- character class ---
		{"char class", "file-[0-9].txt", "file-3.txt", true},
		{"char class no match", "file-[0-9].txt", "file-a.txt", false},

		// --- edge cases ---
		{"leading slash anchored", "/vendor/**", "vendor/x", true},
		{"leading dotslash", "./vendor/**", "vendor/x", true},
		{"blank pattern matches nothing", "", "anything", false},
		{"whitespace pattern matches nothing", "   ", "anything", false},
		{"star does not cross slash in path seg", "api/*.go", "api/v1/types.go", false},
		{"star matches single seg", "api/*.go", "api/types.go", true},
		{"trailing globstar matches dir itself empty tail", "vendor/**", "vendor", false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := matchIgnoreGlob(tc.pattern, tc.path)
			assert.Equalf(t, tc.want, got,
				"matchIgnoreGlob(%q, %q)", tc.pattern, tc.path)
		})
	}
}

// TestIgnoreGlob_AnyMatch verifies matchesAnyIgnoreGlob ORs across patterns and
// that a nil/empty set never matches (back-compat: no filtering).
func TestIgnoreGlob_AnyMatch(t *testing.T) {
	globs := []string{"vendor/**", "**/*.lock", "Dockerfile*"}

	assert.True(t, matchesAnyIgnoreGlob("vendor/a/b.go", globs))
	assert.True(t, matchesAnyIgnoreGlob("a/b/go.lock", globs))
	assert.True(t, matchesAnyIgnoreGlob("build/Dockerfile.prod", globs))
	assert.False(t, matchesAnyIgnoreGlob("cmd/main.go", globs))

	// Empty / nil globs disable filtering entirely.
	assert.False(t, matchesAnyIgnoreGlob("vendor/a/b.go", nil))
	assert.False(t, matchesAnyIgnoreGlob("vendor/a/b.go", []string{}))
}

// =============================================================================
// Task 4 — extractOccurrences-level skip test
// =============================================================================

// TestExtract_IgnoreGlobsSkipsFiles proves that a file matching an ignore glob
// is skipped (contributes zero occurrences) while a non-matching file is still
// scanned. The ignored file and the scanned file BOTH contain detectable infra
// identifiers, so the only reason the ignored file yields nothing is the glob.
func TestExtract_IgnoreGlobsSkipsFiles(t *testing.T) {
	eng := newTestEngine(t)
	repo := buildFixtureRepo(t, map[string]string{
		// This file should be SKIPPED by the "vendor/**" glob.
		"vendor/dep/config.yaml": "endpoint: vendored.prod.company.internal\n",
		// This lockfile should be SKIPPED by the "**/*.lock" glob.
		"deps/go.lock": "host: locked.prod.company.internal\n",
		// This Dockerfile should be SKIPPED by the basename "Dockerfile*" glob.
		"build/Dockerfile.prod": "ns: docker-build-prod\n",
		// This file should be SCANNED (matches no glob).
		"k8s/app.yaml": "namespace: payment-service-prod\n",
	})

	globs := []string{"vendor/**", "**/*.lock", "Dockerfile*"}

	occs, err := extractOccurrences(context.Background(), repo, eng, globs)
	require.NoError(t, err)

	// Build the set of files that contributed occurrences.
	files := map[string]bool{}
	values := map[string]bool{}
	for _, o := range occs {
		files[o.File] = true
		values[o.Value] = true
	}

	// Ignored files must contribute nothing.
	assert.Falsef(t, files["vendor/dep/config.yaml"],
		"vendor/** file must be skipped")
	assert.Falsef(t, files["deps/go.lock"],
		"**/*.lock file must be skipped")
	assert.Falsef(t, files["build/Dockerfile.prod"],
		"Dockerfile* file must be skipped")

	// The non-ignored file must still be scanned.
	assert.Truef(t, files["k8s/app.yaml"],
		"non-ignored k8s/app.yaml must still be scanned")
	assert.Truef(t, values["payment-service-prod"],
		"detectable value from the scanned file must be present")

	// None of the ignored values may leak in.
	assert.Falsef(t, values["vendored.prod.company.internal"], "ignored vendor value must not appear")
	assert.Falsef(t, values["locked.prod.company.internal"], "ignored lock value must not appear")
	assert.Falsef(t, values["docker-build-prod"], "ignored Dockerfile value must not appear")
}

// TestExtract_NoIgnoreGlobsBackCompat asserts that passing nil ignoreGlobs is
// full back-compat: every file is scanned exactly as before.
func TestExtract_NoIgnoreGlobsBackCompat(t *testing.T) {
	eng := newTestEngine(t)
	repo := buildFixtureRepo(t, map[string]string{
		"vendor/dep/config.yaml": "endpoint: vendored.prod.company.internal\n",
		"k8s/app.yaml":           "namespace: payment-service-prod\n",
	})

	occs, err := extractOccurrences(context.Background(), repo, eng, nil)
	require.NoError(t, err)

	files := map[string]bool{}
	for _, o := range occs {
		files[o.File] = true
	}
	assert.Truef(t, files["vendor/dep/config.yaml"],
		"with nil globs the vendor file must be scanned (back-compat)")
	assert.Truef(t, files["k8s/app.yaml"],
		"with nil globs the k8s file must be scanned")
}
