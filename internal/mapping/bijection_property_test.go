// Package mapping_test — V-3 bijection property test against PostgresStore.
//
// This file ships ONE rapid-driven property test:
//
//	For any rapid-generated sequence of up to 50 (category, original, fake)
//	Puts — including deliberate collisions — the surviving rows after the
//	loop MUST satisfy the bijection invariant globally across categories:
//	  ∀ rows r1, r2: r1.fake == r2.fake ⇒ r1.original == r2.original
//
// The test opens a single PostgresStore at the outer test level (so the
// schema bootstrap + 5s ping happen once, not 100 times across rapid
// iterations) and TRUNCATEs the mappings table at the start of every
// iteration body. A parallel map[fake]original maintained alongside the
// Put loop captures the expected "accepted" set; the test cross-checks
// each Put result against the SQL layer's actual response, and a final
// List() scan locks the invariant against the worst-case "constraint
// silently accepted a collision" regression.
//
// Skip-gate: the outer test calls skipIfNoPostgres. On a contributor
// laptop without Docker (or TestMain container boot failure), the test
// reports SKIP and the suite stays green.
//
// V-6 (error-shape) lives in postgres_test.go — straight-line assertion,
// not a property. This file is V-3 only.
//
// Helper note: openTestPostgresStore takes *testing.T and the
// require.* surface expects rapidRequire (Errorf + FailNow). Because
// *rapid.T does not implement testing.TB.Attr (added in Go 1.24+) but
// does implement rapidRequire, the property body uses rapidRequire to
// drive truncateMappings + require/assert calls inside the rapid.Check
// closure, while the outer-scope store open uses *testing.T directly.
package mapping_test

import (
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"pgregory.net/rapid"

	"github.com/zkarahacane/lethe/internal/mapping"
)

// TestPostgresStore_BijectionProperty — V-3: rapid-generated property
// test for the cross-category bijection invariant.
//
// Defense-in-depth: this property fires against the SQL UNIQUE INDEX
// (postgres.go:85-86), not just against PostgresStore.Put's pgconn.PgError
// translation logic. If a future refactor swaps the unique constraint
// for a tx-level reverse-scan (or worse, removes it), this test fails
// because the bijection invariant breaks at the storage layer — same
// Phase 1 CR-01 discipline applied to the Postgres backend.
//
// Per-iteration TRUNCATE: without it, accumulated rows from prior rapid
// iterations would silently shape the input distribution toward
// collisions and would also mask a property violation introduced
// mid-suite (T-02.1-11).
func TestPostgresStore_BijectionProperty(t *testing.T) {
	// Outer skip-gate AND outer store open: rapid.Check would otherwise
	// pay the 5s NewPostgresStore ping per iteration ×100 = 500s.
	store := openTestPostgresStore(t)
	dsn := os.Getenv("LETHE_TEST_POSTGRES_DSN")
	require.NotEmpty(t, dsn, "openTestPostgresStore should have skipped if DSN is empty")

	rapid.Check(t, func(rt *rapid.T) {
		// Fresh state per iteration via TRUNCATE — same effect as a fresh
		// store, but at single-digit-ms cost.
		truncateMappings(rt, dsn)

		n := rapid.IntRange(1, 50).Draw(rt, "n_puts")
		cats := []mapping.Category{
			mapping.CategoryFQDN,
			mapping.CategoryIPv4,
			mapping.CategoryNamespace,
			mapping.CategoryHostname,
		}

		// accepted maps fake → original for rows that should have landed
		// in the table. Cross-checked against Put's actual response on
		// each step and against List() at the end.
		accepted := map[string]string{}

		for i := 0; i < n; i++ {
			cat := cats[rapid.IntRange(0, len(cats)-1).Draw(rt, "cat")]
			original := rapid.StringMatching(`[a-z][a-z0-9-]{0,20}`).Draw(rt, "original")
			fake := rapid.StringMatching(`[a-z][a-z0-9-]{0,20}`).Draw(rt, "fake")

			err := store.Put(original, fake, cat)

			// Case A: fake already maps to a DIFFERENT original — Put
			// MUST error AND the error MUST contain "bijection violation"
			// (substring contract — same as bolt_test.go assertions).
			if existing, ok := accepted[fake]; ok && existing != original {
				require.Error(rt, err,
					"fake reuse with a different original must fail (fake=%q new_orig=%q existing_orig=%q)",
					fake, original, existing)
				assert.Contains(rt, err.Error(), "bijection violation",
					"rejection error must include 'bijection violation' substring")
				continue
			}

			// Case B: no prior accepted mapping with this fake, OR a
			// prior accepted mapping with the SAME original (idempotent
			// replay) — Put may succeed; if it does, record the mapping
			// for future cross-checks.
			//
			// Note: Put may also legitimately fail for the
			// "same-(category, original) re-Put with a different fake"
			// case, which fires the ON CONFLICT WHERE → ErrNoRows path
			// (postgres.go:267-272). We don't track per-(cat, original)
			// state here because the property under test is the
			// fake-uniqueness invariant; an error on that path is also
			// acceptable, just no positive accounting needed.
			if err == nil {
				accepted[fake] = original
			}
		}

		// Final invariant scan: walk every persisted row and assert that
		// no two rows share a fake with different originals. Pure SQL
		// truth — even if the in-loop bookkeeping above missed a row,
		// the storage layer's response is the source of truth.
		entries, err := store.List()
		require.NoError(rt, err, "List() must succeed at end of iteration")

		seen := map[string]string{}
		for _, e := range entries {
			if prev, ok := seen[e.Fake]; ok {
				require.Equal(rt, prev, e.Original,
					"bijection invariant broken: fake %q maps to both %q and %q",
					e.Fake, prev, e.Original)
			}
			seen[e.Fake] = e.Original
		}
	})
}
