// Package cache implements the on-disk bare-repo cache layer that wraps the
// Phase 2 refresh pipeline.
//
// Responsibilities:
//   - Map upstream URL → local bare-repo path via sha256 hashing (T-02-01:
//     no operator-supplied bytes flow into the cache path).
//   - Per-upstream sync.RWMutex serializes refresh+clone for the same upstream
//     (MAP-03) while letting different upstreams proceed in parallel.
//   - On-demand refresh with a short TTL dedup window (D-04) — the first
//     Get of a window triggers Runner.Run; subsequent Gets reuse the bare
//     repo until the window expires.
//   - Atomic crash recovery: Invalidate and ReapStaleLockfiles both remove
//     the entire per-upstream directory in a single os.RemoveAll so next
//     Get triggers a full rebuild.
//
// File-system layout under root:
//
//	<root>/                                  mode 0700
//	  repos/                                 mode 0700
//	    <sha256hex(upstream)>/               mode 0700
//	      bare.git/                          built by Runner.Run
//	      export-marks.txt                   git fast-export marks
//	      import-marks.txt                   git fast-import marks
//	      pipeline.lock                      defense-in-depth, only present while a refresh is running
//	      upstream.url                       operator-visible sidecar (raw URL, mode 0600)
//
// The Runner contract is consumer-defined here per CLAUDE.md "Interfaces
// defined by the consumer" — Plan 02-05's pipeline package provides a
// concrete implementation.
package cache

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// patternFPFilename is the on-disk sentinel that records the engine
// pattern-set + secret fingerprint that produced the current anonymized
// bare repo (D-07). It lives in MarksDir(upstream) alongside the marks
// files so the existing os.RemoveAll(c.upstreamDir(upstream)) cleanup
// flow already removes it atomically with the rest of the per-upstream
// subtree (Invalidate, ReapStaleLockfiles).
const patternFPFilename = "patterns.fp"

// Runner is the consumer-defined contract for the refresh pipeline.
// Plan 02-05 provides a concrete `*pipeline.Runner` that satisfies this.
type Runner interface {
	Run(ctx context.Context, repoDir string, upstreamURL string) error
}

// reverseRunner is the push-direction extension of Runner (Plan 04-05). The
// cache stores the pipeline as the narrow Runner interface (clone direction);
// the push handler needs the symmetric RunReverse pass (deanonymize bare.git
// objects into shadow.git). Rather than widen the Runner contract — which
// every read-path consumer would then have to satisfy — RunReverse is exposed
// as a type-asserting passthrough: the concrete *pipeline.Runner satisfies
// reverseRunner, so Cache.RunReverse downcasts and forwards. A runner that
// only implements Run (test stubs) yields a clear error instead of a panic.
type reverseRunner interface {
	Run(ctx context.Context, repoDir string, upstream string) error
	RunReverse(ctx context.Context, srcBareDir, dstBareDir string, posRevs, negRevs []string, exportEnv []string, realParent string) error
}

// authRunner is the upstream-auth extension of Runner (Phase 15). It mirrors the
// reverseRunner type-asserting passthrough: the narrow Runner stored by the cache
// is downcast to authRunner ONLY when a non-public credential must be injected
// into the clone/fetch. The concrete *pipeline.Runner satisfies it; a Run-only
// test stub does not, and the slow path falls back to the public Run() rather
// than panicking.
//
// The signature carries the auth TYPE and the DECRYPTED credential as plain
// scalars — NOT a pipeline struct — so the cache stays free of any
// internal/pipeline import (identical reasoning to the realParent string in
// reverseRunner.RunReverse). The cache key is computed by the cache itself from
// the CLEAN upstream (cache.go:upstreamDir / tenant.go:tenantDir); the credential
// travels alongside it through this side channel and never enters the key.
type authRunner interface {
	Run(ctx context.Context, repoDir string, upstream string) error
	RunWithAuth(ctx context.Context, repoDir string, upstream string, authType string, credential []byte) error
}

// Cache holds the on-disk layout, per-upstream concurrency control, and TTL
// dedup state for a single Lethe gateway instance.
//
// fingerprint (D-07) is the opaque string identifier of the engine pattern
// set + secret that produced the on-disk anonymized bare repo. It is
// compared against <MarksDir>/patterns.fp under the per-upstream write
// lock on every slow-path Get; a mismatch triggers in-line per-upstream
// invalidation and a fresh rebuild via the slow path. The fingerprint is
// constructed by Plan 03's startup wiring (sha256 of merged pattern set
// + HMAC-derived secret tag) and passed to cache.New verbatim.
type Cache struct {
	root string

	// muMap protects the rwmu map itself (named-responsibility mutex,
	// mirrors internal/mapping/bolt.go closeMu pattern).
	muMap sync.Mutex
	rwmu  map[string]*sync.RWMutex

	// fetchMu protects lastFetch. Held only briefly around map reads/writes.
	fetchMu   sync.Mutex
	lastFetch map[string]time.Time

	ttl         time.Duration
	pipeline    Runner
	fingerprint string

	// provider is the OPT-IN tenant-scoped runner/fingerprint source (Phase
	// 13A). It is nil for a single-tenant cache built via New; NewWithProvider
	// sets it. When nil, the tenant-scoped methods (GetForTenant,
	// RunReverseForTenant) fail closed and the single-tenant path is unchanged.
	provider RunnerProvider
}

// New creates the cache directory layout under root and returns a Cache ready
// to serve Get requests. The Runner is consumed by Get's slow path.
//
// All directories are created with mode 0700 (T-02-06). Empty root, nil
// runner, empty fingerprint, and negative ttl are rejected; zero ttl is
// allowed (every Get refreshes — useful for tests).
//
// The fingerprint (D-07) is an opaque non-empty string. Plan 03 computes
// it as sha256(merged pattern set || HMAC(secret, constant)) at startup;
// from the cache's point of view it is just an identifier that gets
// persisted to <MarksDir>/patterns.fp after every successful refresh and
// compared against the on-disk sentinel on every slow-path Get. The
// empty-fingerprint rejection is a fail-fast gate consistent with the
// rest of Lethe's startup gates (gateway: <label> must not be empty).
func New(root string, ttl time.Duration, runner Runner, fingerprint string) (*Cache, error) {
	if root == "" {
		return nil, fmt.Errorf("cache: root must not be empty")
	}
	if runner == nil {
		return nil, fmt.Errorf("cache: runner must not be nil")
	}
	if ttl < 0 {
		return nil, fmt.Errorf("cache: ttl must be non-negative")
	}
	if fingerprint == "" {
		return nil, fmt.Errorf("cache: fingerprint must not be empty")
	}
	if err := os.MkdirAll(root, 0700); err != nil {
		return nil, fmt.Errorf("cache: mkdir root: %w", err)
	}
	if err := os.MkdirAll(filepath.Join(root, "repos"), 0700); err != nil {
		return nil, fmt.Errorf("cache: mkdir repos: %w", err)
	}
	return &Cache{
		root:        root,
		rwmu:        make(map[string]*sync.RWMutex),
		lastFetch:   make(map[string]time.Time),
		ttl:         ttl,
		pipeline:    runner,
		fingerprint: fingerprint,
	}, nil
}

// upstreamDir is the per-upstream cache directory:
// <root>/repos/<64-hex-chars-of-sha256(upstream)>/
// T-02-01: operator-supplied bytes never flow into the path.
func (c *Cache) upstreamDir(upstream string) string {
	return c.dirForKey(sha256.Sum256([]byte(upstream)))
}

// dirForKey maps a 32-byte sha256 digest to its per-key cache directory under
// <root>/repos/. Single-tenant callers pass sha256(upstream); tenant-scoped
// callers pass sha256(tenantID || NUL || upstream) so the same upstream cloned
// by two tenants lands in two distinct directories anonymized by each tenant's
// own engine. Factoring the join here keeps the layout identical for both
// callers and ensures any future layout change stays in one place.
func (c *Cache) dirForKey(sum [sha256.Size]byte) string {
	return filepath.Join(c.root, "repos", hex.EncodeToString(sum[:]))
}

// RepoDir is the bare-repo path for a given upstream URL.
func (c *Cache) RepoDir(upstream string) string {
	return filepath.Join(c.upstreamDir(upstream), "bare.git")
}

// MarksDir is the parent directory of bare.git — where export-marks.txt,
// import-marks.txt, pipeline.lock and upstream.url live (per D-06 +
// RESEARCH.md cache layout).
func (c *Cache) MarksDir(upstream string) string {
	return c.upstreamDir(upstream)
}

// shortHash returns 8 hex chars of sha256(upstream) for log/error messages.
// Keeps logs operator-greppable without leaking raw URLs into shipped logs
// (consistent with the opaqueRef discipline from internal/engine/engine.go).
func shortHash(upstream string) string {
	sum := sha256.Sum256([]byte(upstream))
	return hex.EncodeToString(sum[:4])
}

// Get returns the bare-repo path for upstream, refreshing from upstream if
// the cached copy is older than the TTL.
//
// Concurrency model: double-checked locking eliminates thundering-herd.
// Many goroutines hitting Get for the same upstream coalesce into ONE
// Runner.Run call per TTL window.
//
// On refresh error, lastFetch is NOT updated — the next Get re-attempts
// the refresh. The pipeline (Plan 02-05) is responsible for cleaning up
// any partial bare repo + marks on its own error path; the cache here
// only manages the TTL state.
func (c *Cache) Get(ctx context.Context, upstream string) (string, error) {
	return c.get(ctx, getScope{
		lockKey:     upstream,
		marksDir:    c.MarksDir(upstream),
		repoDir:     c.RepoDir(upstream),
		upstream:    upstream,
		runner:      c.pipeline,
		fingerprint: c.fingerprint,
	})
}

// GetWithAuth is the upstream-auth variant of Get (Phase 15). It is identical to
// Get — SAME lockKey/marksDir/repoDir/fingerprint, SAME on-disk layout, SAME
// CLEAN-upstream cache key — except that it threads the resolved per-repo auth
// type + decrypted credential through the slow path so a token repo's clone and
// every incremental fetch authenticate to the real upstream (MGMT-06).
//
// An empty authType is exactly Get (the public path), so callers may forward a
// maybe-empty auth uniformly. The credential is a transient secret: it is
// injected via a `-c http.<base>.extraHeader` flag by the runner, never written
// to the persisted git remote, never logged, and — critically — NEVER part of
// the cache key (the key is sha256 of the clean upstream, computed by RepoDir /
// MarksDir above; T-15-12).
func (c *Cache) GetWithAuth(ctx context.Context, upstream, authType string, credential []byte) (string, error) {
	return c.get(ctx, getScope{
		lockKey:     upstream,
		marksDir:    c.MarksDir(upstream),
		repoDir:     c.RepoDir(upstream),
		upstream:    upstream,
		runner:      c.pipeline,
		fingerprint: c.fingerprint,
		authType:    authType,
		credential:  credential,
	})
}

// getScope captures everything c.get needs to serve one (lock-keyed) cache
// entry: the lock/lastFetch map key, the on-disk directories, the upstream URL
// fetched into the bare repo, the runner that performs the refresh, and the
// fingerprint sentinel value. The single-tenant Get and the tenant-scoped
// GetForTenant both build a getScope and share the identical slow-path body —
// so the locking / double-checked-refresh / fingerprint-sentinel / sidecar /
// lockfile discipline lives in exactly ONE place.
type getScope struct {
	lockKey     string
	marksDir    string
	repoDir     string
	upstream    string
	runner      Runner
	fingerprint string

	// authType + credential are the OPT-IN upstream-auth side channel (Phase 15).
	// They are EMPTY (zero) for the public path — the overwhelming majority — in
	// which case get() calls scope.runner.Run exactly as before (byte-identical).
	// When authType is non-empty AND the runner satisfies authRunner, the slow
	// path calls RunWithAuth so a token credential is injected transiently into
	// the clone/fetch. Neither value EVER enters the cache key (which is derived
	// from the clean upstream); the credential is secret and is never logged,
	// never persisted to the git remote, and never written to a sidecar.
	authType   string
	credential []byte
}

// get is the shared slow/fast-path body behind Get (single-tenant) and
// GetForTenant (tenant-scoped). Single-tenant observable behaviour is
// byte-identical to the pre-refactor Get: scope.lockKey == upstream,
// scope.marksDir == MarksDir(upstream), scope.runner == c.pipeline,
// scope.fingerprint == c.fingerprint, so every path/lock/sentinel value is
// unchanged.
func (c *Cache) get(ctx context.Context, scope getScope) (string, error) {
	mu := c.getOrCreateMu(scope.lockKey)

	// Fast path: if last fetch is within the TTL window, just hold a
	// read lock and return the cached path.
	c.fetchMu.Lock()
	last, ok := c.lastFetch[scope.lockKey]
	c.fetchMu.Unlock()
	if ok && time.Since(last) < c.ttl {
		mu.RLock()
		defer mu.RUnlock()
		return scope.repoDir, nil
	}

	// Slow path: take the writer lock, re-check (another goroutine may
	// have refreshed while we waited), then refresh if still stale.
	mu.Lock()
	defer mu.Unlock()

	c.fetchMu.Lock()
	last, ok = c.lastFetch[scope.lockKey]
	c.fetchMu.Unlock()
	if ok && time.Since(last) < c.ttl {
		return scope.repoDir, nil
	}

	marksDir := scope.marksDir
	if err := os.MkdirAll(marksDir, 0700); err != nil {
		return "", fmt.Errorf("cache: mkdir upstream %s: %w", shortHash(scope.upstream), err)
	}

	// patterns.fp sentinel check (D-07). Runs INSIDE mu.Lock() so the
	// invalidation+rebuild path is serialized per upstream — RESEARCH.md
	// Pitfall 4 (race-free invalidation under concurrent Gets).
	//
	// Cases:
	//   - file missing → first call for this upstream (or just-invalidated);
	//     skip the comparison, the sentinel gets written after pipeline.Run.
	//   - file present and content matches scope.fingerprint → leave it alone;
	//     the slow path proceeds and (idempotently) rewrites the same value.
	//   - file present and content differs → operator changed the pattern
	//     set or rotated the secret between gateway boots; wipe the per-
	//     upstream directory (atomic os.RemoveAll on marksDir) and
	//     re-create the marks dir so the rest of the slow path proceeds
	//     against a clean slate. Clear lastFetch[lockKey] under fetchMu
	//     so a stale TTL entry cannot short-circuit a subsequent Get.
	sentinelPath := filepath.Join(marksDir, patternFPFilename)
	if data, readErr := os.ReadFile(sentinelPath); readErr == nil {
		if strings.TrimSpace(string(data)) != scope.fingerprint {
			if rmErr := os.RemoveAll(marksDir); rmErr != nil {
				return "", fmt.Errorf("cache: invalidate %s: patterns.fp mismatch: %w", shortHash(scope.upstream), rmErr)
			}
			if err := os.MkdirAll(marksDir, 0700); err != nil {
				return "", fmt.Errorf("cache: mkdir upstream %s after invalidate: %w", shortHash(scope.upstream), err)
			}
			c.fetchMu.Lock()
			delete(c.lastFetch, scope.lockKey)
			c.fetchMu.Unlock()
		}
	}

	// Defense-in-depth: pipeline.lock catches cross-process races (the
	// intra-process RWMutex above is per-Cache-instance and would not
	// see another OS process holding the same cache root).
	lockPath := filepath.Join(marksDir, "pipeline.lock")
	lf, err := os.OpenFile(lockPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		if os.IsExist(err) {
			return "", fmt.Errorf("cache: refresh %s: pipeline lockfile already present (possible crash recovery needed via ReapStaleLockfiles): %w", shortHash(scope.upstream), err)
		}
		return "", fmt.Errorf("cache: refresh %s: create lockfile: %w", shortHash(scope.upstream), err)
	}
	fmt.Fprintf(lf, "pid=%d\nstarted=%s\n", os.Getpid(), time.Now().UTC().Format(time.RFC3339))
	_ = lf.Close()
	// Always remove the lockfile on exit from the slow path; the RWMutex
	// is the in-process source of truth, the file is just for cross-process
	// crash recovery.
	defer func() { _ = os.Remove(lockPath) }()

	// Operator-visible sidecar — allows `cat repos/*/upstream.url` to
	// enumerate proxied repos without parsing the cache config.
	if err := os.WriteFile(filepath.Join(marksDir, "upstream.url"), []byte(scope.upstream+"\n"), 0600); err != nil {
		return "", fmt.Errorf("cache: refresh %s: write sidecar: %w", shortHash(scope.upstream), err)
	}

	// Public path (the default): zero authType => Run, byte-identical to the
	// pre-Phase-15 behavior. Auth path: a non-empty authType routes through
	// RunWithAuth when the runner supports it so the decrypted credential is
	// injected transiently. The cache key (scope.repoDir / scope.lockKey) was
	// computed from the CLEAN upstream above — the credential never touches it.
	if scope.authType == "" {
		if err := scope.runner.Run(ctx, scope.repoDir, scope.upstream); err != nil {
			return "", fmt.Errorf("cache: refresh %s: %w", shortHash(scope.upstream), err)
		}
	} else if ar, ok := scope.runner.(authRunner); ok {
		if err := ar.RunWithAuth(ctx, scope.repoDir, scope.upstream, scope.authType, scope.credential); err != nil {
			return "", fmt.Errorf("cache: refresh %s: %w", shortHash(scope.upstream), err)
		}
	} else {
		// A runner that cannot carry auth was handed a non-public auth type. Fail
		// closed rather than silently fetching anonymously and dropping the
		// credential — the error names only the short hash, never the credential.
		return "", fmt.Errorf("cache: refresh %s: runner does not support upstream auth", shortHash(scope.upstream))
	}

	// patterns.fp write (D-07). Done after a successful pipeline.Run so a
	// failed refresh never leaves a stale sentinel on disk. Mode 0600
	// (T-02-06) — operator-readable, no other-user access.
	if err := os.WriteFile(sentinelPath, []byte(scope.fingerprint), 0600); err != nil {
		return "", fmt.Errorf("cache: refresh %s: write patterns.fp: %w", shortHash(scope.upstream), err)
	}

	c.fetchMu.Lock()
	c.lastFetch[scope.lockKey] = time.Now()
	c.fetchMu.Unlock()

	return scope.repoDir, nil
}

// Invalidate clears the TTL entry for upstream and atomically removes the
// per-upstream directory (bare repo + marks + lock + sidecar). The next
// Get will trigger a full rebuild from scratch.
//
// Used by:
//   - Plan 02-05 pipeline runner on a refresh error (caller-side defensive
//     cleanup outside the pipeline itself)
//   - SC4-D crash-recovery integration test
func (c *Cache) Invalidate(upstream string) error {
	mu := c.getOrCreateMu(upstream)
	mu.Lock()
	defer mu.Unlock()

	c.fetchMu.Lock()
	delete(c.lastFetch, upstream)
	c.fetchMu.Unlock()

	if err := os.RemoveAll(c.upstreamDir(upstream)); err != nil {
		return fmt.Errorf("cache: invalidate %s: %w", shortHash(upstream), err)
	}
	return nil
}

// InvalidateForRepo is the per-(tenant,repo) mirror of Invalidate (Phase 26 Plan
// 02, Task 2). It clears the per-repo TTL entry and atomically removes the
// per-(tenant,repo,upstream) cache subtree (bare repo + marks + lock + sidecar +
// the patterns.fp sentinel) so the next GetForRepo is a guaranteed SLOW-path
// rebuild from the current per-tenant table.
//
// Why the freeze path needs this even though Task 1 rotates the fingerprint: the
// rotated fingerprint forces a rebuild on the next SLOW-path Get (the sentinel
// mismatch), but a TTL fast-path Get could still serve the stale anonymized
// mirror inside the TTL window. Clearing the per-repo lastFetch entry here
// guarantees the next Get takes the slow path and re-anonymizes from the freshly
// frozen table (FRONT 1 end-to-end).
//
// Scope: it is keyed on the EXACT (tenantID, repoID, upstream) per-repo cache key
// (repoLockKey / repoDir), so a freeze NEVER removes another tenant's or another
// repo's subtree (T-26.2-03). It mirrors Invalidate's lock discipline: take the
// SAME per-repo *sync.RWMutex GetForRepo uses (serializing against an in-flight
// clone for this repo), delete the per-repo lastFetch entry under fetchMu, then a
// single os.RemoveAll on the per-repo directory.
func (c *Cache) InvalidateForRepo(tenantID, repoID, upstream string) error {
	key := repoLockKey(tenantID, repoID, upstream)
	mu := c.getOrCreateMu(key)
	mu.Lock()
	defer mu.Unlock()

	c.fetchMu.Lock()
	delete(c.lastFetch, key)
	c.fetchMu.Unlock()

	if err := os.RemoveAll(c.repoDir(tenantID, repoID, upstream)); err != nil {
		return fmt.Errorf("cache: invalidate repo %s: %w", shortHash(tenantID+"\x00"+repoID+"\x00"+upstream), err)
	}
	return nil
}

// ReapStaleLockfiles is called once at gateway startup to clean up
// pipeline.lock files older than maxAge — these indicate a previous
// process crashed mid-refresh. For each stale lockfile, the entire
// per-upstream directory is removed (atomic crash recovery: bare repo,
// marks, and lock all go together). The next Get will trigger a full
// rebuild.
//
// Errors are aggregated via errors.Join so one bad entry does not block
// reaping the rest.
func (c *Cache) ReapStaleLockfiles(maxAge time.Duration) error {
	matches, err := filepath.Glob(filepath.Join(c.root, "repos", "*", "pipeline.lock"))
	if err != nil {
		return fmt.Errorf("cache: reap: glob: %w", err)
	}
	var errs []error
	for _, lockPath := range matches {
		info, err := os.Stat(lockPath)
		if err != nil {
			errs = append(errs, fmt.Errorf("cache: reap stat: %w", err))
			continue
		}
		if time.Since(info.ModTime()) <= maxAge {
			continue // still fresh — leave alone
		}
		parent := filepath.Dir(lockPath)
		if err := os.RemoveAll(parent); err != nil {
			errs = append(errs, fmt.Errorf("cache: reap %s: %w", filepath.Base(parent)[:8], err))
		}
	}
	return errors.Join(errs...)
}

// ReapStalePushLockfiles is the push-direction mirror of ReapStaleLockfiles
// (cache.go:303-324; PATTERNS.md lines 611-632). It is called once at gateway
// startup to clean up push.lock files older than maxAge — these indicate a
// previous process crashed mid-push. For each stale push lockfile, the entire
// per-upstream directory is removed in a single os.RemoveAll (D-06/D-07: atomic
// crash recovery, T-02-04 single-RemoveAll discipline — bare repo, shadow repo,
// push-direction marks, and lock all go together). The next Get triggers a full
// rebuild.
//
// Errors are aggregated via errors.Join so one bad entry does not block reaping
// the rest. Error wraps use filepath.Base(parent)[:8] — never the raw upstream
// URL (T-04-03).
func (c *Cache) ReapStalePushLockfiles(maxAge time.Duration) error {
	matches, err := filepath.Glob(filepath.Join(c.root, "repos", "*", "push.lock"))
	if err != nil {
		return fmt.Errorf("cache: reap push: glob: %w", err)
	}
	var errs []error
	for _, lockPath := range matches {
		info, err := os.Stat(lockPath)
		if err != nil {
			errs = append(errs, fmt.Errorf("cache: reap push stat: %w", err))
			continue
		}
		if time.Since(info.ModTime()) <= maxAge {
			continue // still fresh — leave alone
		}
		parent := filepath.Dir(lockPath)
		if err := os.RemoveAll(parent); err != nil {
			errs = append(errs, fmt.Errorf("cache: reap push %s: %w", filepath.Base(parent)[:8], err))
		}
	}
	return errors.Join(errs...)
}

// AcquirePushLock takes the full per-upstream write lock without running the
// refresh pipeline, then returns the matching release closure (mu.Unlock) so
// callers can `defer release()` (D-05). It mirrors getOrCreateMu (lock.go:12-22)
// plus mu.Lock().
//
// The *sync.RWMutex returned by getOrCreateMu is the SAME instance the read
// path's RLock uses (cache.go:169-185), so sync.RWMutex writer-preference
// (pkg.go.dev/sync#RWMutex) enforces the D-05 ordering: a clone queued behind
// an in-flight push blocks until the push releases the write lock. The release
// closure is mu.Unlock; callers MUST defer it to guarantee release on panic or
// error (T-04-02).
func (c *Cache) AcquirePushLock(upstream string) func() {
	mu := c.getOrCreateMu(upstream)
	mu.Lock()
	return mu.Unlock
}

// MarkFresh advances the per-upstream TTL clock to now() (D-11). It mirrors the
// lastFetch write at cache.go:264-266: hold fetchMu briefly, set
// lastFetch[upstream] = time.Now(), release. fetchMu is the ONLY guard for
// lastFetch (cache.go:78-79).
//
// Called from the push pipeline's success path so a follow-up clone within the
// TTL window takes the Get fast path and does NOT trigger a redundant upstream
// git fetch. Non-blocking and idempotent.
func (c *Cache) MarkFresh(upstream string) {
	c.fetchMu.Lock()
	c.lastFetch[upstream] = time.Now()
	c.fetchMu.Unlock()
}

// RunReverse forwards a push-direction deanonymize pass to the underlying
// pipeline (Plan 04-05). The cache owns the runner (it is the only component
// that holds a reference), so the push handler routes through here rather than
// reaching past the cache for the concrete *pipeline.Runner — keeping the
// "cache owns the runner" boundary intact.
//
// The stored runner is the narrow Runner interface; RunReverse type-asserts it
// to reverseRunner. A runner without RunReverse (a Run-only test stub) returns
// a wrapped error rather than panicking.
// realParent (Plan 06.1-05, F2) is the resolved real upstream first-parent SHA
// the push handler grafts onto the boundary commit so the deanonymized push
// lands as a CHILD of real history (D-02). An empty realParent means no graft
// (a CREATE / new-root push, or a delete-only push). The cache forwards it
// opaquely as a string — it does not import internal/pipeline.
func (c *Cache) RunReverse(ctx context.Context, srcBareDir, dstBareDir string, posRevs, negRevs []string, exportEnv []string, realParent string) error {
	rev, ok := c.pipeline.(reverseRunner)
	if !ok {
		return fmt.Errorf("cache: pipeline runner does not support RunReverse")
	}
	return rev.RunReverse(ctx, srcBareDir, dstBareDir, posRevs, negRevs, exportEnv, realParent)
}
