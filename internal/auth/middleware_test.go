package auth

import (
	"bytes"
	"context"
	"encoding/base64"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zkarahacane/lethe/internal/tenancy"
)

// fakeResolver is an in-memory TokenResolver keyed by token hash, making the
// suite hermetic (no Postgres). It records TouchLastUsed calls and can be
// configured to fail them, to prove failures never block the request.
type fakeResolver struct {
	byHash      map[string]resolved
	touched     []string
	touchErr    error
	findErr     error
	findErrHash string
}

type resolved struct {
	token  *tenancy.Token
	user   *tenancy.User
	tenant *tenancy.Tenant
}

func (f *fakeResolver) FindByHash(_ context.Context, hash string) (*tenancy.Token, *tenancy.User, *tenancy.Tenant, error) {
	if f.findErr != nil && (f.findErrHash == "" || f.findErrHash == hash) {
		return nil, nil, nil, f.findErr
	}
	r, ok := f.byHash[hash]
	if !ok {
		return nil, nil, nil, nil
	}
	return r.token, r.user, r.tenant, nil
}

func (f *fakeResolver) TouchLastUsed(_ context.Context, id string, _ time.Time) error {
	f.touched = append(f.touched, id)
	return f.touchErr
}

// fixture wires a single valid token into a fakeResolver and returns the raw
// token plus the resolver. The token expires one hour from baseTime.
func fixture(t *testing.T, baseTime time.Time) (raw string, hash string, res *fakeResolver) {
	t.Helper()
	raw, err := tenancy.GenerateToken()
	require.NoError(t, err)
	hash = tenancy.HashToken(raw)

	exp := baseTime.Add(time.Hour)
	tok := &tenancy.Token{
		ID:        "tok-1",
		UserID:    "user-1",
		TokenHash: hash,
		Name:      "ci",
		Scopes:    []string{"clone", "push"},
		ExpiresAt: &exp,
		CreatedAt: baseTime,
	}
	usr := &tenancy.User{ID: "user-1", TenantID: "tenant-1", Email: "dev@acme.test", Role: "member", CreatedAt: baseTime}
	ten := &tenancy.Tenant{ID: "tenant-1", Slug: "acme", Name: "Acme Inc", CreatedAt: baseTime}

	res = &fakeResolver{byHash: map[string]resolved{hash: {token: tok, user: usr, tenant: ten}}}
	return raw, hash, res
}

// capturingNext records whether the wrapped handler ran and what Principal it
// saw, then writes 200.
type capturingNext struct {
	called    bool
	principal *Principal
	hadP      bool
}

func (c *capturingNext) handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c.called = true
		c.principal, c.hadP = FromContext(r.Context())
		w.WriteHeader(http.StatusOK)
	})
}

func basicAuthHeader(user, pass string) string {
	return "Basic " + base64.StdEncoding.EncodeToString([]byte(user+":"+pass))
}

func TestMiddleware_ValidTokenBasicPassword(t *testing.T) {
	now := time.Date(2026, 5, 30, 12, 0, 0, 0, time.UTC)
	raw, _, res := fixture(t, now)

	next := &capturingNext{}
	mw := Middleware(res, WithClock(func() time.Time { return now }))

	req := httptest.NewRequest(http.MethodGet, "/acme/repo.git/info/refs?service=git-upload-pack", nil)
	req.Header.Set("Authorization", basicAuthHeader("git", raw))
	rr := httptest.NewRecorder()

	mw(next.handler()).ServeHTTP(rr, req)

	require.Equal(t, http.StatusOK, rr.Code)
	require.True(t, next.called, "next must be invoked on valid token")
	require.True(t, next.hadP, "principal must be in context")
	assert.Equal(t, "user-1", next.principal.User.ID)
	assert.Equal(t, "tenant-1", next.principal.Tenant.ID)
	assert.Equal(t, "acme", next.principal.Tenant.Slug)
	assert.Equal(t, []string{"tok-1"}, res.touched, "last-used must be stamped")
}

func TestMiddleware_ValidTokenBasicUsername(t *testing.T) {
	now := time.Date(2026, 5, 30, 12, 0, 0, 0, time.UTC)
	raw, _, res := fixture(t, now)

	next := &capturingNext{}
	mw := Middleware(res, WithClock(func() time.Time { return now }))

	// Token in the username field, empty password (https://<token>@host form).
	req := httptest.NewRequest(http.MethodGet, "/x", nil)
	req.Header.Set("Authorization", basicAuthHeader(raw, ""))
	rr := httptest.NewRecorder()

	mw(next.handler()).ServeHTTP(rr, req)

	require.Equal(t, http.StatusOK, rr.Code)
	require.True(t, next.hadP)
	assert.Equal(t, "tenant-1", next.principal.Tenant.ID)
}

func TestMiddleware_ValidTokenBearerAndTokenScheme(t *testing.T) {
	now := time.Date(2026, 5, 30, 12, 0, 0, 0, time.UTC)

	for _, scheme := range []string{"Bearer", "bearer", "token", "TOKEN"} {
		t.Run(scheme, func(t *testing.T) {
			raw, _, res := fixture(t, now)
			next := &capturingNext{}
			mw := Middleware(res, WithClock(func() time.Time { return now }))

			req := httptest.NewRequest(http.MethodGet, "/x", nil)
			req.Header.Set("Authorization", scheme+" "+raw)
			rr := httptest.NewRecorder()

			mw(next.handler()).ServeHTTP(rr, req)

			require.Equal(t, http.StatusOK, rr.Code)
			require.True(t, next.hadP)
			assert.Equal(t, "tenant-1", next.principal.Tenant.ID)
		})
	}
}

func TestMiddleware_MissingCredential(t *testing.T) {
	now := time.Date(2026, 5, 30, 12, 0, 0, 0, time.UTC)
	_, _, res := fixture(t, now)

	next := &capturingNext{}
	mw := Middleware(res, WithClock(func() time.Time { return now }))

	req := httptest.NewRequest(http.MethodGet, "/x", nil)
	rr := httptest.NewRecorder()

	mw(next.handler()).ServeHTTP(rr, req)

	require.Equal(t, http.StatusUnauthorized, rr.Code)
	assert.False(t, next.called, "next must not run without credential")
	assert.Equal(t, `Basic realm="lethe"`, rr.Header().Get("WWW-Authenticate"))
}

func TestMiddleware_UnknownToken(t *testing.T) {
	now := time.Date(2026, 5, 30, 12, 0, 0, 0, time.UTC)
	_, _, res := fixture(t, now)

	// A well-formed but unregistered token.
	other, err := tenancy.GenerateToken()
	require.NoError(t, err)

	next := &capturingNext{}
	mw := Middleware(res, WithClock(func() time.Time { return now }))

	req := httptest.NewRequest(http.MethodGet, "/x", nil)
	req.Header.Set("Authorization", "Bearer "+other)
	rr := httptest.NewRecorder()

	mw(next.handler()).ServeHTTP(rr, req)

	require.Equal(t, http.StatusUnauthorized, rr.Code)
	assert.False(t, next.called)
	assert.Equal(t, `Basic realm="lethe"`, rr.Header().Get("WWW-Authenticate"))
}

func TestMiddleware_ExpiredVsNonExpired(t *testing.T) {
	base := time.Date(2026, 5, 30, 12, 0, 0, 0, time.UTC)
	raw, _, res := fixture(t, base) // token expires at base+1h

	// Clock after expiry → 401.
	expiredClock := func() time.Time { return base.Add(2 * time.Hour) }
	nextExpired := &capturingNext{}
	mwExpired := Middleware(res, WithClock(expiredClock))

	reqE := httptest.NewRequest(http.MethodGet, "/x", nil)
	reqE.Header.Set("Authorization", "Bearer "+raw)
	rrE := httptest.NewRecorder()
	mwExpired(nextExpired.handler()).ServeHTTP(rrE, reqE)

	require.Equal(t, http.StatusUnauthorized, rrE.Code, "expired token must be rejected")
	assert.False(t, nextExpired.called)
	assert.Equal(t, `Basic realm="lethe"`, rrE.Header().Get("WWW-Authenticate"))

	// Same data, clock before expiry → 200.
	okClock := func() time.Time { return base.Add(30 * time.Minute) }
	nextOK := &capturingNext{}
	mwOK := Middleware(res, WithClock(okClock))

	reqO := httptest.NewRequest(http.MethodGet, "/x", nil)
	reqO.Header.Set("Authorization", "Bearer "+raw)
	rrO := httptest.NewRecorder()
	mwOK(nextOK.handler()).ServeHTTP(rrO, reqO)

	require.Equal(t, http.StatusOK, rrO.Code, "non-expired token must pass")
	assert.True(t, nextOK.called)
}

func TestMiddleware_NoExpiryNeverExpires(t *testing.T) {
	base := time.Date(2026, 5, 30, 12, 0, 0, 0, time.UTC)
	raw, err := tenancy.GenerateToken()
	require.NoError(t, err)
	hash := tenancy.HashToken(raw)

	tok := &tenancy.Token{ID: "tok-2", UserID: "u", TokenHash: hash, Name: "perm", ExpiresAt: nil, CreatedAt: base}
	usr := &tenancy.User{ID: "u", TenantID: "t", Email: "a@b.c", Role: "member", CreatedAt: base}
	ten := &tenancy.Tenant{ID: "t", Slug: "s", Name: "n", CreatedAt: base}
	res := &fakeResolver{byHash: map[string]resolved{hash: {token: tok, user: usr, tenant: ten}}}

	next := &capturingNext{}
	farFuture := func() time.Time { return base.Add(100 * 365 * 24 * time.Hour) }
	mw := Middleware(res, WithClock(farFuture))

	req := httptest.NewRequest(http.MethodGet, "/x", nil)
	req.Header.Set("Authorization", "Bearer "+raw)
	rr := httptest.NewRecorder()
	mw(next.handler()).ServeHTTP(rr, req)

	require.Equal(t, http.StatusOK, rr.Code, "token with nil ExpiresAt must never expire")
	assert.True(t, next.called)
}

func TestMiddleware_TouchLastUsedFailureDoesNotBlock(t *testing.T) {
	now := time.Date(2026, 5, 30, 12, 0, 0, 0, time.UTC)
	raw, _, res := fixture(t, now)
	res.touchErr = assertErr("touch boom")

	next := &capturingNext{}
	var buf bytes.Buffer
	mw := Middleware(res,
		WithClock(func() time.Time { return now }),
		WithLogger(log.New(&buf, "", 0)),
	)

	req := httptest.NewRequest(http.MethodGet, "/x", nil)
	req.Header.Set("Authorization", "Bearer "+raw)
	rr := httptest.NewRecorder()
	mw(next.handler()).ServeHTTP(rr, req)

	require.Equal(t, http.StatusOK, rr.Code, "touch failure must not block request")
	assert.True(t, next.called)
}

func TestMiddleware_ResolverErrorYields401(t *testing.T) {
	now := time.Date(2026, 5, 30, 12, 0, 0, 0, time.UTC)
	raw, _, res := fixture(t, now)
	res.findErr = assertErr("db down")

	next := &capturingNext{}
	mw := Middleware(res, WithClock(func() time.Time { return now }))

	req := httptest.NewRequest(http.MethodGet, "/x", nil)
	req.Header.Set("Authorization", "Bearer "+raw)
	rr := httptest.NewRecorder()
	mw(next.handler()).ServeHTTP(rr, req)

	require.Equal(t, http.StatusUnauthorized, rr.Code)
	assert.False(t, next.called)
}

// TestMiddleware_TokenNeverLogged asserts the raw token and its hex hash never
// appear in the middleware logger output across success and every rejection
// path.
func TestMiddleware_TokenNeverLogged(t *testing.T) {
	now := time.Date(2026, 5, 30, 12, 0, 0, 0, time.UTC)

	check := func(t *testing.T, name string, buildReq func(raw string) *http.Request, res *fakeResolver, raw, hash string, clock func() time.Time) {
		t.Run(name, func(t *testing.T) {
			var buf bytes.Buffer
			mw := Middleware(res, WithClock(clock), WithLogger(log.New(&buf, "", log.LstdFlags)))
			next := &capturingNext{}
			mw(next.handler()).ServeHTTP(httptest.NewRecorder(), buildReq(raw))

			out := buf.String()
			assert.NotContains(t, out, raw, "raw token must never be logged")
			if hash != "" {
				assert.NotContains(t, out, hash, "token hash must never be logged")
			}
		})
	}

	// success
	{
		raw, hash, res := fixture(t, now)
		check(t, "success",
			func(raw string) *http.Request {
				r := httptest.NewRequest(http.MethodGet, "/x", nil)
				r.Header.Set("Authorization", "Bearer "+raw)
				return r
			}, res, raw, hash, func() time.Time { return now })
	}
	// unknown token
	{
		_, _, res := fixture(t, now)
		other, err := tenancy.GenerateToken()
		require.NoError(t, err)
		check(t, "unknown",
			func(raw string) *http.Request {
				r := httptest.NewRequest(http.MethodGet, "/x", nil)
				r.Header.Set("Authorization", "Bearer "+raw)
				return r
			}, res, other, tenancy.HashToken(other), func() time.Time { return now })
	}
	// expired token
	{
		raw, hash, res := fixture(t, now)
		check(t, "expired",
			func(raw string) *http.Request {
				r := httptest.NewRequest(http.MethodGet, "/x", nil)
				r.Header.Set("Authorization", "Bearer "+raw)
				return r
			}, res, raw, hash, func() time.Time { return now.Add(2 * time.Hour) })
	}
	// missing credential (no token to leak, but assert nothing odd is logged)
	{
		_, _, res := fixture(t, now)
		check(t, "missing",
			func(string) *http.Request {
				return httptest.NewRequest(http.MethodGet, "/x", nil)
			}, res, "lethe_unused_marker", "", func() time.Time { return now })
	}
}

func TestMiddleware_TenantResolvedFromToken(t *testing.T) {
	now := time.Date(2026, 5, 30, 12, 0, 0, 0, time.UTC)
	raw, _, res := fixture(t, now)

	next := &capturingNext{}
	mw := Middleware(res, WithClock(func() time.Time { return now }))

	req := httptest.NewRequest(http.MethodGet, "/x", nil)
	req.Header.Set("Authorization", "Bearer "+raw)
	mw(next.handler()).ServeHTTP(httptest.NewRecorder(), req)

	require.True(t, next.hadP)
	assert.Equal(t, "tenant-1", next.principal.Tenant.ID)
	assert.Equal(t, "acme", next.principal.Tenant.Slug)
	assert.Equal(t, "tok-1", next.principal.Token.ID)
}

func TestContextRoundTrip(t *testing.T) {
	p := &Principal{
		Token:  &tenancy.Token{ID: "t"},
		User:   &tenancy.User{ID: "u"},
		Tenant: &tenancy.Tenant{ID: "n"},
	}
	ctx := NewContext(context.Background(), p)
	got, ok := FromContext(ctx)
	require.True(t, ok)
	assert.Same(t, p, got)

	_, ok = FromContext(context.Background())
	assert.False(t, ok, "empty context must report no principal")
}

// assertErr is a tiny error helper to avoid importing errors for one literal.
type assertErr string

func (e assertErr) Error() string { return string(e) }

// sanity: token shape used in tests is recognized as a token.
func TestTokensAreTokenShaped(t *testing.T) {
	raw, err := tenancy.GenerateToken()
	require.NoError(t, err)
	require.True(t, strings.HasPrefix(raw, "lethe_"))
	require.True(t, tenancy.LooksLikeToken(raw))
}
