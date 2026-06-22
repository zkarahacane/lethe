// suggest_adapter.go assembles the concrete api.SuggestService (intelligent
// mapping-suggestion plane) over the real backends the inspect pipeline needs:
//
//   - the per-tenant engine.Registry + the per-tenant store view — the SAME pair
//     the runtime gateway uses to mint deterministic, HMAC-seeded fakes.
//     EngineForRepo returns the repo's REAL engine (resolved per-repo PatternSet,
//     per-tenant secret) AND its REAL per-tenant store, so frozen fakes match the
//     gateway's output and conflicts are detected against the live bijection.
//   - an ephemeral REAL mirror of the upstream — inspect.Inspect needs a real git
//     WORK TREE holding the ORIGINAL (un-anonymized) content, which the gateway's
//     anonymized cache mirror does not provide. MaterializeWorkTree mirrors the
//     real upstream into a private bare repo under the cache tmp root and checks
//     out a HEAD work tree from it, fully removed by the returned cleanup.
//
// This is the consumer-side adapter for the api.SuggestService interface (defined
// in internal/api): the api package never imports the cache / pipeline / mapping
// wiring, so the concrete implementation lives here in cmd, which already imports
// api + engine + crypto + tenancy.
//
// SECURITY:
//   - The ephemeral mirror + work tree live under the mode-0700 cache tmp root and
//     are FULLY removed by the cleanup closure (the handler defers it). The
//     upstream credential is decrypted here (the adapter owns credKey) and threaded
//     only into the transient `-c http.<base>.extraHeader` git flag — never written
//     to the mirror's remote, never logged.
//   - Errors carry only an opaque short hash of the repo id — never a raw upstream
//     URL, credential, or infrastructure value.
package main

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"

	"github.com/zkarahacane/lethe/internal/api"
	"github.com/zkarahacane/lethe/internal/crypto"
	"github.com/zkarahacane/lethe/internal/engine"
	"github.com/zkarahacane/lethe/internal/tenancy"
)

// suggestServiceAdapter satisfies api.SuggestService. It holds no mutable state
// and is safe for concurrent use (the registry + store factory are
// concurrency-safe; each request's temp mirror/work tree is isolated by a unique
// MkdirTemp directory).
type suggestServiceAdapter struct {
	registry *engine.Registry
	// resolvePatternSet yields a repo's EFFECTIVE engine.PatternSet (repo override
	// → org default → engine defaults, folded under the global merged patterns) —
	// the SAME resolution the runner provider uses, so EngineForRepo's engine is
	// byte-identical to the runtime clone engine.
	resolvePatternSet func(tenantID, repoID string) (engine.PatternSet, error)
	// storeFor yields the per-tenant bijection store view (pgStore.ForTenant) —
	// the SAME live table the gateway writes on clone/push. inspect.Freeze writes
	// here, so frozen fakes are the runtime fakes and conflicts hit the live table.
	storeFor func(tenantID string) engine.Store
	// credKey is the derived upstream-credential key. The adapter decrypts a token
	// repo's stored credential with it so the on-demand real-mirror clone can
	// authenticate to the upstream. It is secret material and is never logged.
	credKey []byte
	// tmpRoot is the directory under which ephemeral mirrors + work trees are
	// created. It lives inside the mode-0700 cache dir so checked-out content never
	// escapes the cache root; each materialization gets unique MkdirTemp subdirs.
	tmpRoot string
}

// newSuggestServiceAdapter wires the adapter and ensures the temp root exists
// (mode 0700, under the cache dir). All backends are required.
func newSuggestServiceAdapter(
	registry *engine.Registry,
	resolvePatternSet func(tenantID, repoID string) (engine.PatternSet, error),
	storeFor func(tenantID string) engine.Store,
	credKey []byte,
	cacheDir string,
) (*suggestServiceAdapter, error) {
	if registry == nil || resolvePatternSet == nil || storeFor == nil {
		return nil, fmt.Errorf("gateway: suggest adapter requires registry, pattern resolver, and store factory")
	}
	tmpRoot := filepath.Join(cacheDir, "inspect-tmp")
	if err := os.MkdirAll(tmpRoot, 0o700); err != nil {
		return nil, fmt.Errorf("gateway: suggest adapter: mkdir tmp root: %w", err)
	}
	return &suggestServiceAdapter{
		registry:          registry,
		resolvePatternSet: resolvePatternSet,
		storeFor:          storeFor,
		credKey:           credKey,
		tmpRoot:           tmpRoot,
	}, nil
}

// EngineForRepo returns the repo's REAL engine + REAL per-tenant store. The engine
// is built with the repo's effective PatternSet and the tenant's HKDF-derived
// secret (Registry.ForRepo), exactly as the runtime clone path builds it, so the
// minted fakes are gateway-identical. The store is the shared per-tenant bijection
// view (the SAME one the runtime engine writes), so inspect.Freeze hits the live
// table and conflicts are detected against it.
func (a *suggestServiceAdapter) EngineForRepo(_ context.Context, tenantID, repoID string) (*engine.Engine, engine.Store, error) {
	patterns, err := a.resolvePatternSet(tenantID, repoID)
	if err != nil {
		return nil, nil, fmt.Errorf("gateway: suggest engine: resolve pattern set: %w", err)
	}
	eng, err := a.registry.ForRepo(tenantID, repoID, patterns)
	if err != nil {
		return nil, nil, fmt.Errorf("gateway: suggest engine: %w", err)
	}
	store := a.storeFor(tenantID)
	if store == nil {
		return nil, nil, fmt.Errorf("gateway: suggest engine: empty tenant id")
	}
	return eng, store, nil
}

// MaterializeWorkTree mirrors the REAL upstream into a private ephemeral bare repo
// under the cache tmp root, then checks out a HEAD work tree from it via a fast
// local clone, returning the work-tree path + a full-cleanup closure (removes both
// the work tree AND the private mirror).
//
// inspect must see the ORIGINAL (un-anonymized) content, so it cannot reuse the
// gateway's anonymized cache mirror — it clones a fresh bare mirror of the real
// upstream here.
//
// On a mirror failure (upstream unreachable / repo never cloned through the
// gateway), it returns api.ErrRepoNotMirrored (wrapped) so the handler answers 409
// rather than 500.
func (a *suggestServiceAdapter) MaterializeWorkTree(
	ctx context.Context, tenantID, repoID, upstream, authType string, credential []byte,
) (string, func(), error) {
	// Decrypt the upstream credential (token repos only). Public repos carry none.
	decCred, err := a.decryptUpstreamCredential(authType, credential)
	if err != nil {
		return "", nil, fmt.Errorf("gateway: suggest materialize: %w", err)
	}

	// Mirror the REAL upstream into a private ephemeral bare repo (objects only).
	mirrorParent, err := os.MkdirTemp(a.tmpRoot, "mirror-")
	if err != nil {
		return "", nil, fmt.Errorf("gateway: suggest materialize: mkdir mirror parent: %w", err)
	}
	bareMirror := filepath.Join(mirrorParent, "bare.git")

	args := credentialConfigArgs(upstream, authType, decCred)
	args = append(args, "clone", "--bare", "--mirror", "--quiet", upstream, bareMirror)
	mirrorCmd := exec.CommandContext(ctx, "git", args...)
	mirrorCmd.Env = os.Environ()
	if out, cerr := mirrorCmd.CombinedOutput(); cerr != nil {
		_ = os.RemoveAll(mirrorParent)
		// Value-free: suppress git output (it may echo the upstream URL); wrap the
		// not-mirrored sentinel so the handler returns 409.
		return "", nil, fmt.Errorf("gateway: suggest materialize: mirror %s failed: %w (%d bytes suppressed): %w",
			shortRepoHash(repoID), cerr, len(out), api.ErrRepoNotMirrored)
	}

	// Fast local clone of the bare mirror → a checked-out HEAD work tree. A local
	// clone is network-free (object hardlinks) and yields a real work tree that
	// passes inspect's `git rev-parse --is-inside-work-tree` + `git ls-files`.
	workTree, err := os.MkdirTemp(a.tmpRoot, "wt-")
	if err != nil {
		_ = os.RemoveAll(mirrorParent)
		return "", nil, fmt.Errorf("gateway: suggest materialize: mkdir work tree: %w", err)
	}
	cleanup := func() {
		_ = os.RemoveAll(workTree)
		_ = os.RemoveAll(mirrorParent)
	}

	wtCmd := exec.CommandContext(ctx, "git", "clone", "--quiet", bareMirror, workTree)
	if out, cerr := wtCmd.CombinedOutput(); cerr != nil {
		cleanup()
		return "", nil, fmt.Errorf("gateway: suggest materialize: local clone %s failed: %w (%d bytes suppressed)",
			shortRepoHash(repoID), cerr, len(out))
	}

	return workTree, cleanup, nil
}

// decryptUpstreamCredential decrypts a token repo's stored credential with the
// adapter's derived credKey, returning the decrypted bytes (nil for public or an
// empty stored credential). An ssh_key type is rejected (no SSH transport).
// Decryption never logs the credential.
func (a *suggestServiceAdapter) decryptUpstreamCredential(authType string, credential []byte) ([]byte, error) {
	normalized := authType
	if normalized == "" {
		normalized = string(tenancy.UpstreamAuthPublic)
	}
	switch normalized {
	case string(tenancy.UpstreamAuthPublic):
		return nil, nil
	case string(tenancy.UpstreamAuthToken):
		if len(credential) == 0 {
			// No stored credential — attempt the scan anonymously; clone fails later
			// if the upstream actually requires auth.
			return nil, nil
		}
		if len(a.credKey) == 0 {
			return nil, fmt.Errorf("no credential key configured")
		}
		plain, err := crypto.Decrypt(a.credKey, credential)
		if err != nil {
			return nil, fmt.Errorf("decrypt upstream credential")
		}
		return plain, nil
	default:
		return nil, fmt.Errorf("unsupported upstream auth type")
	}
}

// credentialConfigArgs returns the transient git `-c http.<base>.extraHeader` argv
// that authenticates an HTTPS token clone, mirroring the pipeline's
// credentialConfigFlags discipline (Phase 15): the credential is injected via a
// transient `-c` flag scoped to the upstream's scheme://host base — NEVER written
// to the persisted remote and NEVER logged. It returns nil for the public path,
// an empty credential, or a non-HTTPS upstream (credential injection is HTTPS-only).
func credentialConfigArgs(upstream, authType string, credential []byte) []string {
	if authType != string(tenancy.UpstreamAuthToken) || len(credential) == 0 {
		return nil
	}
	u, err := url.Parse(upstream)
	if err != nil || u.Scheme != "https" || u.Host == "" {
		return nil
	}
	base := u.Scheme + "://" + u.Host
	header := "Authorization: Basic " + base64.StdEncoding.EncodeToString(append([]byte(":"), credential...))
	return []string{"-c", "http." + base + ".extraHeader=" + header}
}

// shortRepoHash returns 8 hex chars of sha256(repoID) for value-free error
// messages (the same opaque-ref discipline cache.shortHash uses for upstreams).
func shortRepoHash(repoID string) string {
	sum := sha256.Sum256([]byte(repoID))
	return hex.EncodeToString(sum[:4])
}

// ensure the adapter satisfies the api interface at compile time.
var _ api.SuggestService = (*suggestServiceAdapter)(nil)
