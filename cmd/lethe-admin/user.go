package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"text/tabwriter"

	"github.com/zkarahacane/lethe/internal/auth"
	"github.com/zkarahacane/lethe/internal/tenancy"
)

const userUsage = `lethe-admin user — manage users

Usage:
  user create --tenant <slug-or-id> --email <email> [--role admin|member] [--password <password>]
  user list   --tenant <slug-or-id>
  user delete --id <id>

create attaches a user_tenants membership in the target tenant and sets the
user's default tenant, so the created user is loginnable under the email-only
flow. A known email attaches a SECOND membership to the existing global identity
(it does not create a second user); an unknown email creates the global user.`

func runUser(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprintln(stderr, userUsage)
		return 2
	}
	switch args[0] {
	case "create":
		return runUserCreate(ctx, args[1:], stdout, stderr)
	case "list":
		return runUserList(ctx, args[1:], stdout, stderr)
	case "delete":
		return runUserDelete(ctx, args[1:], stdout, stderr)
	case "-h", "--help", "help":
		fmt.Fprintln(stdout, userUsage)
		return 0
	default:
		fmt.Fprintf(stderr, "lethe-admin: unknown user verb %q\n\n%s\n", args[0], userUsage)
		return 2
	}
}

func runUserCreate(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("user create", flag.ContinueOnError)
	fs.SetOutput(stderr)
	tenantRef := fs.String("tenant", "", "tenant slug or id (required)")
	email := fs.String("email", "", "user email (required)")
	role := fs.String("role", "member", "user role: admin or member")
	// --password sets a local console password (argon2id). When omitted (or
	// empty), the user is PAT-only and password_hash stays NULL — unchanged from
	// before. NOTE: a password passed on the command line is visible in shell
	// history / process args (T-19-05-PW residual, accepted for an operator-only
	// bootstrap CLI); it is hashed before it touches the DB and is never printed.
	password := fs.String("password", "", "set a local console password (argon2id); omit for a PAT-only user")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *tenantRef == "" || *email == "" {
		fmt.Fprintln(stderr, "lethe-admin: user create requires --tenant and --email")
		return 2
	}
	if *role != "admin" && *role != "member" {
		fmt.Fprintf(stderr, "lethe-admin: invalid --role %q (want admin or member)\n", *role)
		return 2
	}

	d, cleanup, err := openDeps(ctx)
	if err != nil {
		return fail(stderr, err)
	}
	defer cleanup()

	tenantID, err := resolveTenant(ctx, d.tenants, *tenantRef)
	if err != nil {
		return fail(stderr, err)
	}

	// MEMBERSHIP-AWARE create (Phase 22 Plan 03): resolve the GLOBAL identity
	// first. Since Phase 21, login is by email and the session's active tenant is
	// resolved from the user's default_tenant_id / sole membership — a user with
	// NO user_tenants row gets ErrNoMembership and cannot sign in. So create must
	// ALSO attach a membership in the target tenant and set a default tenant.
	//
	// A KNOWN email reuses the existing global identity (GetByEmailGlobal) and
	// attaches a SECOND membership rather than inserting a duplicate users row
	// (one email, one identity, many memberships — mirrors the API attach
	// semantics, 22-02). An UNKNOWN email creates the global user with its default
	// tenant set. In both branches a user_tenants membership {id, tenantID, role}
	// is attached, so the created/known user is LOGINNABLE.
	existing, found, err := d.users.GetByEmailGlobal(ctx, *email)
	if err != nil {
		return fail(stderr, err)
	}
	var userID string
	if found {
		// Known email: keep the single global identity. Set its default tenant only
		// when it has none yet — never clobber a default the user already chose.
		userID = existing.ID
		if existing.DefaultTenantID == "" {
			if err := d.users.SetDefaultTenant(ctx, userID, tenantID); err != nil {
				return fail(stderr, err)
			}
		}
	} else {
		// Unknown email: create the global user. DefaultTenantID == tenantID points
		// the email-only login at this tenant; TenantID keeps the legacy NOT NULL
		// column populated (EXPAND-contract: the running gateway still reads it).
		u, cerr := d.users.Create(ctx, tenancy.User{
			TenantID:        tenantID,
			Email:           *email,
			Role:            *role,
			DefaultTenantID: tenantID,
		})
		if cerr != nil {
			return fail(stderr, cerr)
		}
		userID = u.ID
	}

	// Attach the user_tenants membership in the target tenant (UPSERT; re-adding
	// the same pair just updates the role). This is the seed-gap fix: without it a
	// bootstrapped/seeded user has no membership and the Phase-21 login fails with
	// ErrNoMembership. A failure here aborts non-zero with a non-leaking error
	// (never the password).
	if _, err := d.memberships.Add(ctx, tenancy.Membership{UserID: userID, TenantID: tenantID, Role: *role}); err != nil {
		return fail(stderr, err)
	}

	// When a password was supplied, hash it locally via the local-password
	// provider and persist the argon2id PHC string. The CLI talks directly to
	// Postgres, so it hashes in-process; LocalPasswordProvider.Hash needs no
	// verifier (it only derives a digest), so a nil verifier is fine here.
	// SECURITY: the raw password is NEVER logged, NEVER echoed, and NEVER placed
	// in an error message — a hash failure aborts with the provider's opaque cause.
	//
	// CREDENTIAL ROTATION: setting a password here is the de-facto admin password
	// RESET path (there is no self-serve reset). A reset is the canonical "this
	// account may be compromised" action, so after persisting the new hash we
	// revoke every live session of the user — otherwise a phished session would
	// survive the very reset performed to lock the attacker out. RevokeAllForUser
	// is a Postgres UPDATE (revoked_at) every stateless gateway replica honors on
	// its next Validate, so it works even though the CLI never talks to a running
	// gateway. Best-effort: a revoke failure is reported but does not undo the
	// already-persisted password (and the operator is told so they can retry).
	if *password != "" {
		provider := auth.NewLocalPasswordProvider(nil, auth.DefaultArgon2Params())
		hash, herr := provider.Hash(*password)
		if herr != nil {
			// herr carries no plaintext (provider discipline); fail without leaking.
			return fail(stderr, herr)
		}
		if err := d.users.SetPasswordHash(ctx, userID, hash); err != nil {
			return fail(stderr, err)
		}
		if d.sessions != nil {
			if _, rerr := d.sessions.RevokeAllForUser(ctx, userID); rerr != nil {
				// Non-fatal: the password is set. Warn so the operator can re-run a
				// revoke if needed; never embed a session id (none is in scope).
				fmt.Fprintf(stderr, "lethe-admin: warning: set password but failed to revoke existing sessions for user %s: %v\n", userID, rerr)
			}
		}
	}

	// The success line prints the resolved identity + the requested membership role
	// + the target tenant. role reflects the membership role just attached; for a
	// known email reused under a new tenant, this is the role in THAT tenant.
	fmt.Fprintf(stdout, "created user %s (email=%s role=%s tenant=%s)\n", userID, *email, *role, tenantID)
	return 0
}

func runUserList(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("user list", flag.ContinueOnError)
	fs.SetOutput(stderr)
	tenantRef := fs.String("tenant", "", "tenant slug or id (required)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *tenantRef == "" {
		fmt.Fprintln(stderr, "lethe-admin: user list requires --tenant")
		return 2
	}

	d, cleanup, err := openDeps(ctx)
	if err != nil {
		return fail(stderr, err)
	}
	defer cleanup()

	tenantID, err := resolveTenant(ctx, d.tenants, *tenantRef)
	if err != nil {
		return fail(stderr, err)
	}
	users, err := d.users.ListByTenant(ctx, tenantID)
	if err != nil {
		return fail(stderr, err)
	}
	w := tabwriter.NewWriter(stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(w, "ID\tEMAIL\tROLE\tCREATED")
	for _, u := range users {
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\n", u.ID, u.Email, u.Role, fmtTime(u.CreatedAt))
	}
	w.Flush()
	return 0
}

func runUserDelete(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("user delete", flag.ContinueOnError)
	fs.SetOutput(stderr)
	id := fs.String("id", "", "user id (required)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *id == "" {
		fmt.Fprintln(stderr, "lethe-admin: user delete requires --id")
		return 2
	}

	d, cleanup, err := openDeps(ctx)
	if err != nil {
		return fail(stderr, err)
	}
	defer cleanup()

	if err := d.users.Delete(ctx, *id); err != nil {
		return fail(stderr, err)
	}
	fmt.Fprintf(stdout, "deleted user %s\n", *id)
	return 0
}
