// push_verification.go — the held-push review loop on the management REST API
// (Phase 29: PUSH-01/PUSH-02/PUSH-03 + API-01).
//
// Four admin-gated, tenant-scoped handlers expose the maturity-gated
// push-side verification over plain REST (not only the SPA — D-07/API-01):
//
//   - handleGetPushMaturity     GET  /repos/{id}/push/maturity
//   - handleListPendingPushes   GET  /repos/{id}/push/pending
//   - handleApprovePush         POST /repos/{id}/push/pending/{pushId}/approve
//   - handleRejectPush          POST /repos/{id}/push/pending/{pushId}/reject
//
// SECURITY — the anonymization thesis at the type level:
//   - The pending-push payload DELIBERATELY reveals the fake→real diff IN
//     CLEAR (D-05/D-10): the review screen shows exactly what the developer
//     pushed (fake) next to what would land upstream (real) — the intended
//     INVERSION of the masked clone preview, gated behind requireAdmin
//     exactly like the reveal endpoint (T-29-03-02). A member never reaches
//     the payload (403); a cross-tenant repo id is a 404.
//   - The pendingPushDTO structurally omits every server-side field: no
//     refspecs, no shadow OID list, no real parent, no req id, and the
//     shadow.git server filesystem path cannot appear (no path field exists
//     on the wire type; DiffFile.File is the repo-relative logical path).
//   - Error bodies are sanitized fixed copy (T-29-03-06): the 409 stale
//     message and the 502/503 messages carry NO raw original/real value.
//   - Approve/reject are audited api-side with the HUMAN actor
//     (p.User.Email) as git.push.approved / git.push.rejected, maturity in
//     the Detail JSONB (D-06/PUSH-03) — no new audit Result enum value. A
//     FAILED approve records git.push.approve_failed (Result=denied, the
//     sentinel category in Detail — WR-08): the gateway may already have
//     contacted the upstream, so the attempt itself is forensically
//     significant.
//   - {pushId} is validated as a UUID BEFORE any store/seam call
//     (T-29-03-07, V5 input validation) — a malformed id is a 400.
package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/zkarahacane/lethe/internal/audit"
	"github.com/zkarahacane/lethe/internal/auth"
	"github.com/zkarahacane/lethe/internal/engine"
	"github.com/zkarahacane/lethe/internal/pushverify"
)

// PushVerificationService is the consumer-defined seam between the API and the
// gateway's held-push review plumbing (Phase 29). The api package NEVER imports
// internal/gateway (D-04) — it declares exactly the operations the four push
// handlers and the freeze signal hook need, plus the pushverify MODEL types
// (Level / PendingPush), which are legal imports (a data-model package, not
// the gateway). The concrete adapter is assembled in the gateway's main.go
// over the pushverify store + the ReadHandler forward/reject seam + the
// repoRepo/credKey fresh upstream-auth resolution.
//
// Audit-style OPTIONALITY: PushVerificationService is nil-tolerant on Deps. A
// nil service means the four push-verification endpoints fail CLEANLY with 503
// (never a panic), so a build that does not wire the push-verification plane
// (e.g. the api-standalone / single-tenant build) still serves the rest of the
// API.
type PushVerificationService interface {
	// Maturity derives the repo's CURRENT push-trust level (LOW/HIGH) from the
	// persisted signals + the live per-tenant mapping count, with the SAME
	// threshold the gateway's push gate uses (one source of truth).
	Maturity(ctx context.Context, tenantID, repoID string) (pushverify.Level, error)

	// ListPending returns every held push for (tenantID, repoID), oldest first
	// (the review-queue order).
	ListPending(ctx context.Context, tenantID, repoID string) ([]pushverify.PendingPush, error)

	// Approve replays the held push out-of-band to the real upstream with
	// freshly-resolved credentials. Errors carry the pushverify sentinels
	// (errors.Is-matchable through wraps): ErrNotFound / ErrStale /
	// ErrUpstream / ErrBusy — the handler maps them to 404/409/502/503. The
	// pending row survives every non-accepted outcome.
	Approve(ctx context.Context, tenantID, repoID, pushID string) error

	// Reject discards the held push (unpin + delete the pending row) with NO
	// upstream interaction. A missing row yields ErrNotFound.
	Reject(ctx context.Context, tenantID, repoID, pushID string) error

	// RecordFreeze stamps last_freeze_at for (tenantID, repoID) — the D-01
	// stability-predicate input, called at the post-freeze chokepoint.
	RecordFreeze(ctx context.Context, tenantID, repoID string) error

	// MarkRoundtripVerified stamps roundtrip_verified_at for (tenantID,
	// repoID) — called ONLY after a successful freeze-time
	// Anonymize→Deanonymize byte-identity proof over the frozen table.
	MarkRoundtripVerified(ctx context.Context, tenantID, repoID string) error
}

// requirePushVerificationService is the nil-guard for the OPTIONAL
// push-verification seam, mirroring requireSuggestService. When
// Deps.PushVerification is nil the push-verification plane is not wired into
// this build, so the endpoint fails CLEANLY with 503 (never a panic,
// T-29-03-04). It is called AFTER the auth + admin gates so an
// unauthenticated/non-admin caller still gets 401/403.
func (s *server) requirePushVerificationService(w http.ResponseWriter) bool {
	if s.deps.PushVerification == nil {
		writeError(w, s.deps.Logger, http.StatusServiceUnavailable, "push verification service is not configured")
		return false
	}
	return true
}

// ---------------------------------------------------------------------------
// Wire DTOs (the authoritative contract the SPA mirrors, D-08)
// ---------------------------------------------------------------------------

// pushMaturityResponse is the body of GET /repos/{id}/push/maturity.
type pushMaturityResponse struct {
	Level string `json:"level"`
}

// pendingPushDTO is one held push on the wire. It carries ONLY the review
// fields: the diff (fake|real IN CLEAR — the deliberate, admin-gated reveal),
// the server-derived ref summary with SHORT OIDs, and identity/timing
// metadata. Server-side fields (refspecs, shadow OIDs, real parent, req id)
// are structurally absent, and no filesystem path can serialize (DiffFile.File
// is repo-relative by capture).
type pendingPushDTO struct {
	PushID         string                 `json:"push_id"`
	HeldAt         string                 `json:"held_at"`
	ClientIdentity string                 `json:"client_identity"`
	RefSummary     string                 `json:"ref_summary"`
	ChangeCount    int                    `json:"change_count"`
	Diff           pushverify.DiffPayload `json:"diff"`
}

// listPendingResponse is the body of GET /repos/{id}/push/pending —
// oldest-first (the store's review-queue order is preserved verbatim).
type listPendingResponse struct {
	Pending []pendingPushDTO `json:"pending"`
}

// pushDecisionResponse is the body of a successful approve/reject.
type pushDecisionResponse struct {
	PushID    string `json:"push_id"`
	Result    string `json:"result"`
	Forwarded bool   `json:"forwarded"`
}

// toPendingPushDTO projects a stored PendingPush onto the wire shape.
func toPendingPushDTO(p pushverify.PendingPush) pendingPushDTO {
	return pendingPushDTO{
		PushID:         p.PushID,
		HeldAt:         p.HeldAt.UTC().Format(time.RFC3339),
		ClientIdentity: p.ClientIdentity,
		RefSummary:     refSummary(p.RefTuples),
		ChangeCount:    p.Diff.TotalFiles,
		Diff:           p.Diff,
	}
}

// refSummary renders the server-derived "refs/heads/x (oldShort → newShort)"
// summary from the captured ref tuples, short OIDs, one clause per ref.
func refSummary(tuples []pushverify.RefTuple) string {
	parts := make([]string, 0, len(tuples))
	for _, t := range tuples {
		parts = append(parts, fmt.Sprintf("%s (%s → %s)", t.Name, shortOID(t.Old), shortOID(t.New)))
	}
	return strings.Join(parts, ", ")
}

// shortOID abbreviates a full object id to the conventional 7 characters.
func shortOID(oid string) string {
	if len(oid) > 7 {
		return oid[:7]
	}
	return oid
}

// ---------------------------------------------------------------------------
// Error mapping + audit detail helpers
// ---------------------------------------------------------------------------

// pushStaleCopy is the EXACT sanitized 409 body for an ErrStale approve (the
// UI-SPEC copy discipline): it names the situation and the operator action,
// never a raw value. The pending row survives — the admin rejects it.
const pushStaleCopy = "this push can no longer be forwarded as reviewed (the staged content changed) — reject it and ask the developer to push again"

// writePushVerifyError maps a seam error onto the 29-01 sentinel→status
// contract with sanitized, value-free bodies (T-29-03-06):
//
//	ErrNotFound → 404 (generic "not found" — idempotent double-approve safe)
//	ErrStale    → 409 (fixed staged-content-changed copy; row intact)
//	ErrUpstream → 502 (held-safe; the push remains held, admin retries)
//	ErrBusy     → 503 (bounded lock not acquired; try again)
//
// Anything else is an internal failure — generic 500 via s.fail (logged,
// value-free). The underlying gateway error text is logged server-side only.
func (s *server) writePushVerifyError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, pushverify.ErrNotFound):
		s.notFound(w)
	case errors.Is(err, pushverify.ErrStale):
		writeError(w, s.deps.Logger, http.StatusConflict, pushStaleCopy)
	case errors.Is(err, pushverify.ErrUpstream):
		s.deps.Logger.Printf("api: push verification: upstream failure (push remains held): %v", err)
		writeError(w, s.deps.Logger, http.StatusBadGateway, "the upstream push failed — the push remains held for review")
	case errors.Is(err, pushverify.ErrBusy):
		writeError(w, s.deps.Logger, http.StatusServiceUnavailable, "the repository is busy — try again shortly")
	default:
		s.fail(w, err)
	}
}

// pushIDParam reads + validates the {pushId} path value as a canonical UUID
// BEFORE any store/seam call (T-29-03-07, V5). A malformed id is a 400 with a
// fixed message (the raw value is never echoed).
func (s *server) pushIDParam(w http.ResponseWriter, r *http.Request) (string, bool) {
	raw := r.PathValue("pushId")
	if len(raw) != 36 {
		writeError(w, s.deps.Logger, http.StatusBadRequest, "invalid push id")
		return "", false
	}
	if _, err := uuid.Parse(raw); err != nil {
		writeError(w, s.deps.Logger, http.StatusBadRequest, "invalid push id")
		return "", false
	}
	return raw, true
}

// recordAuditDetail is the ADDITIVE Detail-carrying variant of recordAudit
// (existing recordAudit callers are untouched). Same fail-open posture
// (D-05/D-06): a nil audit service is a no-op and a Record error is logged but
// never aborts the mutation. Actor/resource are scrubbed exactly like
// recordAudit; detail is writer-built JSON (fixed keys + UUID-validated push
// id), never raw client input.
func (s *server) recordAuditDetail(ctx context.Context, p *auth.Principal, action, resource string, result audit.Result, detail []byte) {
	if s.deps.Audit == nil {
		return
	}
	ev := audit.Event{
		TenantID: p.Tenant.ID,
		Plane:    audit.PlaneMgmt,
		Actor:    sanitizeAuditText(p.User.Email),
		Action:   action,
		Resource: sanitizeAuditText(resource),
		Result:   result,
		Detail:   detail,
	}
	if err := s.deps.Audit.Record(ctx, ev); err != nil {
		s.deps.Logger.Printf("api: audit record failed (skipping): %v", err)
	}
}

// pushDecisionDetail builds the {"maturity":"LOW","push_id":...} Detail JSONB
// for the approve/reject audit events (D-06): a push is only ever held while
// the repo derives LOW, so the recorded maturity is the LOW that gated it.
func pushDecisionDetail(pushID string) []byte {
	detail, err := json.Marshal(struct {
		Maturity string `json:"maturity"`
		PushID   string `json:"push_id"`
	}{Maturity: string(pushverify.LevelLow), PushID: pushID})
	if err != nil {
		return nil
	}
	return detail
}

// pushApproveFailedDetail builds the Detail JSONB for a FAILED approve
// attempt (WR-08): the fixed-vocabulary sentinel category rides alongside the
// UUID-validated push id — never raw error text (which could embed
// server-side values). Categories mirror the writePushVerifyError mapping.
func pushApproveFailedDetail(pushID string, err error) []byte {
	category := "internal"
	switch {
	case errors.Is(err, pushverify.ErrNotFound):
		category = "not_found"
	case errors.Is(err, pushverify.ErrStale):
		category = "stale"
	case errors.Is(err, pushverify.ErrUpstream):
		category = "upstream"
	case errors.Is(err, pushverify.ErrBusy):
		category = "busy"
	}
	detail, merr := json.Marshal(struct {
		Maturity string `json:"maturity"`
		PushID   string `json:"push_id"`
		Error    string `json:"error"`
	}{Maturity: string(pushverify.LevelLow), PushID: pushID, Error: category})
	if merr != nil {
		return nil
	}
	return detail
}

// ---------------------------------------------------------------------------
// Freeze-side maturity signals (D-01 signals 1+2, called from handleFreezeMapping)
// ---------------------------------------------------------------------------

// recordFreezeSignals stamps the freeze-side maturity signals at the
// post-freeze chokepoint (D-01, 29-RESEARCH Pattern 3 — freeze-time, never
// lazily-on-read, so a transient can never flip HIGH→LOW mid-stream):
//
//  1. last_freeze_at — ALWAYS (the stability-predicate input).
//  2. roundtrip_verified_at — ONLY after the Anonymize→Deanonymize
//     byte-identity proof over the just-frozen table succeeds.
//
// Signals are FAIL-OPEN (logged + swallowed): a MISSING signal can only keep
// the repo LOW — the safe direction — while the push gate itself fails CLOSED
// gateway-side. A signal failure must therefore never fail the freeze
// response. The caller has already nil-checked s.deps.PushVerification.
func (s *server) recordFreezeSignals(ctx context.Context, tenantID, repoID string, prodStore engine.Store) {
	// Signal 1 — last_freeze_at, always stamped on a successful freeze.
	if err := s.deps.PushVerification.RecordFreeze(ctx, tenantID, repoID); err != nil {
		s.deps.Logger.Printf("api: freeze: record freeze signal (non-fatal): %v", err)
	}

	// Signal 2 — the freeze-time round-trip proof. On any error or mismatch the
	// mark is SKIPPED (logged): the repo cannot reach HIGH until a later freeze
	// verifies — the conservative direction.
	ok, err := s.freezeRoundtripProof(tenantID, prodStore)
	if err != nil {
		s.deps.Logger.Printf("api: freeze: roundtrip proof error — roundtrip_verified_at not stamped (non-fatal): %v", err)
		return
	}
	if !ok {
		s.deps.Logger.Printf("api: freeze: roundtrip proof did not verify — roundtrip_verified_at not stamped (repo stays LOW until a later freeze verifies)")
		return
	}
	if err := s.deps.PushVerification.MarkRoundtripVerified(ctx, tenantID, repoID); err != nil {
		s.deps.Logger.Printf("api: freeze: mark roundtrip verified (non-fatal): %v", err)
	}
}

// freezeRoundtripProof runs the D-01 signal-2 byte-identity proof over the
// CURRENT frozen table: seed a THROWAWAY engine store from the production
// per-tenant List (READ-ONLY — the mapping_repo_preview seeding pattern; the
// production store is NEVER written, T-28B-04), build a synthetic probe
// document containing every frozen Original (sorted, newline-joined), and
// assert Deanonymize(Anonymize(probe)) == probe byte-for-byte (the
// roundtrip_table_test.go proof shape).
//
// An EMPTY table returns (false, nil): the vacuous proof is refused — an empty
// mapping cannot reach HIGH anyway (Derive requires mappingCount > 0), so not
// stamping is the conservative no-op.
func (s *server) freezeRoundtripProof(tenantID string, prodStore engine.Store) (bool, error) {
	entries, err := prodStore.List() // production store READ-ONLY
	if err != nil {
		return false, fmt.Errorf("list production store: %w", err)
	}
	if len(entries) == 0 {
		return false, nil
	}

	throwaway := newMemStore()
	originals := make([]string, 0, len(entries))
	for _, e := range entries {
		if perr := throwaway.Put(e.Original, e.Fake, e.Category); perr != nil {
			return false, fmt.Errorf("seed throwaway store: %w", perr)
		}
		originals = append(originals, e.Original)
	}
	eng, err := engine.New(s.previewSecret(tenantID), throwaway)
	if err != nil {
		return false, fmt.Errorf("build throwaway engine: %w", err)
	}

	// Deterministic probe: every frozen Original, sorted, newline-joined. The
	// sweep is store-driven (Phase 26), so Anonymize substitutes each original
	// and mints NOTHING — the throwaway store is read, never grown.
	sort.Strings(originals)
	probe := []byte(strings.Join(originals, "\n") + "\n")

	anon, err := eng.Anonymize(probe)
	if err != nil {
		return false, fmt.Errorf("anonymize probe: %w", err)
	}
	restored, err := eng.Deanonymize(anon)
	if err != nil {
		return false, fmt.Errorf("deanonymize probe: %w", err)
	}
	return bytes.Equal(restored, probe), nil
}

// ---------------------------------------------------------------------------
// Handlers
// ---------------------------------------------------------------------------

// handleGetPushMaturity reports the repo's derived push-trust level (D-01).
//
// Guard order (copied EXACTLY from handleRepoMappingPreview, T-28B-01; GETs
// omit requireActiveTenant per the read-handler precedent A7):
//
//	principal → requireAdmin → requirePushVerificationService →
//	loadRepoScoped (404 cross-tenant)
func (s *server) handleGetPushMaturity(w http.ResponseWriter, r *http.Request) {
	p, ok := s.principal(w, r)
	if !ok {
		return
	}
	if !s.requireAdmin(w, p) {
		return
	}
	if !s.requirePushVerificationService(w) {
		return
	}
	repo, ok := s.loadRepoScoped(w, r, p, r.PathValue("id"))
	if !ok {
		return
	}

	level, err := s.deps.PushVerification.Maturity(r.Context(), p.Tenant.ID, repo.ID)
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, s.deps.Logger, http.StatusOK, pushMaturityResponse{Level: string(level)})
}

// handleListPendingPushes lists the repo's held pushes, oldest first, with the
// full revealed fake→real diff payload (the deliberate, admin-gated inversion
// of the masked clone preview — D-05/D-10).
//
// Guard order: principal → requireAdmin → requirePushVerificationService →
// loadRepoScoped (GETs omit requireActiveTenant — read-handler precedent A7).
func (s *server) handleListPendingPushes(w http.ResponseWriter, r *http.Request) {
	p, ok := s.principal(w, r)
	if !ok {
		return
	}
	if !s.requireAdmin(w, p) {
		return
	}
	if !s.requirePushVerificationService(w) {
		return
	}
	repo, ok := s.loadRepoScoped(w, r, p, r.PathValue("id"))
	if !ok {
		return
	}

	items, err := s.deps.PushVerification.ListPending(r.Context(), p.Tenant.ID, repo.ID)
	if err != nil {
		s.fail(w, err)
		return
	}
	out := make([]pendingPushDTO, 0, len(items))
	for _, it := range items {
		out = append(out, toPendingPushDTO(it))
	}
	writeJSON(w, s.deps.Logger, http.StatusOK, listPendingResponse{Pending: out})
}

// handleApprovePush forwards a held push to the real upstream through the
// gateway seam (out-of-band replay, fresh credentials) and audits the HUMAN
// decision (PUSH-03/D-06).
//
// Guard order (mutation — requireActiveTenant included): principal →
// requireAdmin → requireActiveTenant → requirePushVerificationService →
// loadRepoScoped (404 cross-tenant). {pushId} is UUID-validated before the
// seam call. Sentinel errors map to 404/409/502/503 with sanitized bodies;
// the pending row survives every non-accepted outcome.
func (s *server) handleApprovePush(w http.ResponseWriter, r *http.Request) {
	p, ok := s.principal(w, r)
	if !ok {
		return
	}
	if !s.requireAdmin(w, p) {
		return
	}
	if !s.requireActiveTenant(w, p) {
		return
	}
	if !s.requirePushVerificationService(w) {
		return
	}
	repo, ok := s.loadRepoScoped(w, r, p, r.PathValue("id"))
	if !ok {
		return
	}
	pushID, ok := s.pushIDParam(w, r)
	if !ok {
		return
	}

	ctx := r.Context()
	if err := s.deps.PushVerification.Approve(ctx, p.Tenant.ID, repo.ID, pushID); err != nil {
		// WR-08: a failed approve is forensically significant — the gateway
		// may already have contacted the upstream (ErrUpstream = a real
		// out-of-band push attempt), and repeated approve attempts against a
		// stale hold are exactly what an auditor needs to see. Record
		// git.push.approve_failed (Result=denied, sentinel category in
		// Detail) with the same fail-open recordAuditDetail posture before
		// answering the sanitized error body.
		s.recordAuditDetail(ctx, p, "git.push.approve_failed", repo.ID,
			audit.ResultDenied, pushApproveFailedDetail(pushID, err))
		s.writePushVerifyError(w, err)
		return
	}

	s.recordAuditDetail(ctx, p, "git.push.approved", repo.ID, audit.ResultOK, pushDecisionDetail(pushID))
	writeJSON(w, s.deps.Logger, http.StatusOK, pushDecisionResponse{
		PushID:    pushID,
		Result:    "approved",
		Forwarded: true,
	})
}

// handleRejectPush discards a held push (no upstream interaction by
// construction) and audits the HUMAN decision as denied (PUSH-03/D-06).
//
// Guard order: identical to approve (mutation chain with requireActiveTenant).
func (s *server) handleRejectPush(w http.ResponseWriter, r *http.Request) {
	p, ok := s.principal(w, r)
	if !ok {
		return
	}
	if !s.requireAdmin(w, p) {
		return
	}
	if !s.requireActiveTenant(w, p) {
		return
	}
	if !s.requirePushVerificationService(w) {
		return
	}
	repo, ok := s.loadRepoScoped(w, r, p, r.PathValue("id"))
	if !ok {
		return
	}
	pushID, ok := s.pushIDParam(w, r)
	if !ok {
		return
	}

	ctx := r.Context()
	if err := s.deps.PushVerification.Reject(ctx, p.Tenant.ID, repo.ID, pushID); err != nil {
		s.writePushVerifyError(w, err)
		return
	}

	s.recordAuditDetail(ctx, p, "git.push.rejected", repo.ID, audit.ResultDenied, pushDecisionDetail(pushID))
	writeJSON(w, s.deps.Logger, http.StatusOK, pushDecisionResponse{
		PushID:    pushID,
		Result:    "rejected",
		Forwarded: false,
	})
}
