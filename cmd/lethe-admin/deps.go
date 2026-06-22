package main

import (
	"context"
	"time"

	"github.com/zkarahacane/lethe/internal/tenancy"
)

// The interfaces below are defined by this command (the consumer), not the
// producer. They mirror the real *tenancy.*Repo method sets EXACTLY so the
// concrete repos satisfy them structurally with no adapter, while a small
// in-memory fake can be substituted in tests with no Docker.
//
// Note the tenancy convention: Create takes the domain struct (id/role/scopes
// defaulted server-side), and single-row getters return (*T, found bool, err)
// rather than a sentinel not-found error.

// tenantStore is the subset of *tenancy.TenantRepo used by the CLI.
type tenantStore interface {
	Create(ctx context.Context, t tenancy.Tenant) (*tenancy.Tenant, error)
	GetBySlug(ctx context.Context, slug string) (*tenancy.Tenant, bool, error)
	GetByID(ctx context.Context, id string) (*tenancy.Tenant, bool, error)
	List(ctx context.Context) ([]tenancy.Tenant, error)
	Delete(ctx context.Context, id string) error
}

// userStore is the subset of *tenancy.UserRepo used by the CLI.
//
// SetPasswordHash persists the argon2id PHC hash for a user (the `user create
// --password` bootstrap path, Phase 19 Plan 05). The concrete *tenancy.UserRepo
// already satisfies it (added in Plan 01); the CLI hashes locally via the
// local-password provider and only the hash ever reaches the store.
//
// GetByEmailGlobal + SetDefaultTenant back the MEMBERSHIP-AWARE `user create`
// (Phase 22 Plan 03): GetByEmailGlobal resolves a KNOWN email to the existing
// GLOBAL identity (ignoring tenant) so a re-create attaches a SECOND membership
// instead of inserting a duplicate users row, and SetDefaultTenant points a
// freshly-created (or default-less) identity at the target tenant so the Phase-21
// email-only login resolves an active tenant instead of ErrNoMembership. The real
// *tenancy.UserRepo already implements both.
type userStore interface {
	Create(ctx context.Context, u tenancy.User) (*tenancy.User, error)
	GetByEmailGlobal(ctx context.Context, email string) (*tenancy.User, bool, error)
	ListByTenant(ctx context.Context, tenantID string) ([]tenancy.User, error)
	SetPasswordHash(ctx context.Context, id, hash string) error
	SetDefaultTenant(ctx context.Context, id, tenantID string) error
	Delete(ctx context.Context, id string) error
}

// membershipStore is the subset of *tenancy.MembershipRepo used by the CLI.
//
// Add is the UPSERT that attaches a (user, tenant) membership in user_tenants
// (the role defaults to "member" server-side). MEMBERSHIP-AWARE `user create`
// (Phase 22 Plan 03) calls it so a created/known identity gains a membership in
// the target tenant — the seed-gap fix that makes a bootstrapped user loginnable
// under the Phase-21 email-only flow. Re-adding the same pair updates the role
// rather than erroring (idempotent), matching the real repo.
type membershipStore interface {
	Add(ctx context.Context, m tenancy.Membership) (*tenancy.Membership, error)
}

// tokenStore is the subset of *tenancy.TokenRepo used by the CLI.
type tokenStore interface {
	Create(ctx context.Context, t tenancy.Token) (*tenancy.Token, error)
	ListByUser(ctx context.Context, userID string) ([]tenancy.Token, error)
	Delete(ctx context.Context, id string) error
}

// repoStore is the subset of *tenancy.RepoRepo used by the CLI.
type repoStore interface {
	Create(ctx context.Context, rp tenancy.Repo) (*tenancy.Repo, error)
	ListByTenant(ctx context.Context, tenantID string) ([]tenancy.Repo, error)
	Delete(ctx context.Context, id string) error
}

// grantStore is the subset of *tenancy.GrantRepo used by the CLI.
type grantStore interface {
	Create(ctx context.Context, g tenancy.Grant) (*tenancy.Grant, error)
	ListByUser(ctx context.Context, userID string) ([]tenancy.Grant, error)
	Delete(ctx context.Context, id string) error
}

// sessionStore is the subset of *tenancy.SessionRepo used by the CLI.
//
// RevokeAllForUser is the credential-rotation primitive: when `user create
// --password` sets/resets a user's local password (the de-facto admin reset
// path, since there is no self-serve reset), the CLI revokes every live session
// of that user so a reset performed to lock out an attacker actually kills their
// existing sessions. It is a Postgres UPDATE (revoked_at) that every stateless
// gateway replica observes on its next Validate — no in-process state.
type sessionStore interface {
	RevokeAllForUser(ctx context.Context, userID string) (int64, error)
}

// deps bundles the data-access dependencies the subcommands operate on. It is
// constructed from a real pool in main and from fakes in tests.
type deps struct {
	tenants     tenantStore
	users       userStore
	tokens      tokenStore
	repos       repoStore
	grants      grantStore
	sessions    sessionStore
	memberships membershipStore
	// genToken mints a new raw PAT. Indirected for deterministic tests.
	genToken func() (string, error)
	// hashToken derives the stored hash from a raw token. Indirected for tests.
	hashToken func(raw string) string
	// now returns the current time. Indirected for deterministic tests.
	now func() time.Time
}
