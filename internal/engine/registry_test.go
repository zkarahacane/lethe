package engine

import (
	"fmt"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zkarahacane/lethe/internal/types"
)

// p9RegMemStore is a minimal in-memory Store used by the registry unit tests so
// they exercise the registry wiring without a database. It is tenant-agnostic
// on its own — tenant isolation in these tests comes from the registry handing
// each tenant a SEPARATE p9RegMemStore instance (one per newStore call) plus a
// distinct derived secret.
type p9RegMemStore struct {
	mu      sync.Mutex
	fwd     map[string]types.Entry // original -> entry
	rev     map[string]string      // fake -> original
	closed  bool
	closeFn func() // optional hook to observe Close
}

func newP9RegMemStore() *p9RegMemStore {
	return &p9RegMemStore{
		fwd: make(map[string]types.Entry),
		rev: make(map[string]string),
	}
}

func (m *p9RegMemStore) Get(original string) (string, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	e, ok := m.fwd[original]
	if !ok {
		return "", false, nil
	}
	return e.Fake, true, nil
}

func (m *p9RegMemStore) GetReverse(fake string) (string, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	o, ok := m.rev[fake]
	return o, ok, nil
}

func (m *p9RegMemStore) Put(original, fake string, cat types.Category) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if owner, ok := m.rev[fake]; ok && owner != original {
		return fmt.Errorf("mapping: bijection violation: fake %q already maps to %q", fake, owner)
	}
	m.fwd[original] = types.Entry{Original: original, Fake: fake, Category: cat}
	m.rev[fake] = original
	return nil
}

func (m *p9RegMemStore) List() ([]types.Entry, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]types.Entry, 0, len(m.fwd))
	for _, e := range m.fwd {
		out = append(out, e)
	}
	return out, nil
}

func (m *p9RegMemStore) Export() (map[string]types.Entry, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make(map[string]types.Entry, len(m.fwd))
	for k, v := range m.fwd {
		out[k] = v
	}
	return out, nil
}

func (m *p9RegMemStore) Close() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.closed = true
	if m.closeFn != nil {
		m.closeFn()
	}
	return nil
}

// TestNewRegistry_Validation — empty master and nil factory are rejected.
func TestNewRegistry_Validation(t *testing.T) {
	factory := func(string) (Store, error) { return newP9RegMemStore(), nil }

	_, err := NewRegistry(nil, PatternSet{}, factory)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "master secret must not be empty")

	_, err = NewRegistry([]byte("m"), PatternSet{}, nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "newStore factory must not be nil")

	_, err = NewRegistry([]byte("m"), PatternSet{}, factory)
	require.NoError(t, err)
}

// TestRegistry_CachesPerTenant — repeated For(tenant) returns the SAME *Engine
// pointer, and the factory is invoked exactly once per tenant.
func TestRegistry_CachesPerTenant(t *testing.T) {
	var calls int
	factory := func(string) (Store, error) {
		calls++
		return newP9RegMemStore(), nil
	}
	reg, err := NewRegistry([]byte("master"), PatternSet{}, factory)
	require.NoError(t, err)

	e1, err := reg.For("acme")
	require.NoError(t, err)
	e2, err := reg.For("acme")
	require.NoError(t, err)

	assert.Same(t, e1, e2, "repeated For(same tenant) must return the identical *Engine")
	assert.Equal(t, 1, calls, "store factory must be invoked once per tenant")
}

// TestRegistry_DistinctEnginesPerTenant — different tenants get different
// engines, and (because their secrets are derived distinctly) the same original
// derives a different generation seed per tenant.
//
// Phase 26: Anonymize is a pure store-driven sweep and no longer mints, so the
// per-tenant secret no longer shows up in clone output (the clone applies the
// per-tenant frozen table verbatim). The secret's discriminating role moved to
// *generation* (freeze time), exposed via SeedForRoot — so the per-tenant
// distinctness is asserted there.
func TestRegistry_DistinctEnginesPerTenant(t *testing.T) {
	factory := func(string) (Store, error) { return newP9RegMemStore(), nil }
	reg, err := NewRegistry([]byte("master"), PatternSet{}, factory)
	require.NoError(t, err)

	acme, err := reg.For("acme")
	require.NoError(t, err)
	globex, err := reg.For("globex")
	require.NoError(t, err)

	assert.NotSame(t, acme, globex, "distinct tenants must get distinct engines")

	const root = "app.prod.company.internal"
	assert.NotEqual(t, acme.SeedForRoot(root), globex.SeedForRoot(root),
		"same root under two tenants must derive different generation seeds (distinct per-tenant secrets)")
}

// TestRegistry_FactoryError — a store-factory failure is wrapped and nothing is
// cached, so a later For for the same tenant can retry.
func TestRegistry_FactoryError(t *testing.T) {
	var fail = true
	factory := func(string) (Store, error) {
		if fail {
			return nil, fmt.Errorf("boom")
		}
		return newP9RegMemStore(), nil
	}
	reg, err := NewRegistry([]byte("master"), PatternSet{}, factory)
	require.NoError(t, err)

	_, err = reg.For("acme")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "boom")

	fail = false
	eng, err := reg.For("acme")
	require.NoError(t, err, "retry after transient factory failure must succeed")
	require.NotNil(t, eng)
}

// TestRegistry_CloseSweepsStores — Close closes every cached engine's store and
// clears the cache so a subsequent For rebuilds.
func TestRegistry_CloseSweepsStores(t *testing.T) {
	var closed int
	var mu sync.Mutex
	factory := func(string) (Store, error) {
		s := newP9RegMemStore()
		s.closeFn = func() {
			mu.Lock()
			closed++
			mu.Unlock()
		}
		return s, nil
	}
	reg, err := NewRegistry([]byte("master"), PatternSet{}, factory)
	require.NoError(t, err)

	_, err = reg.For("acme")
	require.NoError(t, err)
	_, err = reg.For("globex")
	require.NoError(t, err)

	require.NoError(t, reg.Close())
	mu.Lock()
	assert.Equal(t, 2, closed, "Close must close every cached engine's store")
	mu.Unlock()

	// After Close the cache is cleared: For rebuilds (new store created).
	_, err = reg.For("acme")
	require.NoError(t, err)
}

// TestRegistry_ConcurrentForSameTenant — racing For(tenant) for a brand-new
// tenant must build exactly one engine (single-flight under the mutex).
func TestRegistry_ConcurrentForSameTenant(t *testing.T) {
	var calls int
	var mu sync.Mutex
	factory := func(string) (Store, error) {
		mu.Lock()
		calls++
		mu.Unlock()
		return newP9RegMemStore(), nil
	}
	reg, err := NewRegistry([]byte("master"), PatternSet{}, factory)
	require.NoError(t, err)

	var wg sync.WaitGroup
	engines := make([]*Engine, 50)
	for i := 0; i < 50; i++ {
		wg.Add(1)
		idx := i
		go func() {
			defer wg.Done()
			e, ferr := reg.For("acme")
			require.NoError(t, ferr)
			engines[idx] = e
		}()
	}
	wg.Wait()

	mu.Lock()
	assert.Equal(t, 1, calls, "concurrent For(same new tenant) must build exactly one store")
	mu.Unlock()
	for i := 1; i < 50; i++ {
		assert.Same(t, engines[0], engines[i], "all racers must observe the same engine")
	}
}
