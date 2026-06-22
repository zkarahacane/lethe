// tenant_serve.go implements the tenant-scoped clone/push serve methods
// (Phase 13A). They mirror serveCGI (cgi.go) and servePush (push.go) but resolve
// the bare.git through the TENANT-SCOPED cache (cache.GetForTenant), so two
// tenants cloning the same upstream serve from distinct on-disk bare repos, each
// anonymized with that tenant's own engine.
//
// They are only reached when the tenant data-path is enabled (WithTenantData)
// AND a RepoResolver is wired; the single-tenant serveCGI / servePush paths are
// untouched and byte-identical when the data-path is off.
package gateway

import (
	"net/http"
	"net/http/cgi"
	"path/filepath"
	"time"

	"github.com/zkarahacane/lethe/internal/config"
)

// serveCGITenant is the tenant-scoped mirror of serveCGI. It resolves the
// per-repo bare.git via cache.GetForRepo(tenantID, repoID, upstream) and
// dispatches git-http-backend against that repo. The CGI env vars are identical
// in shape to serveCGI — only the resolved on-disk path differs.
//
// Phase 17: the resolved repoID keys a per-repo cache entry + per-repo
// fingerprint so a per-repo mapping-config toggle takes effect on the next clone
// without affecting other repos in the same tenant. A repo with no override
// resolves to the SAME fingerprint as the tenant default (Alt B byte-identical
// anonymization), in its own on-disk cache directory.
func (h *ReadHandler) serveCGITenant(w http.ResponseWriter, r *http.Request, tenantID, repoID string, entry config.RepoEntry, auth upstreamAuth, smartSuffix string) {
	start := time.Now()
	// Public path: cache.GetForRepo, unchanged shape. Token path: cacheGetForRepo ->
	// cache.GetForRepoWithAuth injects the decrypted credential into the per-repo
	// clone/fetch. The per-repo cache key is unaffected by the credential.
	bareRepoPath, err := h.cacheGetForRepo(r.Context(), tenantID, repoID, entry.Upstream, auth)
	h.recordAnonymize(tenantID, time.Since(start), err)
	if err != nil {
		h.logger.Printf("gateway: tenant cache refresh tenant=%s upstream=%s req_id=%s err=%v",
			tenantID,
			shortHash(entry.Upstream),
			reqIDFromContext(r.Context()),
			err,
		)
		http.Error(w, "upstream refresh failed", http.StatusBadGateway)
		return
	}

	bareRepoParent := filepath.Dir(bareRepoPath)

	handler := &cgi.Handler{
		Path: h.gitHTTPBackendPath,
		Dir:  bareRepoParent,
		Env: []string{
			"GIT_PROJECT_ROOT=" + bareRepoParent,
			"GIT_HTTP_EXPORT_ALL=1",
			"PATH_INFO=/bare.git" + smartSuffix,
		},
		Stderr: h.logger.Writer(),
	}
	serveCGIHandler(handler, w, r)
}

// servePushTenant is the tenant-scoped mirror of servePush. It mirrors the
// servePush steps (identity gate, push-enabled gate, cache.GetForRepo to
// resolve+prepare the per-repo bare.git, dispatch git-http-backend) and ALSO
// records the (tenantID, repoID, upstream) triple keyed by req_id in
// pendingPushTenant so HandlePushEnvelope deanonymizes against the SAME per-repo
// bare.git (the bijection store is shared per-tenant, so deanonymize is correct
// regardless of which repo engine drives it — only the on-disk dir must match).
func (h *ReadHandler) servePushTenant(w http.ResponseWriter, r *http.Request, tenantID, repoID string, entry config.RepoEntry, auth upstreamAuth, smartSuffix string) {
	// D-14 (defense-in-depth): reject a push lacking the client identity header.
	if h.remoteUserHeader != "" && r.Header.Get(h.remoteUserHeader) == "" {
		http.Error(w,
			"remote: lethe: missing client identity header (LETHE_REMOTE_USER_HEADER="+h.remoteUserHeader+")\n",
			http.StatusUnauthorized)
		return
	}

	// Push must be explicitly enabled (a UDS path wired).
	if h.pushSocketPath == "" {
		h.logger.Printf("gateway: push disabled (no socket) tenant=%s upstream=%s req_id=%s",
			tenantID, shortHash(entry.Upstream), reqIDFromContext(r.Context()))
		http.Error(w, "remote: lethe: push disabled", http.StatusServiceUnavailable)
		return
	}

	// Resolve the per-tenant bare.git. cache.GetForTenant also ensures the
	// pre-receive hook + http.receivepack are installed on the tenant's bare.git
	// (the tenant's pipeline.Runner Run success path, same as the single-tenant
	// cache.Get). Phase 15: a token-auth repo routes through cacheGetForRepo ->
	// cache.GetForRepoWithAuth so the per-repo bare-mirror authenticates to the
	// real upstream; a public repo takes the unchanged GetForRepo path.
	bareRepoPath, err := h.cacheGetForRepo(r.Context(), tenantID, repoID, entry.Upstream, auth)
	if err != nil {
		h.logger.Printf("gateway: tenant cache refresh tenant=%s upstream=%s req_id=%s err=%v",
			tenantID,
			shortHash(entry.Upstream),
			reqIDFromContext(r.Context()),
			err,
		)
		http.Error(w, "upstream refresh failed", http.StatusBadGateway)
		return
	}
	bareRepoParent := filepath.Dir(bareRepoPath)

	reqID := reqIDFromContext(r.Context())
	// Store the authenticated client identity (single-tenant-compatible record)
	// AND the tenant routing info, both keyed by req_id. HandlePushEnvelope reads
	// the tenant info to switch to the tenant-scoped reverse path.
	//
	// Identity source mirrors servePush: the proxy-injected header when
	// remoteUserHeader is set, else (PAT-direct topology, header disabled) the
	// authenticated PAT principal, so the audit line stays populated.
	clientIdentity := r.Header.Get(h.remoteUserHeader)
	if h.remoteUserHeader == "" {
		clientIdentity = actorFromCtx(r.Context())
	}
	h.pendingPushClients.Store(reqID, clientIdentity)
	defer h.pendingPushClients.Delete(reqID)
	h.pendingPushTenant.Store(reqID, tenantPushInfo{tenantID: tenantID, repoID: repoID, upstream: entry.Upstream, auth: auth})
	defer h.pendingPushTenant.Delete(reqID)

	handler := &cgi.Handler{
		Path: h.gitHTTPBackendPath,
		Dir:  bareRepoParent,
		Env: []string{
			"GIT_PROJECT_ROOT=" + bareRepoParent,
			"GIT_HTTP_EXPORT_ALL=1",
			"PATH_INFO=/bare.git" + smartSuffix,
			"LETHE_PUSH_SOCKET=" + h.pushSocketPath,
			"LETHE_PUSH_REQ_ID=" + reqID,
		},
		Stderr: h.logger.Writer(),
	}
	serveCGIHandler(handler, w, r)
}
