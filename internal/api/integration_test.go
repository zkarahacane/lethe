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
	"github.com/stretchr/testify/require"

	"github.com/zkarahacane/lethe/internal/api"
	"github.com/zkarahacane/lethe/internal/db"
	"github.com/zkarahacane/lethe/internal/tenancy"
)

// TestEndToEndPostgres exercises the real REST API over the real tenancy
// repositories backed by a PostgreSQL instance addressed by
// LETHE_TEST_POSTGRES_DSN. Without that env var the test is skipped, so the
// default `go test ./...` run needs no Docker.
//
// To run against a throwaway database:
//
//	LETHE_TEST_POSTGRES_DSN=postgres://lethe:lethe@localhost:5432/lethe?sslmode=disable \
//	    go test ./internal/api/ -run TestEndToEndPostgres
func TestEndToEndPostgres(t *testing.T) {
	dsn := os.Getenv("LETHE_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("LETHE_TEST_POSTGRES_DSN not set; skipping Postgres integration test")
	}

	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	require.NoError(t, db.Migrate(ctx, pool))

	tenants := tenancy.NewTenantRepo(pool)
	users := tenancy.NewUserRepo(pool)
	tokens := tenancy.NewTokenRepo(pool)
	repos := tenancy.NewRepoRepo(pool)
	grants := tenancy.NewGrantRepo(pool)

	// Seed an admin user + tenant directly via the repos, then mint a PAT and
	// drive the whole API through HTTP using that token.
	tenant, err := tenants.Create(ctx, tenancy.Tenant{Slug: uniqueSlug(t), Name: "E2E"})
	require.NoError(t, err)
	admin, err := users.Create(ctx, tenancy.User{TenantID: tenant.ID, Email: uniqueEmail(t, "admin"), Role: "admin"})
	require.NoError(t, err)

	raw, err := tenancy.GenerateToken()
	require.NoError(t, err)
	_, err = tokens.Create(ctx, tenancy.Token{
		UserID: admin.ID, TokenHash: tenancy.HashToken(raw), Name: "bootstrap",
	})
	require.NoError(t, err)

	var logBuf bytes.Buffer
	handler := api.NewServer(api.Deps{
		Tenants:  tenants,
		Users:    users,
		Tokens:   tokens,
		Repos:    repos,
		Grants:   grants,
		Resolver: tokens, // *tenancy.TokenRepo satisfies auth.TokenResolver
		Logger:   log.New(&logBuf, "", 0),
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

	// Create a repo via the API.
	rec := call(http.MethodPost, "/api/v1/repos", map[string]string{
		"path": "team/app", "upstream": "https://example.com/app.git",
	})
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())

	// Create a member user, mint a token for them, list, then revoke.
	rec = call(http.MethodPost, "/api/v1/users", map[string]string{"email": uniqueEmail(t, "member"), "role": "member"})
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	var member struct {
		ID string `json:"id"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &member))

	rec = call(http.MethodPost, "/api/v1/tokens", map[string]any{"user_id": member.ID, "name": "ci"})
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	var tok struct {
		ID    string `json:"id"`
		Token string `json:"token"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &tok))
	require.NotEmpty(t, tok.Token)
	require.NotContains(t, rec.Body.String(), "token_hash")

	rec = call(http.MethodGet, "/api/v1/tokens?user_id="+member.ID, nil)
	require.Equal(t, http.StatusOK, rec.Code)
	require.NotContains(t, rec.Body.String(), tenancy.HashToken(tok.Token))

	rec = call(http.MethodDelete, "/api/v1/tokens/"+tok.ID, nil)
	require.Equal(t, http.StatusNoContent, rec.Code)

	// No secret material in logs.
	require.NotContains(t, logBuf.String(), raw)
	require.NotContains(t, logBuf.String(), tok.Token)
}

func uniqueSlug(t *testing.T) string { return "e2e-" + sanitize(t.Name()) }

func uniqueEmail(t *testing.T, who string) string {
	return who + "-" + sanitize(t.Name()) + "@e2e.test"
}

// sanitize lowercases and replaces characters awkward in slugs/emails.
func sanitize(s string) string {
	b := make([]rune, 0, len(s))
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			b = append(b, r)
		case r >= 'A' && r <= 'Z':
			b = append(b, r+('a'-'A'))
		default:
			b = append(b, '-')
		}
	}
	return string(b)
}
