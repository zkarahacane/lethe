// Package mapping_test provides black-box tests for the mapping package.
// Per CLAUDE.md: black-box tests use the _test package suffix.
package mapping_test

import (
	"os"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zkarahacane/lethe/internal/mapping"
)

// openTestStore opens a BoltStore at a temp path and registers cleanup.
func openTestStore(t *testing.T) *mapping.BoltStore {
	t.Helper()
	path := t.TempDir() + "/test.db"
	store, err := mapping.Open(path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	return store
}

// TestPutAndGet verifies that a Put entry can be retrieved with Get,
// and that GetReverse also works for the same entry.
func TestPutAndGet(t *testing.T) {
	store := openTestStore(t)

	err := store.Put("app.prod.company.internal", "atlas.north.horizon.local", mapping.CategoryFQDN)
	require.NoError(t, err)

	fake, found, err := store.Get("app.prod.company.internal")
	require.NoError(t, err)
	assert.True(t, found)
	assert.Equal(t, "atlas.north.horizon.local", fake)

	// GetReverse should also work
	original, found, err := store.GetReverse("atlas.north.horizon.local")
	require.NoError(t, err)
	assert.True(t, found)
	assert.Equal(t, "app.prod.company.internal", original)
}

// TestPersistence verifies that mappings survive a store close and reopen (MAP-01).
// This is the core persistence guarantee — bbolt is file-backed and ACID.
func TestPersistence(t *testing.T) {
	dir := t.TempDir()
	path := dir + "/persistence.db"

	// First session: write and close
	store, err := mapping.Open(path)
	require.NoError(t, err)
	err = store.Put("app.prod.company.internal", "atlas.north.horizon.local", mapping.CategoryFQDN)
	require.NoError(t, err)
	require.NoError(t, store.Close())

	// Second session: reopen and read — must find the entry persisted
	store2, err := mapping.Open(path)
	require.NoError(t, err)
	defer func() { _ = store2.Close() }()

	fake, found, err := store2.Get("app.prod.company.internal")
	require.NoError(t, err)
	assert.True(t, found, "entry must be found after store close and reopen")
	assert.Equal(t, "atlas.north.horizon.local", fake)
}

// TestDeterminism verifies that putting the same original→fake pair twice is idempotent (MAP-02).
// The second Put must succeed (not return a bijection violation), and Get must return
// the same fake value both times.
func TestDeterminism(t *testing.T) {
	store := openTestStore(t)

	// Put the same pair twice — second must be idempotent (same original+fake = OK)
	err := store.Put("payment-service-prod", "river-cascade-prod", mapping.CategoryNamespace)
	require.NoError(t, err)

	err = store.Put("payment-service-prod", "river-cascade-prod", mapping.CategoryNamespace)
	require.NoError(t, err, "identical Put must be idempotent")

	fake, found, err := store.Get("payment-service-prod")
	require.NoError(t, err)
	assert.True(t, found)
	assert.Equal(t, "river-cascade-prod", fake)
}

// TestBijectionViolationRejected verifies Put rejects a fake already mapped to
// a different original — preventing ambiguous deanonymization (ENG-04, T-01-03).
func TestBijectionViolationRejected(t *testing.T) {
	store := openTestStore(t)

	// First mapping: original-1 → fake-value
	err := store.Put("original-1", "fake-value", mapping.CategoryFQDN)
	require.NoError(t, err)

	// Second mapping: original-2 → same fake-value — must fail
	err = store.Put("original-2", "fake-value", mapping.CategoryFQDN)
	assert.Error(t, err, "bijection violation must return an error")
	assert.Contains(t, err.Error(), "bijection violation",
		"error message must contain 'bijection violation'")
}

// TestBijection_AcrossCategories verifies Put rejects a fake collision when
// the existing mapping lives in a DIFFERENT category bucket (ENG-04, T-01-03).
// The bijection invariant is global across all categories — a fake produced
// by one detector must never collide with a fake produced by another.
func TestBijection_AcrossCategories(t *testing.T) {
	store := openTestStore(t)

	require.NoError(t, store.Put("original-1", "shared-fake", mapping.CategoryFQDN))

	err := store.Put("original-2", "shared-fake", mapping.CategoryHostname)
	require.Error(t, err, "cross-category fake collision must be rejected")
	assert.Contains(t, err.Error(), "bijection violation",
		"error message must contain 'bijection violation'")
}

// TestConcurrentRead verifies 100 concurrent goroutines can read without data race (MAP-03).
// Run with: go test -race ./internal/mapping/... -run TestConcurrentRead
func TestConcurrentRead(t *testing.T) {
	store := openTestStore(t)

	// Seed one entry before concurrent reads
	require.NoError(t, store.Put("10.1.2.3", "10.5.6.7", mapping.CategoryIPv4))

	var wg sync.WaitGroup
	for i := 0; i < 100; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			fake, found, err := store.Get("10.1.2.3")
			// No assertions in goroutines — just verify no panic/race
			_ = fake
			_ = found
			_ = err
		}()
	}
	wg.Wait()
}

// TestConcurrentReadWrite verifies 50 concurrent readers and 50 writers
// produce no panic, no data race, and no write error (MAP-03 extended).
//
// Write errors are captured into a slice guarded by a mutex and asserted
// against in the main goroutine after wg.Wait — silently dropping them
// would let a regression that makes Put intermittently fail under
// contention slip past the test.
func TestConcurrentReadWrite(t *testing.T) {
	store := openTestStore(t)

	// Seed an initial entry
	require.NoError(t, store.Put("10.0.0.1", "10.9.9.1", mapping.CategoryIPv4))

	var (
		wg          sync.WaitGroup
		writeErrs   []error
		writeErrsMu sync.Mutex
	)

	// 50 readers
	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _, _ = store.Get("10.0.0.1")
		}()
	}

	// 50 writers (each writes a unique entry to avoid bijection conflicts)
	for i := 0; i < 50; i++ {
		wg.Add(1)
		idx := i
		go func() {
			defer wg.Done()
			orig := "10.1.0." + itoa(idx)
			fake := "10.2.0." + itoa(idx)
			if err := store.Put(orig, fake, mapping.CategoryIPv4); err != nil {
				writeErrsMu.Lock()
				writeErrs = append(writeErrs, err)
				writeErrsMu.Unlock()
			}
		}()
	}

	wg.Wait()
	require.Empty(t, writeErrs, "concurrent writes must not error: %v", writeErrs)
}

// TestListAndExport verifies that List() returns all entries with correct categories,
// and Export() returns a map keyed by original (D-10).
func TestListAndExport(t *testing.T) {
	store := openTestStore(t)

	// Put entries in multiple categories
	require.NoError(t, store.Put("app.prod.internal", "atlas.ridge.internal", mapping.CategoryFQDN))
	require.NoError(t, store.Put("10.1.2.3", "10.5.6.7", mapping.CategoryIPv4))
	require.NoError(t, store.Put("auth-svc-prod", "river-cascade-prod", mapping.CategoryNamespace))
	require.NoError(t, store.Put("worker-node-01.dc1", "maple-leaf-07.zone4", mapping.CategoryHostname))

	// Verify List()
	entries, err := store.List()
	require.NoError(t, err)
	assert.Len(t, entries, 4, "List must return all 4 entries")

	// Verify each entry has a non-empty category
	for _, e := range entries {
		assert.NotEmpty(t, string(e.Category))
		assert.NotEmpty(t, e.Original)
		assert.NotEmpty(t, e.Fake)
	}

	// Verify Export() is keyed by original
	exported, err := store.Export()
	require.NoError(t, err)
	assert.Len(t, exported, 4)

	entry, ok := exported["app.prod.internal"]
	assert.True(t, ok, "exported map must contain 'app.prod.internal' key")
	assert.Equal(t, "atlas.ridge.internal", entry.Fake)
	assert.Equal(t, mapping.CategoryFQDN, entry.Category)

	entry2, ok := exported["10.1.2.3"]
	assert.True(t, ok)
	assert.Equal(t, "10.5.6.7", entry2.Fake)
	assert.Equal(t, mapping.CategoryIPv4, entry2.Category)
}

// TestGetNonexistent verifies that Get returns found=false and err=nil
// for a key that was never Put.
func TestGetNonexistent(t *testing.T) {
	store := openTestStore(t)

	fake, found, err := store.Get("never-put.internal")
	require.NoError(t, err)
	assert.False(t, found)
	assert.Empty(t, fake)
}

// TestCloseIsIdempotent verifies that calling Close twice on the same BoltStore
// is a no-op on the second call (returns nil). This lets callers safely
// combine `defer _ = store.Close()` with an explicit Close() without the
// second call leaking bbolt's "database not open" error wrapped as a real
// failure.
func TestCloseIsIdempotent(t *testing.T) {
	dir := t.TempDir()
	path := dir + "/idempotent-close.db"

	store, err := mapping.Open(path)
	require.NoError(t, err)

	require.NoError(t, store.Close(), "first Close must succeed")
	require.NoError(t, store.Close(), "second Close must be a no-op returning nil")
	require.NoError(t, store.Close(), "third Close must also be a no-op")
}

// TestOpenFileMode verifies that the bbolt file is created with mode 0600,
// restricting access to the owner only (T-01-02: information disclosure mitigation).
func TestOpenFileMode(t *testing.T) {
	dir := t.TempDir()
	path := dir + "/mode-check.db"

	store, err := mapping.Open(path)
	require.NoError(t, err)
	defer func() { _ = store.Close() }()

	info, err := os.Stat(path)
	require.NoError(t, err)

	// Mode 0600 = owner read+write, no group or other permissions
	perm := info.Mode().Perm()
	assert.Equal(t, os.FileMode(0600), perm,
		"bbolt file must have mode 0600 to prevent information disclosure")
}

// itoa converts an int to its decimal string representation.
// Used in TestConcurrentReadWrite for unique IP generation.
func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	buf := make([]byte, 0, 3)
	for n > 0 {
		buf = append([]byte{byte('0' + n%10)}, buf...)
		n /= 10
	}
	return string(buf)
}
