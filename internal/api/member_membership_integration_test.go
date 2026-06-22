package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zkarahacane/lethe/internal/api"
	"github.com/zkarahacane/lethe/internal/db"
	"github.com/zkarahacane/lethe/internal/tenancy"
)

// TestMemberManagementPostgres exercises the membership-attach/detach member
// management (TEN-06/TEN-07) over the REAL tenancy repos + a REAL MembershipRepo
// backed by PostgreSQL (addressed by LETHE_TEST_POSTGRES_DSN). It is the DB-level
// proof that:
//
//   - adding by an UNKNOWN email creates a new global identity (legacy tenant_id +
//     default_tenant_id = active tenant) AND attaches the membership;
//   - adding by a KNOWN email attaches to the EXISTING identity (no second users
//     row; a duplicate active membership is a clean 409);
//   - removing a member detaches ONLY the (user, active-tenant) membership — the
//     global identity and the user's OTHER-tenant membership both survive.
//
// Without the DSN the test skips, so `go test ./...` needs no Docker.
func TestMemberManagementPostgres(t *testing.T) {
	dsn := os.Getenv("LETHE_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("LETHE_TEST_POSTGRES_DSN not set; skipping Postgres member-management test")
	}

	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	require.NoError(t, db.Migrate(ctx, pool))
	// Isolate from any rows left by other DB tests sharing this database.
	_, err = pool.Exec(ctx, `TRUNCATE tenants, users, tokens, repos, grants, user_tenants, sessions CASCADE`)
	require.NoError(t, err)

	tenants := tenancy.NewTenantRepo(pool)
	users := tenancy.NewUserRepo(pool)
	tokens := tenancy.NewTokenRepo(pool)
	repos := tenancy.NewRepoRepo(pool)
	grants := tenancy.NewGrantRepo(pool)
	members := tenancy.NewMembershipRepo(pool)

	// Two tenants. tenantA is where the admin acts; tenantB hosts a pre-existing
	// global identity we will attach into tenantA by email.
	tenantA, err := tenants.Create(ctx, tenancy.Tenant{Slug: "mm-acme", Name: "MM Acme"})
	require.NoError(t, err)
	tenantB, err := tenants.Create(ctx, tenancy.Tenant{Slug: "mm-globex", Name: "MM Globex"})
	require.NoError(t, err)

	// admin of tenantA (acts via the API). Membership + legacy role admin.
	admin, err := users.Create(ctx, tenancy.User{TenantID: tenantA.ID, Email: "admin@mm-acme.test", Role: "admin", DefaultTenantID: tenantA.ID})
	require.NoError(t, err)
	_, err = members.Add(ctx, tenancy.Membership{UserID: admin.ID, TenantID: tenantA.ID, Role: "admin"})
	require.NoError(t, err)

	// A pre-existing global identity living in tenantB (so a KNOWN-email attach into
	// tenantA must reuse this users row).
	existing, err := users.Create(ctx, tenancy.User{TenantID: tenantB.ID, Email: "shared@mm.test", Role: "member", DefaultTenantID: tenantB.ID})
	require.NoError(t, err)
	_, err = members.Add(ctx, tenancy.Membership{UserID: existing.ID, TenantID: tenantB.ID, Role: "member"})
	require.NoError(t, err)

	raw, err := tenancy.GenerateToken()
	require.NoError(t, err)
	_, err = tokens.Create(ctx, tenancy.Token{UserID: admin.ID, TokenHash: tenancy.HashToken(raw), Name: "bootstrap"})
	require.NoError(t, err)

	var logBuf bytes.Buffer
	handler := api.NewServer(api.Deps{
		Tenants:     tenants,
		Users:       users,
		Tokens:      tokens,
		Repos:       repos,
		Grants:      grants,
		Memberships: members, // the REAL membership plane
		Resolver:    tokens,
		Logger:      log.New(&logBuf, "", 0),
	})

	call := func(method, path string, body any) *httptest.ResponseRecorder {
		var rdr io.Reader
		if body != nil {
			b, _ := json.Marshal(body)
			rdr = bytes.NewReader(b)
		}
		req := httptest.NewRequest(method, path, rdr)
		req.Header.Set("Authorization", "Bearer "+raw)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec
	}

	countRows := func(email string) int {
		var n int
		require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM users WHERE email = $1`, email).Scan(&n))
		return n
	}

	// --- add by UNKNOWN email: new global identity + membership ---
	rec := call(http.MethodPost, "/api/v1/users", map[string]string{"email": "fresh@mm.test", "role": "member"})
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	var fresh struct {
		ID       string `json:"id"`
		TenantID string `json:"tenant_id"`
		Role     string `json:"role"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &fresh))
	assert.Equal(t, "member", fresh.Role)

	// The new identity has legacy tenant_id AND default_tenant_id = tenantA, plus a
	// tenantA membership.
	got, found, err := users.GetByID(ctx, fresh.ID)
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, tenantA.ID, got.TenantID, "legacy tenant_id = active tenant")
	assert.Equal(t, tenantA.ID, got.DefaultTenantID, "default_tenant_id = active tenant")
	role, member, err := members.GetRole(ctx, fresh.ID, tenantA.ID)
	require.NoError(t, err)
	require.True(t, member)
	assert.Equal(t, "member", role)

	// --- add by KNOWN email: attach to the existing identity, NO second row ---
	require.Equal(t, 1, countRows("shared@mm.test"))
	rec = call(http.MethodPost, "/api/v1/users", map[string]string{"email": "shared@mm.test", "role": "member"})
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	var attached struct {
		ID string `json:"id"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &attached))
	assert.Equal(t, existing.ID, attached.ID, "known email attaches to the existing identity")
	assert.Equal(t, 1, countRows("shared@mm.test"), "no second users row for a known email")

	// The existing identity is now a member of BOTH tenants.
	_, inA, err := members.GetRole(ctx, existing.ID, tenantA.ID)
	require.NoError(t, err)
	assert.True(t, inA)
	_, inB, err := members.GetRole(ctx, existing.ID, tenantB.ID)
	require.NoError(t, err)
	assert.True(t, inB)

	// --- duplicate-member 409 ---
	rec = call(http.MethodPost, "/api/v1/users", map[string]string{"email": "shared@mm.test", "role": "admin"})
	require.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())

	// --- remove detaches ONLY the active-tenant membership ---
	rec = call(http.MethodDelete, "/api/v1/users/"+existing.ID, nil)
	require.Equal(t, http.StatusNoContent, rec.Code, rec.Body.String())

	// The global identity SURVIVES; the tenantA membership is detached; the tenantB
	// membership survives.
	_, stillExists, err := users.GetByID(ctx, existing.ID)
	require.NoError(t, err)
	assert.True(t, stillExists, "removed member keeps the global identity (detach, not delete)")
	_, stillInA, err := members.GetRole(ctx, existing.ID, tenantA.ID)
	require.NoError(t, err)
	assert.False(t, stillInA, "the active-tenant membership is detached")
	_, stillInB, err := members.GetRole(ctx, existing.ID, tenantB.ID)
	require.NoError(t, err)
	assert.True(t, stillInB, "the user's other-tenant membership survives")

	// No secret material leaked to the logs.
	require.NotContains(t, logBuf.String(), raw)
}
