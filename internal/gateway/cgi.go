// CGI dispatch for the gateway. serveCGI translates a routed read
// request into an invocation of the system git-http-backend binary via
// net/http/cgi.Handler.
//
// D-01 — the three Lethe-controlled CGI environment variables:
//
//	GIT_PROJECT_ROOT  = cache.MarksDir(upstream)   (PARENT of bare.git)
//	GIT_HTTP_EXPORT_ALL = 1                        (no per-repo sentinel)
//	PATH_INFO         = /bare.git + smartSuffix
//
// No other Lethe-set vars are produced here. In particular:
//
//   - D-02 — GIT_PROTOCOL / HTTP_GIT_PROTOCOL are NEVER set in Env.
//     The forceProtocolV1 middleware (middleware.go) is the sole
//     enforcement point for GW-05; duplicating the rule here would
//     diffuse the security-review surface.
//   - D-09 — NO client-authentication code path lives here.
//   - D-10 — NO credential-handling code at the application layer.
//     Lethe → upstream credentials are operator-installed at the
//     host/container level via the standard git mechanisms (see
//     CONTEXT.md D-10). The grep-gate in cgi_test.go enforces that
//     no credential identifiers appear in this package's source.
//
// All other CGI variables (REQUEST_METHOD, QUERY_STRING, CONTENT_TYPE,
// CONTENT_LENGTH, REMOTE_ADDR, SERVER_PROTOCOL, HTTP_* request headers)
// are auto-populated by net/http/cgi.Handler from the inbound
// *http.Request — the explicit PATH_INFO override in Env takes
// precedence over what the Handler computes (verified against the
// Go 1.25 stdlib source in RESEARCH.md Pattern 2; A1 assumption is
// closed by Plan 03's integration test).
//
// On cache.Get error the response is HTTP 502 with the operator-
// greppable body literal "upstream refresh failed". The corresponding
// log line uses shortHash(upstream) — the raw upstream URL never
// appears in shipped logs.
package gateway

import (
	"context"
	"net/http"
	"net/http/cgi"
	"path/filepath"
	"time"

	"github.com/zkarahacane/lethe/internal/config"
	"github.com/zkarahacane/lethe/internal/metrics"
)

// rec returns the gateway's metrics recorder, falling back to metrics.Nop()
// when h.metrics is nil. New always sets h.metrics to a non-nil recorder, but
// some tests construct *ReadHandler directly (bypassing New) and never set it;
// the fallback keeps those tests — and any future direct construction — panic-
// free while the production hot path observes the real recorder.
func (h *ReadHandler) rec() metrics.Recorder {
	if h.metrics == nil {
		return metrics.Nop()
	}
	return h.metrics
}

// recordAnonymize records one clone-direction (anonymize) pipeline run plus the
// cache-refresh verdict for a cache.Get/GetForTenant call that took elapsed and
// returned err. tenantID is "" for the single-tenant path. It is the single
// instrumentation seam shared by serveCGI and serveCGITenant so the metric
// labels stay consistent. Only the opaque tenantID (an engine.Registry UUID) and
// the ok/error verdict become labels — never the upstream URL.
func (h *ReadHandler) recordAnonymize(tenantID string, elapsed time.Duration, err error) {
	result := metrics.ResultOK
	if err != nil {
		result = metrics.ResultError
	}
	h.rec().ObservePipeline(metrics.DirectionAnonymize, result, tenantID, elapsed.Seconds())
	h.rec().IncCacheRefresh(result)
}

// recordDeanonymize records one push-direction (deanonymize) pipeline run for a
// RunReverse/RunReverseForTenant call that took elapsed and returned err.
// tenantID is "" for the single-tenant path. Shared by the single-tenant and
// tenant push orchestrations (handlePush, parameterized by pushScope.tenantID).
func (h *ReadHandler) recordDeanonymize(tenantID string, elapsed time.Duration, err error) {
	result := metrics.ResultOK
	if err != nil {
		result = metrics.ResultError
	}
	h.rec().ObservePipeline(metrics.DirectionDeanonymize, result, tenantID, elapsed.Seconds())
}

// serveCGIHandler is the package-level seam that performs the actual
// cgi.Handler.ServeHTTP call. Production code uses the default closure,
// which forwards directly to the stdlib. Tests reassign this variable
// to a spy so unit tests do not need the system git-http-backend
// binary. Mirrors the cmd/lethe-gateway/main.go:40
// `var requireGitVersion = config.RequireGitVersion` seam pattern.
//
// SAFETY: tests MUST restore the original via t.Cleanup or
// defer-restore — package-level state is shared across subtests. The
// alternative (per-instance function field) is used by the routing
// layer's dispatchCGI seam; the trade-off here is that capturing the
// constructed *cgi.Handler is simpler when the seam sits one level out
// from the dispatching method.
var serveCGIHandler = func(h *cgi.Handler, w http.ResponseWriter, r *http.Request) {
	h.ServeHTTP(w, r)
}

// cacheGet resolves the single-tenant bare.git path for upstream, selecting the
// auth-carrying cache path ONLY when the resolved auth is non-public (Phase 15).
// A public (zero) auth takes the unchanged cache.Get path so the public clone is
// byte-identical to the pre-Phase-15 behavior; a token repo routes through
// cache.GetWithAuth so the decrypted credential is injected into the clone/fetch.
// The cache key is the CLEAN upstream in both branches — the credential travels
// in auth, never in the key.
func (h *ReadHandler) cacheGet(ctx context.Context, upstream string, auth upstreamAuth) (string, error) {
	if auth.isPublic() {
		return h.cache.Get(ctx, upstream)
	}
	return h.cache.GetWithAuth(ctx, upstream, auth.Type, auth.Credential)
}

// cacheGetForTenant is the tenant-scoped mirror of cacheGet: it selects the
// auth-carrying tenant cache path ONLY when auth is non-public. A public auth
// takes the unchanged cache.GetForTenant path; a token repo routes through
// cache.GetForTenantWithAuth. The tenant-scoped cache key (sha256(tenantID || NUL
// || clean-upstream)) is unaffected — the credential never enters it.
func (h *ReadHandler) cacheGetForTenant(ctx context.Context, tenantID, upstream string, auth upstreamAuth) (string, error) {
	if auth.isPublic() {
		return h.cache.GetForTenant(ctx, tenantID, upstream)
	}
	return h.cache.GetForTenantWithAuth(ctx, tenantID, upstream, auth.Type, auth.Credential)
}

// cacheGetForRepo is the per-repo mirror of cacheGetForTenant (Phase 17): it
// selects the auth-carrying per-repo cache path ONLY when auth is non-public. A
// public auth takes the unchanged cache.GetForRepo path; a token repo routes
// through cache.GetForRepoWithAuth. The per-repo cache key
// (sha256(tenantID || NUL || repoID || NUL || clean-upstream)) is unaffected —
// the credential never enters it. The resolved repoID is what gives the clone its
// own cache entry + per-repo fingerprint so a per-repo toggle takes effect on the
// next clone while no-override repos stay byte-identical to the tenant default.
func (h *ReadHandler) cacheGetForRepo(ctx context.Context, tenantID, repoID, upstream string, auth upstreamAuth) (string, error) {
	if auth.isPublic() {
		return h.cache.GetForRepo(ctx, tenantID, repoID, upstream)
	}
	return h.cache.GetForRepoWithAuth(ctx, tenantID, repoID, upstream, auth.Type, auth.Credential)
}

// serveCGI is the CGI dispatch entry point invoked by routing.go's
// routeRequest (via the per-instance dispatchCGI seam set up in
// gateway.New).
//
// Algorithm:
//  1. Resolve the bare.git path via cache.Get with the inbound request
//     context so client disconnect cancels the upstream refresh too.
//  2. On error: log via shortHash(upstream) and return HTTP 502.
//     git-http-backend is NEVER spawned on this path.
//  3. On success: derive the bare.git parent (cache.MarksDir contract)
//     via filepath.Dir on the returned path — equivalent to
//     h.cache.MarksDir(entry.Upstream) without re-hashing the URL.
//  4. Construct the cgi.Handler with the three D-01 env vars and
//     h.logger.Writer() as Stderr (pipes git-http-backend diagnostics
//     into the access log).
//  5. Dispatch via the serveCGIHandler seam.
func (h *ReadHandler) serveCGI(w http.ResponseWriter, r *http.Request, entry config.RepoEntry, auth upstreamAuth, smartSuffix string) {
	start := time.Now()
	// Public path (the default): cache.Get is byte-identical to the pre-Phase-15
	// behavior. Token path: cache.GetWithAuth threads the decrypted credential to
	// the runner's transient extraHeader injection. The cache key stays the CLEAN
	// upstream in both cases.
	bareRepoPath, err := h.cacheGet(r.Context(), entry.Upstream, auth)
	h.recordAnonymize("", time.Since(start), err)
	if err != nil {
		h.logger.Printf("gateway: cache refresh upstream=%s req_id=%s err=%v",
			shortHash(entry.Upstream),
			reqIDFromContext(r.Context()),
			err,
		)
		http.Error(w, "upstream refresh failed", http.StatusBadGateway)
		return
	}

	// bareRepoParent is the PARENT of bare.git — git-http-backend
	// expects GIT_PROJECT_ROOT + PATH_INFO to resolve to the repo,
	// and PATH_INFO carries the "/bare.git" segment.
	bareRepoParent := filepath.Dir(bareRepoPath)

	handler := &cgi.Handler{
		Path: h.gitHTTPBackendPath,
		Dir:  bareRepoParent,
		Env: []string{
			"GIT_PROJECT_ROOT=" + bareRepoParent,
			"GIT_HTTP_EXPORT_ALL=1",
			"PATH_INFO=/bare.git" + smartSuffix,
		},
		// *log.Logger.Writer() returns an io.Writer that pipes through
		// the logger's prefix/flags. git-http-backend stderr lands in
		// the access log; failures are not silently swallowed.
		Stderr: h.logger.Writer(),
	}
	serveCGIHandler(handler, w, r)
}
