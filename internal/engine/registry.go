// Package engine — registry.go provides a per-tenant cached engine registry.
//
// Multi-tenant model (Phase 9): one master secret, one Engine per tenant. The
// Registry lazily builds and caches a tenant's Engine on first use, binding it
// to (a) a per-tenant HKDF-derived secret (secret.go) and (b) a tenant-scoped
// Store produced by the injected newStore factory. In production newStore wraps
// PostgresStore.ForTenant; in tests it returns any tenant-scoped Store.
//
// The engine stays decoupled from internal/mapping: the Registry depends only
// on the consumer-defined Store interface and a factory closure, never on a
// concrete store type (CLAUDE.md "Interfaces defined by the consumer").
package engine

import (
	"fmt"
	"sync"
)

// Registry caches one *Engine per tenantID. It is safe for concurrent use:
// all access to the cache map is guarded by mu.
//
// Lifecycle: engines are built lazily by For and live until Close. The Registry
// does NOT own the underlying connection pool — that is owned by whatever
// produced the stores (e.g. the root PostgresStore from NewPostgresStore). The
// tenant-scoped Store views the factory returns have no-op Close methods, so
// Close here is a best-effort sweep that never tears down shared infrastructure.
type Registry struct {
	master   []byte
	patterns PatternSet
	newStore func(tenantID string) (Store, error)

	mu      sync.Mutex
	engines map[string]*Engine
	// stores remembers the Store each cached engine was built with so Close can
	// sweep them without reaching into Engine internals.
	stores map[string]Store

	// repoEngines caches per-repo engines built by ForRepo, keyed on the
	// composite repoEngineKey(tenantID, repoID) (Phase 17, D-03/D-04). It is
	// kept SEPARATE from engines so For's tenant-only keyspace is untouched and
	// the no-Phase-17 path stays byte-identical. The per-repo engines share the
	// per-tenant Store view (the mappings bijection has no repo dimension, D-06),
	// so the stores map remains keyed on tenantID alone.
	//
	// The cached VALUE carries the fingerprint of the PatternSet the engine was
	// built with so ForRepo can detect a config change and rebuild (the
	// config-staleness fix). The map stays bounded at one entry per (tenant,
	// repo): a config change REPLACES the entry, it does not accumulate a new
	// entry per config-version.
	repoEngines map[string]repoEngineEntry
}

// repoEngineEntry is a per-repo cache slot: the built engine plus the
// fingerprint of the PatternSet it was built with. ForRepo returns the cached
// eng only while fp still equals patternSetFingerprint(patterns); on a
// fingerprint mismatch it rebuilds and overwrites this entry in place.
type repoEngineEntry struct {
	eng *Engine
	fp  string
}

// repoEngineKey is the composite cache key for a per-repo engine. The NUL
// separator keeps the (tenantID, repoID) keyspace disjoint from For's
// tenant-only keys and prevents "a"+"bc" colliding with "ab"+"c".
func repoEngineKey(tenantID, repoID string) string {
	return tenantID + "\x00" + repoID
}

// NewRegistry constructs a Registry over a master secret, a shared PatternSet
// applied to every tenant engine, and a tenant-scoped store factory.
//
// Validation: master must not be empty (same gate as New / DeriveTenantSecret,
// D-08) and newStore must not be nil. The PatternSet is validated lazily by
// NewWithPatterns when each engine is first built, so a malformed PatternSet
// surfaces on the first For(tenant) call rather than here — keeping the failure
// at the point of use.
func NewRegistry(master []byte, patterns PatternSet, newStore func(tenantID string) (Store, error)) (*Registry, error) {
	if len(master) == 0 {
		return nil, fmt.Errorf("engine: registry master secret must not be empty")
	}
	if newStore == nil {
		return nil, fmt.Errorf("engine: registry newStore factory must not be nil")
	}
	return &Registry{
		master:      master,
		patterns:    patterns,
		newStore:    newStore,
		engines:     make(map[string]*Engine),
		stores:      make(map[string]Store),
		repoEngines: make(map[string]repoEngineEntry),
	}, nil
}

// For returns the cached Engine for tenantID, building and caching one on first
// use. Repeated calls for the same tenant return the identical *Engine pointer;
// distinct tenants get distinct engines bound to distinct derived secrets and
// distinct tenant-scoped stores.
//
// Build path: DeriveTenantSecret(master, tenantID) → newStore(tenantID) →
// NewWithPatterns(secret, store, patterns). A failure at any step returns the
// wrapped error and caches nothing, so a transient store-factory failure can be
// retried by a subsequent For call.
//
// Concurrency: a single mutex guards the whole build-and-cache so two
// goroutines racing For(tenant) for the SAME new tenant cannot both build an
// engine (which would also build two stores). The build runs under the lock;
// engine construction is a cheap in-memory regexp compile, so holding the lock
// across it is acceptable and keeps the once-per-tenant guarantee simple.
func (r *Registry) For(tenantID string) (*Engine, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	if eng, ok := r.engines[tenantID]; ok {
		return eng, nil
	}

	secret, err := DeriveTenantSecret(r.master, tenantID)
	if err != nil {
		return nil, fmt.Errorf("engine: registry for tenant: %w", err)
	}
	store, err := r.storeForLocked(tenantID)
	if err != nil {
		return nil, err
	}
	eng, err := NewWithPatterns(secret, store, r.patterns)
	if err != nil {
		return nil, fmt.Errorf("engine: registry build engine: %w", err)
	}

	r.engines[tenantID] = eng
	return eng, nil
}

// ForRepo returns the cached Engine for (tenantID, repoID), building one with
// the supplied per-repo-resolved PatternSet on first use (Phase 17, D-03/D-04).
//
// Cache contract (config-staleness fix): the cached engine is keyed on
// (tenant, repo) AND validated against a fingerprint of the PatternSet it was
// built with (patternSetFingerprint). Repeated calls for the same (tenant,
// repo) with the SAME PatternSet return the identical *Engine pointer (cache
// hit). A call with a DIFFERENT PatternSet — e.g. an operator changed the repo's
// or the org's mapping config (allowlist, disabled categories, custom terms,
// extra FQDN TLDs / namespace suffixes) via the mapping-config API — does NOT
// return the stale engine: the fingerprint mismatch triggers a fresh
// NewWithPatterns build that reflects the new config, and the entry is REPLACED
// (bounded at one engine per (tenant, repo); a config change replaces, it does
// not accumulate). Two repos in one tenant with different PatternSets still get
// DISTINCT engines under distinct composite keys, so one repo's toggle can never
// alter another repo's engine (T-17-03).
//
// The per-tenant Store view is SHARED with For(tenantID) and every other repo in
// the tenant — the mappings bijection has no repo dimension (D-06), so all
// per-repo engines read/write the same tenant-scoped store. Only the secret
// (per-tenant) and the PatternSet (per-repo) differ. A repo whose resolved
// PatternSet equals the tenant default therefore behaves IDENTICALLY to For
// (Alt B byte-identical), it merely gets its own cache entry. Rebuilding an
// engine over the SAME store is correct: the bijection lives in the store, so a
// rebuilt engine round-trips every previously-minted fake unchanged.
//
// The resolver lives in the wiring layer: the registry takes the already-
// resolved PatternSet as an argument and does not import mapcfg (consumer-defined
// interface rule).
func (r *Registry) ForRepo(tenantID, repoID string, patterns PatternSet) (*Engine, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	key := repoEngineKey(tenantID, repoID)
	fp := patternSetFingerprint(patterns)
	if cached, ok := r.repoEngines[key]; ok && cached.fp == fp {
		return cached.eng, nil
	}

	secret, err := DeriveTenantSecret(r.master, tenantID)
	if err != nil {
		return nil, fmt.Errorf("engine: registry for repo: %w", err)
	}
	// Share the per-tenant store view (D-06): the mappings bijection is keyed
	// per-tenant, never per-repo, so a value anonymized under one repo's engine
	// deanonymizes under any other in the same tenant. A rebuilt engine reuses
	// this same store, so the config change does not disturb the bijection.
	store, err := r.storeForLocked(tenantID)
	if err != nil {
		return nil, err
	}
	eng, err := NewWithPatterns(secret, store, patterns)
	if err != nil {
		return nil, fmt.Errorf("engine: registry build repo engine: %w", err)
	}

	r.repoEngines[key] = repoEngineEntry{eng: eng, fp: fp}
	return eng, nil
}

// StoreFor returns the per-tenant Store view, building and caching it on
// first use — the SAME instance For and ForRepo share for this tenant (D-06).
// Exported for read-only consumers off the engine itself (Phase 29: the
// gateway's push-maturity gate reads the mapping count via List). Callers must
// NOT Close the returned store — the registry owns its lifecycle.
func (r *Registry) StoreFor(tenantID string) (Store, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.storeForLocked(tenantID)
}

// storeForLocked returns the per-tenant Store, building and caching it on first
// use. It MUST be called with r.mu held. The store is shared by For and ForRepo
// for the same tenant (D-06) so the bijection stays per-tenant; it is closed
// once by Close.
func (r *Registry) storeForLocked(tenantID string) (Store, error) {
	if store, ok := r.stores[tenantID]; ok {
		return store, nil
	}
	store, err := r.newStore(tenantID)
	if err != nil {
		return nil, fmt.Errorf("engine: registry store for tenant: %w", err)
	}
	r.stores[tenantID] = store
	return store, nil
}

// Close best-effort closes every cached engine's store and clears the cache.
// The first non-nil store error is returned, but every store is still closed.
//
// Ownership: the underlying connection pool is owned ELSEWHERE (the root
// PostgresStore from NewPostgresStore). For pool-backed deployments the stores
// here are ForTenant views whose Close is a no-op, so this sweep never closes
// the shared pool — only the root store does. For test or alternative backends
// whose per-tenant stores DO own a resource, Close releases them.
func (r *Registry) Close() error {
	r.mu.Lock()
	defer r.mu.Unlock()

	var firstErr error
	for tenantID, store := range r.stores {
		if err := store.Close(); err != nil && firstErr == nil {
			firstErr = fmt.Errorf("engine: registry close store for tenant: %w", err)
		}
		delete(r.stores, tenantID)
		delete(r.engines, tenantID)
	}
	// Per-repo engines share the per-tenant stores closed above, so there is no
	// additional store to close here — just clear the cache map.
	for key := range r.repoEngines {
		delete(r.repoEngines, key)
	}
	return firstErr
}
