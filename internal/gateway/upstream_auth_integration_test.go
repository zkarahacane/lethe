// upstream_auth_integration_test.go closes the Phase 15 MGMT-06 gap end-to-end:
// the gateway must use the resolved per-repo upstream credential to authenticate
// the clone/fetch to the REAL upstream — over the LIVE request path, not just the
// unit-level injection seam.
//
// Topology under test (token case):
//
//	git clone (client)
//	  -> httptest gateway (WithRepoResolver -> token-auth ResolvedRepo)
//	     -> routeTenant threads {UpstreamAuthType, Credential}
//	        -> serveCGI -> cache.GetWithAuth -> pipeline.Runner.RunWithAuth
//	           -> git clone --mirror -c http.<base>.extraHeader=Authorization: ...
//	              -> AUTH-REQUIRING HTTPS upstream (git-http-backend behind 401 gate)
//
// The upstream is a real git smart-HTTP server (git-http-backend) wrapped in an
// httptest TLS server that returns 401 unless the exact `Authorization: Basic
// <b64(":"+token)>` header injected by the pipeline is present. A successful
// clone through the gateway therefore PROVES the decrypted credential reached the
// git invocation.
//
// Two assertions guard the contract:
//   - TOKEN repo: clones successfully (the credential authenticated the upstream
//     fetch) AND the content is anonymized.
//   - PUBLIC repo (regression): clones successfully against a NO-AUTH upstream and
//     the upstream observed NO Authorization header — the public path is unchanged.
package gateway_test

import (
	"context"
	"crypto/subtle"
	"encoding/base64"
	"io"
	"log"
	"net/http"
	"net/http/cgi"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zkarahacane/lethe/internal/cache"
	"github.com/zkarahacane/lethe/internal/config"
	"github.com/zkarahacane/lethe/internal/gateway"
)

// authUpstreamResolver is a black-box RepoResolver that maps a single
// "<slug>/<repo>" route to a ResolvedRepo carrying the supplied auth type +
// decrypted credential. It mirrors the production dbRepoResolver output shape
// (UpstreamAuthType + plaintext Credential) without a database.
type authUpstreamResolver struct {
	key        string // "slug/repo"
	upstream   string
	authType   string
	credential []byte
}

func (r *authUpstreamResolver) Resolve(_ context.Context, tenantSlug, repoPath string) (gateway.ResolvedRepo, bool, error) {
	if tenantSlug+"/"+repoPath != r.key {
		return gateway.ResolvedRepo{}, false, nil
	}
	return gateway.ResolvedRepo{
		Upstream:         r.upstream,
		TenantID:         "tid-" + tenantSlug,
		RepoID:           "rid-" + tenantSlug,
		UpstreamAuthType: r.authType,
		Credential:       r.credential,
	}, true, nil
}

// bareMirrorForServing turns a working repo into a bare repo that
// git-http-backend can serve for clone. git-http-backend serves bare repos; a
// non-bare repo cannot be cloned over smart HTTP. http.uploadpack is enabled so
// upload-pack (clone/fetch) is exported. Uses the package-shared runGit helper
// (testhelpers_push_test.go), which fails the test on a non-zero git exit.
func bareMirrorForServing(t *testing.T, srcRepo string) string {
	t.Helper()
	bareParent := t.TempDir()
	bareRepo := filepath.Join(bareParent, "repo.git")
	runGit(t, "", "clone", "--bare", srcRepo, bareRepo)
	runGit(t, bareRepo, "config", "http.uploadpack", "true")
	return bareRepo
}

// authHTTPSUpstream stands up an auth-requiring HTTPS git smart-HTTP server in
// front of bareParent (the PARENT dir of repo.git). When wantToken is non-empty
// every request must carry the exact `Authorization: Basic <b64(":"+token)>`
// header the pipeline injects, else the server returns 401 (and never spawns
// git-http-backend). When wantToken is empty the server is a NO-AUTH upstream
// that records whether any Authorization header was seen (regression assertion).
//
// It returns the *httptest.Server (TLS) and a pointer to the sawAuthHeader flag.
func authHTTPSUpstream(t *testing.T, gitHTTPBackendPath, bareParent string, wantToken []byte) (*httptest.Server, *atomic.Bool) {
	t.Helper()

	var sawAuth atomic.Bool

	var wantHeader string
	if len(wantToken) > 0 {
		wantHeader = "Basic " + base64.StdEncoding.EncodeToString(append([]byte(":"), wantToken...))
	}

	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got := r.Header.Get("Authorization")
		if got != "" {
			sawAuth.Store(true)
		}
		if wantHeader != "" {
			// constant-time compare; reject anything that is not the exact
			// injected credential header.
			if subtle.ConstantTimeCompare([]byte(got), []byte(wantHeader)) != 1 {
				w.Header().Set("WWW-Authenticate", `Basic realm="lethe-test"`)
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
		}
		// Authenticated (or no-auth upstream): serve via git-http-backend. The
		// CGI PATH_INFO is the inbound request path (e.g. /repo.git/info/refs).
		cgiHandler := &cgi.Handler{
			Path: gitHTTPBackendPath,
			Dir:  bareParent,
			Env: []string{
				"GIT_PROJECT_ROOT=" + bareParent,
				"GIT_HTTP_EXPORT_ALL=1",
			},
		}
		cgiHandler.ServeHTTP(w, r)
	})

	srv := httptest.NewTLSServer(handler)
	t.Cleanup(srv.Close)
	return srv, &sawAuth
}

// buildResolverGateway wires a single-tenant-data-path gateway over a
// provider-less cache (cache.New) with a RepoResolver but NO WithTenantData, so
// the SHARED resolver data-path is exercised (routeTenant -> serveCGI ->
// cache.GetWithAuth). This is the path most token repos take in production
// (mapping data-path is opt-in).
func buildResolverGateway(t *testing.T, res gateway.RepoResolver, ttl time.Duration) *tenantGatewayHarness {
	return buildResolverGatewaySeeded(t, res, ttl)
}

// buildResolverGatewaySeeded is buildResolverGateway with the given FQDNs FROZEN
// into the runner's engine store before serving. Phase 26: the clone applies the
// frozen table, so an E2E clone test that asserts anonymized content seeds it.
func buildResolverGatewaySeeded(t *testing.T, res gateway.RepoResolver, ttl time.Duration, seedFQDNs ...string) *tenantGatewayHarness {
	t.Helper()
	gitHTTPBackendPath := resolveGitHTTPBackendOrSkip(t)

	cacheRoot := t.TempDir()
	c, err := cache.New(cacheRoot, ttl, mustSingleRunnerSeeded(t, seedFQDNs...), "upstream-auth-fp-v1")
	require.NoError(t, err)

	cfg := &config.Config{Repos: config.ReposConfig{}}
	logger := log.New(io.Discard, "", 0)

	handler, _ := gateway.New(c, cfg, gitHTTPBackendPath, logger, gateway.WithRepoResolver(res))
	return &tenantGatewayHarness{Handler: handler, Cache: c}
}

// TestGatewayUpstreamAuth_TokenRepoClonesThroughLivePath is the MGMT-06 gap
// closure: a token-auth repo against an AUTH-REQUIRING HTTPS upstream clones
// successfully via the LIVE gateway request path. The upstream rejects with 401
// unless the injected credential header is present, so a successful clone proves
// the decrypted credential threaded routeTenant -> cache.GetWithAuth ->
// Runner.RunWithAuth -> the git invocation.
func TestGatewayUpstreamAuth_TokenRepoClonesThroughLivePath(t *testing.T) {
	gitHTTPBackendPath := resolveGitHTTPBackendOrSkip(t)

	// git accepts the self-signed httptest TLS cert only with verification off.
	// The gateway's pipeline git subprocess inherits this process env.
	t.Setenv("GIT_SSL_NO_VERIFY", "true")

	src := buildTestRepo(t, map[string]string{
		"config.yaml": "endpoint: api.prod.company.internal\n",
	})
	bareRepo := bareMirrorForServing(t, src)
	bareParent := filepath.Dir(bareRepo)

	token := []byte("ghp_live_path_secret_pat")
	upstreamSrv, _ := authHTTPSUpstream(t, gitHTTPBackendPath, bareParent, token)

	// The upstream URL the gateway proxies to — the CLEAN HTTPS URL, no credential.
	upstream := upstreamSrv.URL + "/repo.git"

	res := &authUpstreamResolver{
		key:        "acme/private",
		upstream:   upstream,
		authType:   "token",
		credential: token,
	}

	// Phase 26: freeze the FQDN so the store-driven clone substitutes it.
	h := buildResolverGatewaySeeded(t, res, 0, "api.prod.company.internal")
	srv := httptest.NewServer(h.Handler)
	t.Cleanup(srv.Close)

	// Clone through the gateway. This drives the full live path; success requires
	// the credential to have authenticated the upstream mirror fetch.
	dest := cloneViaGateway(t, srv.URL+"/acme/private")

	// Anonymized content proves the pipeline actually ran (not a passthrough).
	fake := readFakeFQDN(t, filepath.Join(dest, "config.yaml"))
	assert.NotEqual(t, "api.prod.company.internal", fake,
		"the cloned content must be anonymized (pipeline ran)")

	// The credential must NEVER have been written into the persisted git remote of
	// the cached bare mirror (it is injected transiently per-invocation only).
	cachedBare := h.Cache.RepoDir(upstream)
	assertRemoteHasNoCredential(t, cachedBare, string(token))
}

// TestGatewayUpstreamAuth_TokenRepoFailsWithoutCredential is the negative
// control proving the upstream's 401 gate is real: the SAME auth-requiring
// upstream, resolved as PUBLIC (no credential threaded), must FAIL to clone. If
// this clone succeeded it would mean the upstream was not actually enforcing
// auth and the positive test above proved nothing.
func TestGatewayUpstreamAuth_TokenRepoFailsWithoutCredential(t *testing.T) {
	gitHTTPBackendPath := resolveGitHTTPBackendOrSkip(t)
	t.Setenv("GIT_SSL_NO_VERIFY", "true")
	// The gateway's own `git clone --mirror` subprocess inherits this env; with no
	// credential against the 401 upstream it must FAIL FAST (error out) rather than
	// block on an interactive credential prompt for the full HTTP timeout.
	t.Setenv("GIT_TERMINAL_PROMPT", "0")
	t.Setenv("GIT_ASKPASS", "true") // /bin/true: returns empty creds immediately

	src := buildTestRepo(t, map[string]string{
		"config.yaml": "endpoint: api.prod.company.internal\n",
	})
	bareRepo := bareMirrorForServing(t, src)
	bareParent := filepath.Dir(bareRepo)

	token := []byte("ghp_required_but_not_supplied")
	upstreamSrv, _ := authHTTPSUpstream(t, gitHTTPBackendPath, bareParent, token)
	upstream := upstreamSrv.URL + "/repo.git"

	// Resolve as PUBLIC — no credential threaded — against the auth-requiring
	// upstream. The mirror fetch must be rejected (401), so the gateway returns a
	// 502 and the clone fails.
	res := &authUpstreamResolver{
		key:      "acme/private",
		upstream: upstream,
		authType: "public",
	}

	h := buildResolverGateway(t, res, 0)
	srv := httptest.NewServer(h.Handler)
	t.Cleanup(srv.Close)

	dest := t.TempDir()
	cmd := exec.Command("git", "clone", "-q", srv.URL+"/acme/private", dest)
	// pushGitEnv() suppresses the interactive credential prompt so a gateway 502
	// (from the upstream 401) fails the clone fast instead of hanging.
	cmd.Env = pushGitEnv()
	out, err := cmd.CombinedOutput()
	require.Error(t, err,
		"a public-resolved clone against an auth-requiring upstream MUST fail (proves the 401 gate is real); got: %s", out)
}

// TestGatewayUpstreamAuth_PublicRepoNoAuthHeader is the regression guard: a
// PUBLIC repo against a NO-AUTH upstream clones successfully via the live path
// AND the upstream observed NO Authorization header — the public path is
// byte-for-byte unchanged (no credential, no injected header).
func TestGatewayUpstreamAuth_PublicRepoNoAuthHeader(t *testing.T) {
	gitHTTPBackendPath := resolveGitHTTPBackendOrSkip(t)
	t.Setenv("GIT_SSL_NO_VERIFY", "true")

	src := buildTestRepo(t, map[string]string{
		"config.yaml": "endpoint: api.prod.company.internal\n",
	})
	bareRepo := bareMirrorForServing(t, src)
	bareParent := filepath.Dir(bareRepo)

	// wantToken empty => NO-AUTH upstream that records whether any Authorization
	// header arrived.
	upstreamSrv, sawAuth := authHTTPSUpstream(t, gitHTTPBackendPath, bareParent, nil)
	upstream := upstreamSrv.URL + "/repo.git"

	res := &authUpstreamResolver{
		key:      "acme/oss",
		upstream: upstream,
		authType: "public",
	}

	// Phase 26: freeze the FQDN so the store-driven clone substitutes it.
	h := buildResolverGatewaySeeded(t, res, 0, "api.prod.company.internal")
	srv := httptest.NewServer(h.Handler)
	t.Cleanup(srv.Close)

	dest := cloneViaGateway(t, srv.URL+"/acme/oss")

	fake := readFakeFQDN(t, filepath.Join(dest, "config.yaml"))
	assert.NotEqual(t, "api.prod.company.internal", fake, "public clone content must be anonymized")

	assert.False(t, sawAuth.Load(),
		"a public repo must send NO Authorization header to the upstream (public path unchanged)")
}

// assertRemoteHasNoCredential reads the cached bare mirror's git config and
// asserts the credential never landed in the persisted remote URL or any config
// value (T-15-11 / D-04: the credential is transient per-invocation only).
func assertRemoteHasNoCredential(t *testing.T, bareRepo, secret string) {
	t.Helper()
	cfgPath := filepath.Join(bareRepo, "config")
	data, err := os.ReadFile(cfgPath)
	require.NoError(t, err, "cached bare mirror must have a git config")
	assert.NotContains(t, string(data), secret,
		"the credential must NEVER be persisted into the bare mirror git config/remote")
	// Defense in depth: also assert no extraHeader was persisted to config.
	assert.False(t, strings.Contains(string(data), "extraHeader"),
		"the transient extraHeader must NOT be persisted into the bare mirror git config")
}
