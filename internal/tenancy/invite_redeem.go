// invite_redeem.go — the atomic invite-redeem primitive (Phase 19, WR-01).
//
// The invite-accept flow performs three writes that MUST be all-or-nothing:
// set the invitee's password hash (optional), flip the user pending -> active,
// and burn the single-use invite token. Done as three independent statements, a
// partial failure (e.g. the burn fails after the status flip) leaves the user
// active with a password set but the one-time token STILL redeemable — defeating
// single-use, the security property of an invite token. RedeemInvite runs all
// three inside ONE pgx transaction so either every write commits or none do.
//
// The "hash before burn" ordering the handler relied on is preserved INSIDE the
// tx: the password hash is written first, then the status flip, then the token
// delete. A failure at any step rolls the whole tx back, so the token is never
// consumed without the rest of the redeem also succeeding.
package tenancy

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5/pgxpool"
)

// InviteRepo is the data-access layer for the atomic invite redemption. It wraps
// the SAME shared pool as the other repos (it never opens or closes it) and
// exists solely to host the multi-table transaction that spans users + tokens.
type InviteRepo struct{ pool *pgxpool.Pool }

// NewInviteRepo wraps pool. The pool must already be migrated.
func NewInviteRepo(pool *pgxpool.Pool) *InviteRepo { return &InviteRepo{pool: pool} }

// RedeemInvite atomically (1) sets the user's password hash when passwordHash is
// non-nil, (2) flips the user's status to "active", and (3) burns (deletes) the
// invite token, all in ONE transaction. Either all three commit or none do, so a
// partial failure can never leave the single-use token consumed without the rest
// of the redeem, nor the user active with a half-applied state (WR-01).
//
// passwordHash is a *string so the no-password redeem (PAT-only acceptance) skips
// the hash write entirely — passing nil leaves password_hash untouched. The hash
// is SECRET material: it is never logged and never embedded in an error (the
// wraps below carry only the user/token ids).
func (r *InviteRepo) RedeemInvite(ctx context.Context, userID string, passwordHash *string, tokenID string) error {
	ctx, cancel := withTimeout(ctx)
	defer cancel()

	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("tenancy: redeem invite: begin: %w", err)
	}
	// Rollback is a no-op after a successful Commit; it undoes every write on any
	// early return below, so a partial redeem is structurally impossible.
	defer func() { _ = tx.Rollback(ctx) }()

	// (1) Hash before burn: set the password first so a hash write failure aborts
	// the whole redeem (the token stays unburned, the user un-activated). Never
	// embed the hash in the error.
	if passwordHash != nil {
		if _, err := tx.Exec(ctx,
			`UPDATE users SET password_hash = $2 WHERE id = $1`, userID, *passwordHash); err != nil {
			return fmt.Errorf("tenancy: redeem invite: set user %q password hash: %w", userID, err)
		}
	}

	// (2) Flip pending -> active.
	if _, err := tx.Exec(ctx,
		`UPDATE users SET status = 'active' WHERE id = $1`, userID); err != nil {
		return fmt.Errorf("tenancy: redeem invite: activate user %q: %w", userID, err)
	}

	// (3) Burn the single-use invite token.
	if _, err := tx.Exec(ctx,
		`DELETE FROM tokens WHERE id = $1`, tokenID); err != nil {
		return fmt.Errorf("tenancy: redeem invite: burn token %q: %w", tokenID, err)
	}

	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("tenancy: redeem invite: commit: %w", err)
	}
	return nil
}
