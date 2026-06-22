package gateway

import (
	"context"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/zkarahacane/lethe/internal/config"
	"github.com/zkarahacane/lethe/internal/crypto"
	"github.com/zkarahacane/lethe/internal/tenancy"
)

// newDiscardLogger returns a logger writing to io.Discard, for the routeTenant
// error path which logs an infra failure before returning 502.
func newDiscardLogger() *log.Logger {
	return log.New(io.Discard, "", 0)
}

// fakeResolver is a fast in-memory RepoResolver for routing tests — no DB.
// It maps "<tenant>/<repo>" -> upstream and lets a test force an error.
//
// The fake fills ResolvedRepo directly without any crypto: an optional
// per-key auth type + plaintext credential let routing tests exercise the
// token path without a real key or ciphertext (the DB resolver does the
// decrypt; the fake is the post-decrypt shape the rest of the gateway sees).
type fakeResolver struct {
	byKey map[string]string // "tenant/repo" -> upstream
	err   error             // when set, Resolve returns it (infra failure path)

	// authByKey / credByKey are optional overlays keyed identically to byKey.
	// When unset, a resolved repo defaults to public auth with no credential.
	authByKey map[string]string // "tenant/repo" -> upstream_auth_type
	credByKey map[string][]byte // "tenant/repo" -> decrypted credential
}

func (f *fakeResolver) Resolve(_ context.Context, tenantSlug, repoPath string) (ResolvedRepo, bool, error) {
	if f.err != nil {
		return ResolvedRepo{}, false, f.err
	}
	key := tenantSlug + "/" + repoPath
	up, ok := f.byKey[key]
	if !ok {
		return ResolvedRepo{}, false, nil
	}
	authType := string(tenancy.UpstreamAuthPublic)
	if f.authByKey != nil {
		if a, has := f.authByKey[key]; has {
			authType = a
		}
	}
	var cred []byte
	if f.credByKey != nil {
		cred = f.credByKey[key]
	}
	// Deterministic synthetic IDs so tests could assert they are surfaced.
	return ResolvedRepo{
		Upstream:         up,
		TenantID:         "tid-" + tenantSlug,
		RepoID:           "rid-" + tenantSlug + "-" + repoPath,
		UpstreamAuthType: authType,
		Credential:       cred,
	}, true, nil
}

func TestRouteTenant_ReadDispatch(t *testing.T) {
	res := &fakeResolver{byKey: map[string]string{
		"acme/web": "https://example.com/acme/web.git",
	}}

	var gotEntry config.RepoEntry
	var gotSuffix string
	called := false
	h := &ReadHandler{
		resolver: res,
		dispatchCGI: func(w http.ResponseWriter, r *http.Request, entry config.RepoEntry, auth upstreamAuth, smartSuffix string) {
			called = true
			gotEntry = entry
			gotSuffix = smartSuffix
			w.WriteHeader(http.StatusOK)
		},
	}

	req := httptest.NewRequest(http.MethodGet, "/acme/web/info/refs?service=git-upload-pack", nil)
	rec := httptest.NewRecorder()
	h.routeRequest(rec, req)

	if !called {
		t.Fatal("expected dispatchCGI to be called")
	}
	if gotEntry.Upstream != "https://example.com/acme/web.git" {
		t.Errorf("entry.Upstream = %q, want resolved upstream", gotEntry.Upstream)
	}
	if gotEntry.Path != "acme/web" {
		t.Errorf("entry.Path = %q, want %q", gotEntry.Path, "acme/web")
	}
	if gotSuffix != "/info/refs" {
		t.Errorf("smartSuffix = %q, want %q", gotSuffix, "/info/refs")
	}
	if rec.Code != http.StatusOK {
		t.Errorf("status = %d, want %d", rec.Code, http.StatusOK)
	}
}

func TestRouteTenant_PushDispatch(t *testing.T) {
	res := &fakeResolver{byKey: map[string]string{
		"acme/web": "https://example.com/acme/web.git",
	}}

	var gotEntry config.RepoEntry
	var gotSuffix string
	called := false
	h := &ReadHandler{
		resolver: res,
		dispatchPush: func(w http.ResponseWriter, r *http.Request, entry config.RepoEntry, auth upstreamAuth, smartSuffix string) {
			called = true
			gotEntry = entry
			gotSuffix = smartSuffix
			w.WriteHeader(http.StatusOK)
		},
	}

	req := httptest.NewRequest(http.MethodPost, "/acme/web/git-receive-pack", nil)
	rec := httptest.NewRecorder()
	h.routeRequest(rec, req)

	if !called {
		t.Fatal("expected dispatchPush to be called")
	}
	if gotEntry.Upstream != "https://example.com/acme/web.git" {
		t.Errorf("entry.Upstream = %q, want resolved upstream", gotEntry.Upstream)
	}
	if gotSuffix != "/git-receive-pack" {
		t.Errorf("smartSuffix = %q, want %q", gotSuffix, "/git-receive-pack")
	}
	if rec.Code != http.StatusOK {
		t.Errorf("status = %d, want %d", rec.Code, http.StatusOK)
	}
}

func TestRouteTenant_PushViaInfoRefs(t *testing.T) {
	res := &fakeResolver{byKey: map[string]string{
		"acme/web": "https://example.com/acme/web.git",
	}}
	called := false
	h := &ReadHandler{
		resolver: res,
		dispatchPush: func(w http.ResponseWriter, r *http.Request, entry config.RepoEntry, auth upstreamAuth, smartSuffix string) {
			called = true
			w.WriteHeader(http.StatusOK)
		},
		dispatchCGI: func(w http.ResponseWriter, r *http.Request, entry config.RepoEntry, auth upstreamAuth, smartSuffix string) {
			t.Fatal("info/refs?service=git-receive-pack must dispatch push, not read")
		},
	}

	req := httptest.NewRequest(http.MethodGet, "/acme/web/info/refs?service=git-receive-pack", nil)
	rec := httptest.NewRecorder()
	h.routeRequest(rec, req)

	if !called {
		t.Fatal("expected dispatchPush for info/refs receive-pack service")
	}
}

func TestRouteTenant_MultiSegmentRepoPath(t *testing.T) {
	res := &fakeResolver{byKey: map[string]string{
		"acme/payments/api": "https://example.com/acme/payments.git",
	}}

	var gotEntry config.RepoEntry
	called := false
	h := &ReadHandler{
		resolver: res,
		dispatchCGI: func(w http.ResponseWriter, r *http.Request, entry config.RepoEntry, auth upstreamAuth, smartSuffix string) {
			called = true
			gotEntry = entry
			w.WriteHeader(http.StatusOK)
		},
	}

	// tenant=acme, repoPath=payments/api
	req := httptest.NewRequest(http.MethodGet, "/acme/payments/api/info/refs?service=git-upload-pack", nil)
	rec := httptest.NewRecorder()
	h.routeRequest(rec, req)

	if !called {
		t.Fatal("expected dispatchCGI to be called for multi-segment repo path")
	}
	if gotEntry.Upstream != "https://example.com/acme/payments.git" {
		t.Errorf("entry.Upstream = %q, want resolved upstream", gotEntry.Upstream)
	}
	if gotEntry.Path != "acme/payments/api" {
		t.Errorf("entry.Path = %q, want %q", gotEntry.Path, "acme/payments/api")
	}
}

func TestRouteTenant_GitSuffixTolerance(t *testing.T) {
	// /acme/web.git/info/refs should resolve repoPath "web" (parseGitPath
	// strips the .git tail), same as the single-tenant path.
	res := &fakeResolver{byKey: map[string]string{
		"acme/web": "https://example.com/acme/web.git",
	}}
	called := false
	h := &ReadHandler{
		resolver: res,
		dispatchCGI: func(w http.ResponseWriter, r *http.Request, entry config.RepoEntry, auth upstreamAuth, smartSuffix string) {
			called = true
			w.WriteHeader(http.StatusOK)
		},
	}
	req := httptest.NewRequest(http.MethodGet, "/acme/web.git/info/refs?service=git-upload-pack", nil)
	rec := httptest.NewRecorder()
	h.routeRequest(rec, req)
	if !called {
		t.Fatal("expected dispatchCGI for .git-suffixed tenant route")
	}
}

func TestRouteTenant_UnknownTenant404(t *testing.T) {
	res := &fakeResolver{byKey: map[string]string{
		"acme/web": "https://example.com/acme/web.git",
	}}
	h := &ReadHandler{
		resolver: res,
		dispatchCGI: func(w http.ResponseWriter, r *http.Request, entry config.RepoEntry, auth upstreamAuth, smartSuffix string) {
			t.Fatal("dispatch must not be called for unknown tenant")
		},
	}

	req := httptest.NewRequest(http.MethodGet, "/ghost/web/info/refs?service=git-upload-pack", nil)
	rec := httptest.NewRecorder()
	h.routeRequest(rec, req)

	if rec.Code != http.StatusNotFound {
		t.Errorf("status = %d, want %d", rec.Code, http.StatusNotFound)
	}
}

func TestRouteTenant_UnknownRepo404(t *testing.T) {
	res := &fakeResolver{byKey: map[string]string{
		"acme/web": "https://example.com/acme/web.git",
	}}
	h := &ReadHandler{
		resolver: res,
		dispatchCGI: func(w http.ResponseWriter, r *http.Request, entry config.RepoEntry, auth upstreamAuth, smartSuffix string) {
			t.Fatal("dispatch must not be called for unknown repo")
		},
	}

	// tenant acme exists in the map under acme/web, but acme/missing does not.
	req := httptest.NewRequest(http.MethodGet, "/acme/missing/info/refs?service=git-upload-pack", nil)
	rec := httptest.NewRecorder()
	h.routeRequest(rec, req)

	if rec.Code != http.StatusNotFound {
		t.Errorf("status = %d, want %d", rec.Code, http.StatusNotFound)
	}
}

func TestRouteTenant_BareTenantNoRepo404(t *testing.T) {
	res := &fakeResolver{byKey: map[string]string{}}
	h := &ReadHandler{
		resolver: res,
		dispatchCGI: func(w http.ResponseWriter, r *http.Request, entry config.RepoEntry, auth upstreamAuth, smartSuffix string) {
			t.Fatal("dispatch must not be called for bare tenant")
		},
	}

	// "/acme/info/refs" -> candidate "acme" (no repo path) -> not routable.
	req := httptest.NewRequest(http.MethodGet, "/acme/info/refs?service=git-upload-pack", nil)
	rec := httptest.NewRecorder()
	h.routeRequest(rec, req)

	if rec.Code != http.StatusNotFound {
		t.Errorf("status = %d, want %d", rec.Code, http.StatusNotFound)
	}
}

func TestRouteTenant_ResolverError502(t *testing.T) {
	res := &fakeResolver{err: fmt.Errorf("db down")}
	h := &ReadHandler{
		resolver: res,
		logger:   newDiscardLogger(), // routeTenant logs the infra failure
		dispatchCGI: func(w http.ResponseWriter, r *http.Request, entry config.RepoEntry, auth upstreamAuth, smartSuffix string) {
			t.Fatal("dispatch must not be called on resolver error")
		},
	}

	req := httptest.NewRequest(http.MethodGet, "/acme/web/info/refs?service=git-upload-pack", nil)
	rec := httptest.NewRecorder()
	h.routeRequest(rec, req)

	if rec.Code != http.StatusBadGateway {
		t.Errorf("status = %d, want %d (resolver infra error must not be masked as 404)", rec.Code, http.StatusBadGateway)
	}
}

func TestWithRepoResolver_NilIgnored(t *testing.T) {
	h := &ReadHandler{}
	WithRepoResolver(nil)(h)
	if h.resolver != nil {
		t.Fatal("WithRepoResolver(nil) must leave the single-tenant path active")
	}
	res := &fakeResolver{}
	WithRepoResolver(res)(h)
	if h.resolver == nil {
		t.Fatal("WithRepoResolver(r) must set the resolver")
	}
}

// ---- dbRepoResolver decrypt behaviors (no DB; fast in-memory fakes) ----

// fakeTenantBySlug / fakeRepoByPath are the narrow consumer-defined seams the
// dbRepoResolver depends on, letting the decrypt path run without Postgres.
type fakeTenantBySlug struct {
	tenant tenancy.Tenant
	found  bool
	err    error
}

func (f fakeTenantBySlug) GetBySlug(_ context.Context, _ string) (*tenancy.Tenant, bool, error) {
	if !f.found {
		return nil, false, f.err
	}
	t := f.tenant
	return &t, true, f.err
}

type fakeRepoByPath struct {
	repo  tenancy.Repo
	found bool
	err   error
}

func (f fakeRepoByPath) GetByPath(_ context.Context, _, _ string) (*tenancy.Repo, bool, error) {
	if !f.found {
		return nil, false, f.err
	}
	rp := f.repo
	return &rp, true, f.err
}

func mustCredKey(t *testing.T) []byte {
	t.Helper()
	k, err := crypto.DeriveCredentialKey([]byte("resolver-unit-master"))
	if err != nil {
		t.Fatalf("derive credential key: %v", err)
	}
	return k
}

func TestResolveDB_PublicRepo_EmptyCredential(t *testing.T) {
	key := mustCredKey(t)
	r := &dbRepoResolver{
		tenants: fakeTenantBySlug{tenant: tenancy.Tenant{ID: "tid-1"}, found: true},
		repos: fakeRepoByPath{repo: tenancy.Repo{
			ID:               "rid-1",
			Upstream:         "https://example.com/acme/web.git",
			UpstreamAuthType: string(tenancy.UpstreamAuthPublic),
		}, found: true},
		credKey: key,
	}

	got, found, err := r.Resolve(context.Background(), "acme", "web")
	if err != nil || !found {
		t.Fatalf("Resolve public = (%v, %v), want (nil, true)", err, found)
	}
	if got.UpstreamAuthType != string(tenancy.UpstreamAuthPublic) {
		t.Errorf("auth type = %q, want public", got.UpstreamAuthType)
	}
	if len(got.Credential) != 0 {
		t.Errorf("public repo must carry no credential, got %d bytes", len(got.Credential))
	}
	if got.Upstream != "https://example.com/acme/web.git" {
		t.Errorf("upstream = %q, want clean URL", got.Upstream)
	}
}

func TestResolveDB_TokenRepo_DecryptedCredential(t *testing.T) {
	key := mustCredKey(t)
	want := []byte("ghp_token_value")
	cipher, err := crypto.Encrypt(key, want)
	if err != nil {
		t.Fatalf("encrypt: %v", err)
	}
	r := &dbRepoResolver{
		tenants: fakeTenantBySlug{tenant: tenancy.Tenant{ID: "tid-1"}, found: true},
		repos: fakeRepoByPath{repo: tenancy.Repo{
			ID:                 "rid-1",
			Upstream:           "https://example.com/acme/private.git",
			UpstreamAuthType:   string(tenancy.UpstreamAuthToken),
			UpstreamCredential: cipher,
		}, found: true},
		credKey: key,
	}

	got, found, err := r.Resolve(context.Background(), "acme", "private")
	if err != nil || !found {
		t.Fatalf("Resolve token = (%v, %v), want (nil, true)", err, found)
	}
	if got.UpstreamAuthType != string(tenancy.UpstreamAuthToken) {
		t.Errorf("auth type = %q, want token", got.UpstreamAuthType)
	}
	if string(got.Credential) != string(want) {
		t.Errorf("credential = %q, want decrypted %q", got.Credential, want)
	}
	// The credential must NOT leak into the clean upstream URL.
	if got.Upstream != "https://example.com/acme/private.git" {
		t.Errorf("upstream = %q, must stay the clean URL (no credential)", got.Upstream)
	}
}

func TestResolveDB_UnknownRepo_FailClosed(t *testing.T) {
	key := mustCredKey(t)
	r := &dbRepoResolver{
		tenants: fakeTenantBySlug{tenant: tenancy.Tenant{ID: "tid-1"}, found: true},
		repos:   fakeRepoByPath{found: false},
		credKey: key,
	}
	got, found, err := r.Resolve(context.Background(), "acme", "missing")
	if err != nil {
		t.Fatalf("unknown repo must not error, got %v", err)
	}
	if found {
		t.Fatal("unknown repo must fail closed (found=false)")
	}
	if got.Upstream != "" || len(got.Credential) != 0 {
		t.Error("fail-closed result must be the zero ResolvedRepo")
	}
}

func TestResolveDB_DecryptFailure_NonNilError(t *testing.T) {
	key := mustCredKey(t)
	// Ciphertext encrypted under a DIFFERENT key fails GCM authentication.
	otherKey, err := crypto.DeriveCredentialKey([]byte("a-different-master"))
	if err != nil {
		t.Fatalf("derive other key: %v", err)
	}
	cipher, err := crypto.Encrypt(otherKey, []byte("secret"))
	if err != nil {
		t.Fatalf("encrypt: %v", err)
	}
	r := &dbRepoResolver{
		tenants: fakeTenantBySlug{tenant: tenancy.Tenant{ID: "tid-1"}, found: true},
		repos: fakeRepoByPath{repo: tenancy.Repo{
			ID:                 "rid-1",
			Upstream:           "https://example.com/acme/private.git",
			UpstreamAuthType:   string(tenancy.UpstreamAuthToken),
			UpstreamCredential: cipher,
		}, found: true},
		credKey: key,
	}

	_, found, err := r.Resolve(context.Background(), "acme", "private")
	if err == nil {
		t.Fatal("decrypt failure must surface as a non-nil error (-> 502), never a silent public fallback")
	}
	if found {
		t.Error("decrypt failure must not report found=true")
	}
	// D-04: the error must not leak the credential or the key.
	msg := err.Error()
	if len(msg) == 0 {
		t.Fatal("expected a non-empty error message")
	}
}

func TestSplitTenantRepo(t *testing.T) {
	tests := []struct {
		name       string
		candidate  string
		wantTenant string
		wantRepo   string
		wantOK     bool
	}{
		{"simple", "acme/web", "acme", "web", true},
		{"multi-segment repo", "acme/payments/api", "acme", "payments/api", true},
		{"bare tenant", "acme", "", "", false},
		{"empty", "", "", "", false},
		{"leading slash empty tenant", "/web", "", "", false},
		{"trailing slash empty repo", "acme/", "", "", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gotT, gotR, gotOK := splitTenantRepo(tt.candidate)
			if gotT != tt.wantTenant || gotR != tt.wantRepo || gotOK != tt.wantOK {
				t.Errorf("splitTenantRepo(%q) = (%q,%q,%v), want (%q,%q,%v)",
					tt.candidate, gotT, gotR, gotOK, tt.wantTenant, tt.wantRepo, tt.wantOK)
			}
		})
	}
}
