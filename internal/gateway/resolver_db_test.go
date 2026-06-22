package gateway

// DB-backed RepoResolver test (Phase 10).
//
// Exercises NewDBRepoResolver against a real Postgres via testcontainers (the
// same image/pattern as internal/tenancy/store_test.go). The gateway package
// already owns a TestMain (integration_test.go), so this test boots its own
// container INSIDE the test rather than in a package-level TestMain. When
// LETHE_TEST_POSTGRES_DSN is preset it is used directly; otherwise a
// postgres:16-alpine container is started for the duration of the test. On any
// container failure (no Docker) the test skips cleanly so `go test ./...` stays
// green without Docker.

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/modules/postgres"
	"github.com/testcontainers/testcontainers-go/wait"

	"github.com/zkarahacane/lethe/internal/crypto"
	"github.com/zkarahacane/lethe/internal/db"
	"github.com/zkarahacane/lethe/internal/tenancy"
)

// gatewayDBPool returns a migrated, truncated pool against Postgres, booting a
// testcontainers instance when no DSN is preset. Skips the test when neither a
// preset DSN nor Docker is available.
func gatewayDBPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	ctx := context.Background()

	dsn := os.Getenv("LETHE_TEST_POSTGRES_DSN")
	if dsn == "" {
		container, err := postgres.Run(ctx, "postgres:16-alpine",
			postgres.WithDatabase("lethe_test"),
			postgres.WithUsername("lethe"),
			postgres.WithPassword("lethe-test"),
			testcontainers.WithWaitStrategy(
				wait.ForLog("database system is ready to accept connections").
					WithOccurrence(2).
					WithStartupTimeout(60*time.Second),
			),
		)
		if err != nil {
			t.Skipf("testcontainers postgres unavailable, skipping gateway DB test: %v", err)
		}
		t.Cleanup(func() { _ = container.Terminate(ctx) })

		dsn, err = container.ConnectionString(ctx, "sslmode=disable")
		require.NoError(t, err)
	}

	pool, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(pool.Close)

	require.NoError(t, db.Migrate(ctx, pool), "migrate must succeed")
	_, err = pool.Exec(ctx, `TRUNCATE tenants, users, tokens, repos, grants CASCADE`)
	require.NoError(t, err, "truncate registry tables")
	return pool
}

// TestDBRepoResolver_EndToEnd seeds a tenant + repo via the Phase 8 data-access
// layer, then resolves it through the gateway's DB-backed RepoResolver and
// asserts fail-closed behaviour for unknown tenant/repo.
func TestDBRepoResolver_EndToEnd(t *testing.T) {
	pool := gatewayDBPool(t)
	ctx := context.Background()

	tenantRepo := tenancy.NewTenantRepo(pool)
	repoRepo := tenancy.NewRepoRepo(pool)

	credKey, err := crypto.DeriveCredentialKey([]byte("resolver-end-to-end-master"))
	require.NoError(t, err)

	tn, err := tenantRepo.Create(ctx, tenancy.Tenant{Slug: "acme", Name: "Acme"})
	require.NoError(t, err)
	// Public repo (default auth type, no credential).
	rp, err := repoRepo.Create(ctx, tenancy.Repo{TenantID: tn.ID, Path: "payments/api", Upstream: "https://github.com/acme/payments.git"})
	require.NoError(t, err)

	// Token repo carrying an AES-256-GCM-encrypted PAT.
	wantToken := []byte("ghp_supersecret_pat_value")
	cipher, err := crypto.Encrypt(credKey, wantToken)
	require.NoError(t, err)
	tokenRepo, err := repoRepo.Create(ctx, tenancy.Repo{
		TenantID:           tn.ID,
		Path:               "billing/private",
		Upstream:           "https://github.com/acme/billing.git",
		UpstreamAuthType:   string(tenancy.UpstreamAuthToken),
		UpstreamCredential: cipher,
	})
	require.NoError(t, err)

	resolver := NewDBRepoResolver(tenantRepo, repoRepo, credKey)

	// Known PUBLIC repo resolves to the upstream, surfaces the IDs, and carries
	// public auth with NO credential.
	got, found, err := resolver.Resolve(ctx, "acme", "payments/api")
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, "https://github.com/acme/payments.git", got.Upstream)
	require.Equal(t, tn.ID, got.TenantID)
	require.Equal(t, rp.ID, got.RepoID)
	require.Equal(t, string(tenancy.UpstreamAuthPublic), got.UpstreamAuthType)
	require.Empty(t, got.Credential, "public repo must carry no credential")

	// Known TOKEN repo resolves and surfaces the DECRYPTED credential.
	gotToken, found, err := resolver.Resolve(ctx, "acme", "billing/private")
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, tokenRepo.ID, gotToken.RepoID)
	require.Equal(t, string(tenancy.UpstreamAuthToken), gotToken.UpstreamAuthType)
	require.Equal(t, wantToken, gotToken.Credential, "token repo must decrypt to the original PAT")

	// Unknown tenant -> fail-closed (found=false, no error).
	_, found, err = resolver.Resolve(ctx, "ghost", "payments/api")
	require.NoError(t, err)
	require.False(t, found, "unknown tenant must fail closed")

	// Known tenant, unknown repo -> fail-closed.
	_, found, err = resolver.Resolve(ctx, "acme", "does/not/exist")
	require.NoError(t, err)
	require.False(t, found, "unknown repo must fail closed")
}
