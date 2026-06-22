// store.go — Postgres-backed data-access layer for the push-trust signals and
// the held-push capture (the push_maturity and pending_push tables, 0010).
//
// Repo wraps a shared *pgxpool.Pool in the same style as
// internal/mapcfg/store.go and internal/letheignore/store.go: every method
// takes a context.Context, scopes it to opTimeout, marshals the JSONB payloads
// as []byte through encoding/json, and wraps errors "pushverify: %w". The pool
// is owned by the caller (the migrator runs db.Migrate against it — 0010
// applied); this repo never opens or closes it.
//
// Every query filters tenant_id (the letheignore discipline) — a cross-tenant
// read of a maturity row or a held push is impossible by construction.
// Lookups that find nothing return (zero, false, nil) — never pgx.ErrNoRows —
// so callers branch on the boolean; for GetState the zero State derives LOW.
package pushverify

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// opTimeout is the per-call context budget for every data-access method.
// Mirror of internal/mapcfg.opTimeout: an indexed single-row lookup or a small
// upsert completes in milliseconds; a multi-second stall should fail fast
// rather than back up the push or API request that triggered it.
const opTimeout = 5 * time.Second

// withTimeout derives an opTimeout-bounded child of ctx. Callers defer cancel.
func withTimeout(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, opTimeout)
}

// Repo is the data-access layer over the push_maturity and pending_push tables.
type Repo struct{ pool *pgxpool.Pool }

// NewRepo wraps pool. The pool must already be migrated (0010 applied).
func NewRepo(pool *pgxpool.Pool) *Repo { return &Repo{pool: pool} }

// RefTuple is one anonymized-side hook tuple (refname + old/new OIDs) captured
// at hold time for audit and display.
type RefTuple struct {
	Name string `json:"name"`
	Old  string `json:"old"`
	New  string `json:"new"`
}

// DiffLine is one paired fake/real diff line. Kind is one of
// "context", "added", "removed". Both sides are stored IN CLEAR by design
// (D-05/D-10): the review screen shows exactly what the developer pushed
// (fake) next to what would land upstream (real) — the deliberate inversion
// of the masked clone preview.
type DiffLine struct {
	Kind string `json:"kind"`
	Fake string `json:"fake"`
	Real string `json:"real"`
}

// DiffFile groups the paired lines of one changed file (repo-relative path).
type DiffFile struct {
	File  string     `json:"file"`
	Lines []DiffLine `json:"lines"`
}

// DiffPayload is the materialized fake→real diff captured at hold time
// (29-RESEARCH Pitfall 1: git wipes the quarantine objects on reject, so this
// is materialize-at-hold or never). Bounded at capture: CapHit signals
// truncation, TotalFiles/TotalLines carry the TRUE totals so the UI never
// silently under-reports, and PairingDegraded flags a fake/real hunk-pairing
// fallback.
//
// CommitCount (WR-02) is the number of commits the push introduces. The diff
// is an ENDPOINTS (tree-to-tree) comparison: content committed and reverted
// inside the range never appears in it, so the review UI flags any
// CommitCount > 1 as "the diff shows the combined result — intermediate
// states are not shown". Rows captured before the field existed unmarshal to
// 0, which the UI treats as "unknown" (no flag).
type DiffPayload struct {
	Files           []DiffFile `json:"files"`
	CapHit          bool       `json:"cap_hit"`
	TotalFiles      int        `json:"total_files"`
	TotalLines      int        `json:"total_lines"`
	PairingDegraded bool       `json:"pairing_degraded"`
	CommitCount     int        `json:"commit_count"`
}

// PendingPush is one held push: the full replay/review capture materialized
// inside handlePush before the held verdict returns. ShadowNews holds the
// resolved shadow-side commit OIDs, one per refspec — ForwardHeldPush's
// staleness probe. No upstream URL and no credential are ever stored here:
// both resolve fresh at forward time (D-04).
type PendingPush struct {
	PushID         string
	TenantID       string
	RepoID         string
	ReqID          string
	ClientIdentity string
	Refspecs       []string
	RefTuples      []RefTuple
	ShadowNews     []string
	RealParent     string
	Diff           DiffPayload
	HeldAt         time.Time
}

// GetState reads the push_maturity signal row for (tenantID, repoID). A miss
// returns (zero State, false, nil) — never pgx.ErrNoRows — and the zero State
// derives LOW (the fail-safe direction).
func (r *Repo) GetState(ctx context.Context, tenantID, repoID string) (State, bool, error) {
	ctx, cancel := withTimeout(ctx)
	defer cancel()

	var s State
	err := r.pool.QueryRow(ctx,
		`SELECT clean_push_count, last_freeze_at, last_clean_push_at, roundtrip_verified_at
		   FROM push_maturity WHERE tenant_id = $1 AND repo_id = $2`,
		tenantID, repoID,
	).Scan(&s.CleanPushCount, &s.LastFreezeAt, &s.LastCleanPushAt, &s.RoundtripVerifiedAt)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return State{}, false, nil
		}
		return State{}, false, fmt.Errorf("pushverify: get state: %w", err)
	}
	return s, true, nil
}

// RecordFreeze stamps last_freeze_at for (tenantID, repoID), inserting the
// signal row on first write. A freeze breaks stability: Derive returns LOW
// until at least one new clean approved push lands (D-01).
func (r *Repo) RecordFreeze(ctx context.Context, tenantID, repoID string, at time.Time) error {
	ctx, cancel := withTimeout(ctx)
	defer cancel()

	_, err := r.pool.Exec(ctx,
		`INSERT INTO push_maturity (tenant_id, repo_id, last_freeze_at) VALUES ($1, $2, $3)
		 ON CONFLICT (tenant_id, repo_id)
		 DO UPDATE SET last_freeze_at = EXCLUDED.last_freeze_at, updated_at = now()`,
		tenantID, repoID, at,
	)
	if err != nil {
		return fmt.Errorf("pushverify: record freeze: %w", err)
	}
	return nil
}

// MarkRoundtripVerified stamps roundtrip_verified_at for (tenantID, repoID),
// inserting the signal row on first write. The freeze handler calls it right
// after RecordFreeze, so a freeze-time proof is current by the >= boundary.
func (r *Repo) MarkRoundtripVerified(ctx context.Context, tenantID, repoID string, at time.Time) error {
	ctx, cancel := withTimeout(ctx)
	defer cancel()

	_, err := r.pool.Exec(ctx,
		`INSERT INTO push_maturity (tenant_id, repo_id, roundtrip_verified_at) VALUES ($1, $2, $3)
		 ON CONFLICT (tenant_id, repo_id)
		 DO UPDATE SET roundtrip_verified_at = EXCLUDED.roundtrip_verified_at, updated_at = now()`,
		tenantID, repoID, at,
	)
	if err != nil {
		return fmt.Errorf("pushverify: mark roundtrip verified: %w", err)
	}
	return nil
}

// RecordCleanPush increments clean_push_count and advances last_clean_push_at
// for (tenantID, repoID) as ONE atomic upsert.
//
// WR-05: the previous SELECT ... FOR UPDATE → INSERT/UPDATE shape lost the
// increment on the first-write race — when the row was created between the
// SELECT and the INSERT (a concurrent RecordFreeze/MarkRoundtripVerified
// upsert from the freeze handler, or a second gateway replica: the per-repo
// push lock is an IN-PROCESS RWMutex and does not serialize across
// instances), the INSERT failed with a primary-key violation and the
// fail-open caller dropped the increment. ON CONFLICT DO UPDATE performs the
// read-modify-write atomically server-side, so concurrent approvals (and
// approvals racing a freeze upsert) never lose an increment — no
// transaction, no lock, no race.
func (r *Repo) RecordCleanPush(ctx context.Context, tenantID, repoID string, at time.Time) error {
	ctx, cancel := withTimeout(ctx)
	defer cancel()

	_, err := r.pool.Exec(ctx,
		`INSERT INTO push_maturity (tenant_id, repo_id, clean_push_count, last_clean_push_at)
		 VALUES ($1, $2, 1, $3)
		 ON CONFLICT (tenant_id, repo_id)
		 DO UPDATE SET clean_push_count = push_maturity.clean_push_count + 1,
		               last_clean_push_at = EXCLUDED.last_clean_push_at,
		               updated_at = now()`,
		tenantID, repoID, at,
	)
	if err != nil {
		return fmt.Errorf("pushverify: record clean push: %w", err)
	}
	return nil
}

// InsertPending persists one held push. The JSONB payloads (refspecs,
// ref_tuples, shadow_news, diff) marshal through encoding/json (the mapcfg
// precedent). A zero HeldAt is stamped now() so the oldest-first ordering
// always has a concrete instant.
func (r *Repo) InsertPending(ctx context.Context, p PendingPush) error {
	ctx, cancel := withTimeout(ctx)
	defer cancel()

	if p.HeldAt.IsZero() {
		p.HeldAt = time.Now().UTC()
	}

	refspecs, err := json.Marshal(p.Refspecs)
	if err != nil {
		return fmt.Errorf("pushverify: insert pending: marshal refspecs: %w", err)
	}
	refTuples, err := json.Marshal(p.RefTuples)
	if err != nil {
		return fmt.Errorf("pushverify: insert pending: marshal ref tuples: %w", err)
	}
	shadowNews, err := json.Marshal(p.ShadowNews)
	if err != nil {
		return fmt.Errorf("pushverify: insert pending: marshal shadow news: %w", err)
	}
	diff, err := json.Marshal(p.Diff)
	if err != nil {
		return fmt.Errorf("pushverify: insert pending: marshal diff: %w", err)
	}

	if _, err := r.pool.Exec(ctx,
		`INSERT INTO pending_push
		   (push_id, tenant_id, repo_id, req_id, client_identity,
		    refspecs, ref_tuples, shadow_news, real_parent, diff, held_at)
		 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)`,
		p.PushID, p.TenantID, p.RepoID, p.ReqID, p.ClientIdentity,
		refspecs, refTuples, shadowNews, p.RealParent, diff, p.HeldAt,
	); err != nil {
		return fmt.Errorf("pushverify: insert pending: %w", err)
	}
	return nil
}

// GetPending reads one held push by id under the tenant + repo scope. A miss —
// including a pushID that exists under ANOTHER tenant — returns
// (zero, false, nil): cross-tenant rows are invisible, not an error.
func (r *Repo) GetPending(ctx context.Context, tenantID, repoID, pushID string) (PendingPush, bool, error) {
	ctx, cancel := withTimeout(ctx)
	defer cancel()

	row := r.pool.QueryRow(ctx,
		`SELECT push_id, tenant_id, repo_id, req_id, client_identity,
		        refspecs, ref_tuples, shadow_news, real_parent, diff, held_at
		   FROM pending_push
		  WHERE tenant_id = $1 AND repo_id = $2 AND push_id = $3`,
		tenantID, repoID, pushID,
	)
	p, err := scanPending(row)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return PendingPush{}, false, nil
		}
		return PendingPush{}, false, fmt.Errorf("pushverify: get pending: %w", err)
	}
	return p, true, nil
}

// ListPending returns every held push for (tenantID, repoID), oldest first
// (ORDER BY held_at ASC — the review queue order, 29-RESEARCH Open Q2). The
// result is always non-nil.
func (r *Repo) ListPending(ctx context.Context, tenantID, repoID string) ([]PendingPush, error) {
	ctx, cancel := withTimeout(ctx)
	defer cancel()

	rows, err := r.pool.Query(ctx,
		`SELECT push_id, tenant_id, repo_id, req_id, client_identity,
		        refspecs, ref_tuples, shadow_news, real_parent, diff, held_at
		   FROM pending_push
		  WHERE tenant_id = $1 AND repo_id = $2
		  ORDER BY held_at ASC`,
		tenantID, repoID,
	)
	if err != nil {
		return nil, fmt.Errorf("pushverify: list pending: %w", err)
	}
	defer rows.Close()

	out := make([]PendingPush, 0)
	for rows.Next() {
		p, sErr := scanPending(rows)
		if sErr != nil {
			return nil, fmt.Errorf("pushverify: list pending: %w", sErr)
		}
		out = append(out, p)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("pushverify: list pending: %w", err)
	}
	return out, nil
}

// DeletePending removes one held push under the tenant + repo scope. Deleting
// a row that is already gone is NOT an error (idempotent — approve and reject
// both end here, and a retry must not fail).
func (r *Repo) DeletePending(ctx context.Context, tenantID, repoID, pushID string) error {
	ctx, cancel := withTimeout(ctx)
	defer cancel()

	if _, err := r.pool.Exec(ctx,
		`DELETE FROM pending_push WHERE tenant_id = $1 AND repo_id = $2 AND push_id = $3`,
		tenantID, repoID, pushID,
	); err != nil {
		return fmt.Errorf("pushverify: delete pending: %w", err)
	}
	return nil
}

// CountPending returns the number of held pushes for (tenantID, repoID) — the
// DoS hold-cap probe the gateway checks before staging another hold.
func (r *Repo) CountPending(ctx context.Context, tenantID, repoID string) (int, error) {
	ctx, cancel := withTimeout(ctx)
	defer cancel()

	var n int
	if err := r.pool.QueryRow(ctx,
		`SELECT count(*) FROM pending_push WHERE tenant_id = $1 AND repo_id = $2`,
		tenantID, repoID,
	).Scan(&n); err != nil {
		return 0, fmt.Errorf("pushverify: count pending: %w", err)
	}
	return n, nil
}

// scanPending scans one pending_push row (the shared SELECT column order) and
// unmarshals the JSONB payloads.
func scanPending(row pgx.Row) (PendingPush, error) {
	var (
		p          PendingPush
		refspecs   []byte
		refTuples  []byte
		shadowNews []byte
		diff       []byte
	)
	if err := row.Scan(
		&p.PushID, &p.TenantID, &p.RepoID, &p.ReqID, &p.ClientIdentity,
		&refspecs, &refTuples, &shadowNews, &p.RealParent, &diff, &p.HeldAt,
	); err != nil {
		return PendingPush{}, err
	}
	if err := json.Unmarshal(refspecs, &p.Refspecs); err != nil {
		return PendingPush{}, fmt.Errorf("unmarshal refspecs: %w", err)
	}
	if err := json.Unmarshal(refTuples, &p.RefTuples); err != nil {
		return PendingPush{}, fmt.Errorf("unmarshal ref tuples: %w", err)
	}
	if err := json.Unmarshal(shadowNews, &p.ShadowNews); err != nil {
		return PendingPush{}, fmt.Errorf("unmarshal shadow news: %w", err)
	}
	if err := json.Unmarshal(diff, &p.Diff); err != nil {
		return PendingPush{}, fmt.Errorf("unmarshal diff: %w", err)
	}
	return p, nil
}
