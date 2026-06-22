package auth

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	"github.com/zkarahacane/lethe/internal/tenancy"
)

// TestMiddleware_Integration_RealTokenRepo exercises the middleware against a
// REAL *tenancy.TokenRepo backed by Postgres. It is gated on
// LETHE_TEST_POSTGRES_DSN pointing at an already-migrated database (the same
// convention internal/tenancy tests use); without it, the test skips so
// `go test ./...` stays green with no Docker.
//
// The test inserts a tenant, user, and token via direct SQL (the auth package
// is a read-only consumer of tenancy and does not own write repos), then proves
// the middleware authenticates the raw PAT end-to-end through FindByHash and
// stamps last_used_at via TouchLastUsed.
func TestMiddleware_Integration_RealTokenRepo(t *testing.T) {
	dsn := os.Getenv("LETHE_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("LETHE_TEST_POSTGRES_DSN not set; skipping Postgres-backed integration test")
	}

	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	defer pool.Close()
	require.NoError(t, pool.Ping(ctx))

	// Unique IDs so repeated runs do not collide.
	suffix := time.Now().UnixNano()
	tenantID := idf("ten", suffix)
	userID := idf("usr", suffix)
	tokenID := idf("tok", suffix)

	raw, err := tenancy.GenerateToken()
	require.NoError(t, err)
	hash := tenancy.HashToken(raw)
	exp := time.Now().Add(time.Hour)

	t.Cleanup(func() {
		_, _ = pool.Exec(ctx, `DELETE FROM tokens WHERE id = $1`, tokenID)
		_, _ = pool.Exec(ctx, `DELETE FROM users WHERE id = $1`, userID)
		_, _ = pool.Exec(ctx, `DELETE FROM tenants WHERE id = $1`, tenantID)
	})

	_, err = pool.Exec(ctx,
		`INSERT INTO tenants (id, slug, name) VALUES ($1, $2, $3)`,
		tenantID, "auth-it-"+itoa(suffix), "Auth IT Tenant")
	require.NoError(t, err)
	_, err = pool.Exec(ctx,
		`INSERT INTO users (id, tenant_id, email, role) VALUES ($1, $2, $3, $4)`,
		userID, tenantID, "auth-it-"+itoa(suffix)+"@example.test", "member")
	require.NoError(t, err)
	_, err = pool.Exec(ctx,
		`INSERT INTO tokens (id, user_id, token_hash, name, scopes, expires_at)
		 VALUES ($1, $2, $3, $4, $5, $6)`,
		tokenID, userID, hash, "it-token", []string{"clone", "push"}, exp)
	require.NoError(t, err)

	repo := tenancy.NewTokenRepo(pool)

	next := &capturingNext{}
	mw := Middleware(repo)

	req := httptest.NewRequest(http.MethodGet, "/auth-it/repo.git/info/refs?service=git-upload-pack", nil)
	req.Header.Set("Authorization", "Bearer "+raw)
	rr := httptest.NewRecorder()

	mw(next.handler()).ServeHTTP(rr, req)

	require.Equal(t, http.StatusOK, rr.Code)
	require.True(t, next.hadP, "principal must be present after real-repo auth")
	require.Equal(t, tenantID, next.principal.Tenant.ID)
	require.Equal(t, userID, next.principal.User.ID)
	require.Equal(t, tokenID, next.principal.Token.ID)

	// TouchLastUsed should have stamped last_used_at.
	var lastUsed *time.Time
	require.NoError(t, pool.QueryRow(ctx,
		`SELECT last_used_at FROM tokens WHERE id = $1`, tokenID).Scan(&lastUsed))
	require.NotNil(t, lastUsed, "last_used_at must be stamped after a successful auth")
}

func idf(prefix string, n int64) string { return prefix + "-auth-it-" + itoa(n) }

func itoa(n int64) string { return strconv.FormatInt(n, 10) }
