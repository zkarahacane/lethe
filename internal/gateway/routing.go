// Package gateway implements the HTTP layer for the Lethe anonymizing Git
// proxy. Phase 4 adds the push direction: receive-pack requests route to
// servePush (push.go) instead of the Phase 3 403.
//
// Responsibilities:
//   - Resolve inbound URL → config.RepoEntry via D-04 exact-match routing.
//   - Strip Smart HTTP suffixes (/info/refs, /git-upload-pack,
//     /git-receive-pack) and optional .git tail before lookup.
//   - Fail-closed: unknown repo → 404 (both read and push paths).
//   - Delegate matched read requests to serveCGI (cgi.go) and matched push
//     requests to servePush (push.go), each spawning git-http-backend.
//
// This file owns the routing layer; gateway.go owns the public constructor
// and the middleware chain; cgi.go owns the CGI dispatch; middleware.go owns
// the three http.Handler wrappers (forceProtocolV1, requestID, accessLog).
package gateway

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/zkarahacane/lethe/internal/audit"
	"github.com/zkarahacane/lethe/internal/auth"
	"github.com/zkarahacane/lethe/internal/config"
)

// upstreamAuth is the gateway-internal carrier for the per-repo upstream
// authentication the resolver decrypted (Phase 15 / MGMT-06). It threads the
// auth TYPE and the DECRYPTED credential from routeTenant to the serve methods,
// which forward it to the auth-carrying cache Get variant. It is deliberately a
// separate struct from config.RepoEntry (which is YAML-serialized and must never
// hold a secret) and mirrors pipeline.UpstreamAuth as plain scalars.
//
// The ZERO value (empty Type, nil Credential) is the public path: the serve
// methods call the unchanged cache.Get / cache.GetForTenant, so a public repo
// clone/fetch is byte-identical to the pre-Phase-15 behavior.
//
// Security (D-04): Credential is secret material. It is never logged, never
// written to the RepoEntry/remote/cache key, and is consumed only by the
// transient `-c http.<base>.extraHeader` injection in the pipeline.
type upstreamAuth struct {
	Type       string
	Credential []byte
}

// isPublic reports whether the auth is the zero (public) value, in which case
// the serve methods take the credential-free cache.Get path that is identical to
// the pre-Phase-15 behavior. A token repo with a decrypted credential is NOT
// public.
func (a upstreamAuth) isPublic() bool {
	return a.Type == "" || a.Type == "public"
}

// smartHTTPSuffixes is the closed set of Git Smart HTTP endpoint suffixes
// the gateway recognises. parseGitPath iterates this list to strip the
// suffix from the inbound URL path; routeRequest dispatches based on
// which suffix matched. Declared as a slice so future additions are
// mechanical.
var smartHTTPSuffixes = []string{
	"/info/refs",
	"/git-upload-pack",
	"/git-receive-pack",
}

// parseGitPath splits a Smart HTTP URL path into the repo-candidate
// (the operator-configured repos.yaml path) and the matched Smart HTTP
// suffix. The candidate is returned with .git tolerance applied (a
// trailing ".git" is stripped) per D-04.
//
// Returns ok=false when:
//   - The path matches no Smart HTTP suffix.
//   - The path is exactly a suffix (e.g. "/info/refs" with no preceding
//     repo path — a bare Smart HTTP endpoint).
//   - The candidate ends up empty after suffix and .git stripping.
//
// Case is preserved by parsing; case-sensitive lookup is enforced at the
// map-lookup layer, not here.
func parseGitPath(urlPath string) (repoCandidate, smartSuffix string, ok bool) {
	for _, suffix := range smartHTTPSuffixes {
		if !strings.HasSuffix(urlPath, suffix) {
			continue
		}
		// Reject the "bare" suffix case: urlPath == suffix means no
		// preceding repo path — there's nothing to route to. Also
		// rejects an empty prefix that would later trim to "".
		if urlPath == suffix {
			return "", "", false
		}
		// Strip the suffix, then the leading "/", then a single
		// optional ".git" tail.
		bare := urlPath[:len(urlPath)-len(suffix)]
		bare = strings.TrimPrefix(bare, "/")
		// If bare is empty here, the URL was effectively just the
		// suffix with a leading slash variant — still no repo path.
		if bare == "" {
			return "", "", false
		}
		candidate := strings.TrimSuffix(bare, ".git")
		// Trailing-slash variant: "/myrepo/" before suffix-strip
		// would leave bare as "myrepo/" then candidate as "myrepo/"
		// (TrimSuffix is a no-op against ".git"). A trailing slash
		// on the bare repo path is not a shape Git clients send and
		// must be rejected per D-04 ("No trailing-slash variant
		// accepted").
		if strings.HasSuffix(candidate, "/") {
			return "", "", false
		}
		if candidate == "" {
			return "", "", false
		}
		return candidate, suffix, true
	}
	return "", "", false
}

// buildRepoMap turns the operator-configured cfg.Repos list into an O(1)
// lookup map keyed by RepoEntry.Path. Called ONCE at gateway.New time so
// per-request routing is a single map read. Case-sensitive — no
// lowering of either side.
func buildRepoMap(cfg *config.Config) map[string]config.RepoEntry {
	m := make(map[string]config.RepoEntry, len(cfg.Repos.Repos))
	for _, entry := range cfg.Repos.Repos {
		m[entry.Path] = entry
	}
	return m
}

// routeRequest is the HTTP entry point for the gateway after the
// middleware chain has run. Dispatch order:
//  1. parseGitPath — 404 if no Smart HTTP suffix matched.
//  2. Receive-pack push dispatch (Phase 4) — /git-receive-pack and
//     /info/refs?service=git-receive-pack route to h.servePush (404 on
//     unknown repo, fail-closed per D-04).
//  3. Repo map lookup — 404 (fail-closed, D-04) on miss; case-sensitive.
//  4. Delegate to serveCGI (cgi.go) on success.
//
// The 404 body literal "repository not found" matches git client
// terminal-message expectations (operators grepping access logs see the
// same string Git clients see) and is shared by the read 404 and the push
// unknown-repo 404 so existing access-log greps stay valid.
func (h *ReadHandler) routeRequest(w http.ResponseWriter, r *http.Request) {
	candidate, smartSuffix, ok := parseGitPath(r.URL.Path)
	if !ok {
		http.Error(w, "repository not found", http.StatusNotFound)
		return
	}

	// Phase 10 multi-tenant path. When a resolver is wired (WithRepoResolver),
	// route /<tenant>/<repo...> against the DB-backed registry instead of the
	// in-memory repoMap. The push-vs-read dispatch seams are identical — only
	// the upstream/repo resolution differs.
	if h.resolver != nil {
		h.routeTenant(w, r, candidate, smartSuffix)
		return
	}

	// Phase 4 push dispatch. The push CGI path is the same git-http-backend
	// invocation as the read path — git-http-backend recognises both
	// /git-upload-pack and /git-receive-pack based on bare.git config
	// (http.receivepack=true, installed by pipeline.installPreReceiveHook in
	// Plan 04-02). The D-13/D-14 header check runs inside h.servePush
	// (defense in depth alongside any requireIdentityHeader middleware that
	// the gateway constructor wires).
	//
	// Two shapes both route to push (RESEARCH.md Pitfall 7):
	//   - POST /<repo>/git-receive-pack
	//   - GET  /<repo>/info/refs?service=git-receive-pack
	if smartSuffix == "/git-receive-pack" ||
		(smartSuffix == "/info/refs" && r.URL.Query().Get("service") == "git-receive-pack") {
		entry, found := h.repoMap[candidate]
		if !found {
			http.Error(w, "repository not found", http.StatusNotFound)
			return
		}
		// Dispatch via the per-instance push seam (default h.servePush, set
		// in New) so tests can spy without spawning git-http-backend. The
		// single-tenant repoMap path (repos.yaml) carries no per-repo
		// credential, so the auth is always the zero (public) value.
		if h.dispatchPush != nil {
			h.dispatchPush(w, r, entry, upstreamAuth{}, smartSuffix)
			return
		}
		h.servePush(w, r, entry, upstreamAuth{}, smartSuffix)
		return
	}

	entry, found := h.repoMap[candidate]
	if !found {
		http.Error(w, "repository not found", http.StatusNotFound)
		return
	}

	// Dispatch via the per-instance seam so tests can spy on the call
	// without touching package-level state. Default wiring (set by
	// gateway.New in Task 2) points at h.serveCGI. The single-tenant repoMap
	// path carries no per-repo credential — auth is the zero (public) value.
	if h.dispatchCGI != nil {
		h.dispatchCGI(w, r, entry, upstreamAuth{}, smartSuffix)
		return
	}
	h.serveCGI(w, r, entry, upstreamAuth{}, smartSuffix)
}

// routeTenant is the Phase 10 multi-tenant routing path, active only when a
// RepoResolver is wired (h.resolver != nil). It splits the candidate into
// <tenant>/<repo...>, resolves the upstream against the DB-backed registry,
// and dispatches to the existing push/read seams via a synthesized
// config.RepoEntry. Fail-closed: an unrecognised shape, unknown tenant, or
// unknown repo all return 404 "repository not found" — the same literal the
// single-tenant path uses. A resolver infrastructure error (DB unreachable)
// surfaces as 502 so a transient backend fault is not masked as "not found".
//
// The synthesized RepoEntry{Path, Upstream} feeds the unchanged cache/CGI/push
// machinery: the cache keys on entry.Upstream (so distinct tenant upstreams
// cache independently) and the dispatch seams only read Path/Upstream. The
// resolved tenantID/repoID are intentionally surfaced by Resolve so Phase 12
// RBAC can consume them; this phase routes on them but does not yet authorize.
func (h *ReadHandler) routeTenant(w http.ResponseWriter, r *http.Request, candidate, smartSuffix string) {
	tenantSlug, repoPath, ok := splitTenantRepo(candidate)
	if !ok {
		http.Error(w, "repository not found", http.StatusNotFound)
		return
	}

	resolved, found, err := h.resolver.Resolve(r.Context(), tenantSlug, repoPath)
	if err != nil {
		// D-11 / SC#4: a known-but-suspended org is denied with 403, DISTINCT
		// from the unknown-tenant 404 below. This check MUST precede the generic
		// infra-error → 502 branch so the suspension sentinel is not masked as a
		// transient backend fault. The 403 body reveals nothing beyond "forbidden"
		// (it does not disclose why), matching the authz denial discipline.
		if errors.Is(err, ErrTenantSuspended) {
			h.logger.Printf("gateway: tenant suspended, denying %s/%s", tenantSlug, repoPath)
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		// The resolver wraps infra/decrypt failures WITHOUT the credential or
		// key (D-04); this log line carries only the tenant/repo identity.
		h.logger.Printf("gateway: repo resolve failed for %s/%s: %v", tenantSlug, repoPath, err)
		http.Error(w, "upstream unavailable", http.StatusBadGateway)
		return
	}
	if !found {
		http.Error(w, "repository not found", http.StatusNotFound)
		return
	}
	tenantID := resolved.TenantID
	repoID := resolved.RepoID
	upstream := resolved.Upstream

	// Phase 15 (MGMT-06): carry the resolved per-repo upstream auth alongside the
	// synthesized RepoEntry so the serve methods can authenticate the clone/fetch
	// to a token-auth upstream. For a public repo this is the ZERO value (empty
	// Type, nil Credential), which takes the unchanged public path in cache.Get /
	// the runner. The decrypted Credential is a transient secret: it is NEVER
	// written into the RepoEntry (a YAML-tagged config struct), the cache key, the
	// persisted git remote, or a log line — it travels only through this
	// in-memory struct to the per-host extraHeader injection in the pipeline.
	auth := upstreamAuth{Type: resolved.UpstreamAuthType, Credential: resolved.Credential}

	// Push vs read classification — identical predicate to the single-tenant
	// path. Two shapes route to push: POST /git-receive-pack and
	// GET /info/refs?service=git-receive-pack.
	isPush := smartSuffix == "/git-receive-pack" ||
		(smartSuffix == "/info/refs" && r.URL.Query().Get("service") == "git-receive-pack")

	// Phase 12 RBAC (opt-in): when a GrantChecker is wired, authorize the
	// authenticated principal against the resolved (tenantID, repoID) before
	// dispatching. When no checker is configured this block is skipped entirely
	// and routing proceeds byte-identically to the pre-RBAC path.
	if h.grants != nil {
		if res := h.authorize(r.Context(), isPush, tenantID, repoID); !res.ok {
			// Phase 16 (D-09 / SC#1, fuller read): record the DENIED clone attempt
			// before responding, fail-open. Push denials are recorded by the push
			// path (push.go) — here we only mirror a denied READ so the audit store
			// captures rejected clone attempts, not just successful ones. The
			// recorder is nil-guarded inside recordGitEvent, so this is a no-op when
			// no audit store is wired. The actor comes from the authenticated
			// principal (auth.FromContext), "unknown" when absent.
			if !isPush {
				h.recordGitEvent(r.Context(), tenantID, actorFromCtx(r.Context()), "git.clone",
					shortHash(upstream), authzStatusToResult(res.status))
			}
			writeAuthzDenial(w, res)
			return
		}
	}

	// Phase 16 (D-09 / SC#1): record the AUTHORIZED clone on the read path,
	// fail-open. By the time control reaches here a denied authorization has
	// already returned via writeAuthzDenial above, so a clone that survives to
	// dispatch is authorized → ResultOK. Guarded by !isPush so this fires for the
	// clone path only — the push path records its own terminal event in push.go
	// (D-08 dual-write). recordGitEvent is a no-op when no recorder is wired, so
	// the single-tenant/pre-Phase-16 path is byte-identical. The resource is the
	// shortHash of the upstream (never the raw URL — T-16-16).
	if !isPush {
		h.recordGitEvent(r.Context(), tenantID, actorFromCtx(r.Context()), "git.clone",
			shortHash(upstream), audit.ResultOK)
	}

	// Synthesize the RepoEntry the existing dispatch seams expect. Path is the
	// full inbound candidate (<tenant>/<repo...>) so audit/log lines and any
	// path-derived behaviour see the routed identity.
	entry := config.RepoEntry{Path: candidate, Upstream: upstream}

	// Phase 13A tenant-scoped data-path (opt-in via WithTenantData). When the
	// tenant data-path is enabled, dispatch through the tenant-scoped seams so
	// the clone/push serve from a per-tenant cache entry anonymized with this
	// tenant's own engine. The resolved tenantID is threaded explicitly (the
	// synthesized RepoEntry has no tenant field). When the tenant data-path is
	// NOT enabled, the shared single cache/runner seams run exactly as the
	// Phase 10/12 path below.
	if h.tenantDataPath {
		// Phase 17: the resolved repoID (no longer dropped after RBAC) is threaded
		// into the tenant-scoped serve methods so the clone/push key on a per-repo
		// cache entry and the per-repo fingerprint. A repo with no mapping-config
		// override resolves byte-identically to the per-tenant anonymization (Alt B,
		// same fingerprint) — it merely gets its own on-disk cache directory.
		if isPush {
			if h.dispatchPushTenant != nil {
				h.dispatchPushTenant(w, r, tenantID, repoID, entry, auth, smartSuffix)
				return
			}
			h.servePushTenant(w, r, tenantID, repoID, entry, auth, smartSuffix)
			return
		}
		if h.dispatchCGITenant != nil {
			h.dispatchCGITenant(w, r, tenantID, repoID, entry, auth, smartSuffix)
			return
		}
		h.serveCGITenant(w, r, tenantID, repoID, entry, auth, smartSuffix)
		return
	}

	// Push vs read dispatch — identical to the single-tenant path, plus the
	// resolved auth threaded to the serve method (zero value = public).
	if isPush {
		if h.dispatchPush != nil {
			h.dispatchPush(w, r, entry, auth, smartSuffix)
			return
		}
		h.servePush(w, r, entry, auth, smartSuffix)
		return
	}

	if h.dispatchCGI != nil {
		h.dispatchCGI(w, r, entry, auth, smartSuffix)
		return
	}
	h.serveCGI(w, r, entry, auth, smartSuffix)
}

// actorFromCtx derives the git-plane audit actor from the authenticated
// principal (D-02). It returns the principal's user email when present, falling
// back to the literal "unknown" when no principal is on the context (the same
// fallback the push path uses for the X-Forwarded-User client identity). The
// value is sanitized again by recordGitEvent before it reaches the store.
func actorFromCtx(ctx context.Context) string {
	if p, ok := auth.FromContext(ctx); ok && p != nil && p.User != nil && p.User.Email != "" {
		return p.User.Email
	}
	return "unknown"
}

// authzStatusToResult maps an authzResult HTTP status to the audit verdict for a
// DENIED clone attempt (D-01): 401 → unauthorized, anything else (403 no-grant /
// insufficient-permission, 404 cross-tenant, 502 infra) → denied. It is only
// called on the !res.ok path, so ResultOK is never produced here (the OK clone
// is recorded separately after the authorize block).
func authzStatusToResult(status int) audit.Result {
	if status == http.StatusUnauthorized {
		return audit.ResultUnauthorized
	}
	return audit.ResultDenied
}
