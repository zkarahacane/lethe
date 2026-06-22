// audit_recorder.go is the git-plane → queryable-audit-store seam (Phase 16,
// AUDIT-01 / D-08 / D-09). It is the consumer-defined interface the gateway
// declares (mirroring authz.go's GrantChecker and resolver.go's RepoResolver)
// plus a small best-effort recording helper.
//
// Two invariants are load-bearing here:
//
//   - FAIL-OPEN (D-06/D-08): a failed audit Record is LOGGED and the git
//     operation proceeds. The audit store is a management-plane concern; a
//     Postgres outage must never take down the data-plane (clone/push). The
//     existing WriteAuditLine stdout grep-log (audit.go) stays as a dual-write
//     so the stdout audit survives even when the store is unreachable.
//
//   - SANITIZED ACTOR (D-04 / T-16-13): the git-plane actor is the
//     user-controlled X-Forwarded-User value crossing the reverse-proxy trust
//     boundary. recordGitEvent runs it (and the resource) through
//     sanitizeAuditField — the SAME control-byte scrubber WriteAuditLine uses —
//     BEFORE building the Event, so a hostile client cannot forge a second
//     audit_events row via embedded newlines/control bytes.
package gateway

import (
	"context"

	"github.com/zkarahacane/lethe/internal/audit"
)

// AuditRecorder is the consumer-defined seam between the gateway and the audit
// store; *audit.AuditRepo satisfies it structurally. The gateway calls it
// best-effort (fail-open: a Record error is logged, never blocks the git op —
// D-06/D-08).
//
// Declared at the CONSUMER (gateway), not the producer (audit store), per the
// CLAUDE.md interface convention — exactly like GrantChecker and RepoResolver.
type AuditRecorder interface {
	Record(ctx context.Context, e audit.Event) error
}

// recordGitEvent records one git-plane audit event best-effort. It is a no-op
// when no recorder is wired (h.audit == nil), so the single-tenant path and any
// build without an audit store stay byte-identical.
//
// The actor and resource are run through sanitizeAuditField (D-04 / T-16-13)
// before the Event is built: the actor originates from the reverse proxy's
// X-Forwarded-User header (a clone has no users row, so it is free text with an
// "unknown" fallback, D-02) and a hostile value must not be able to inject a
// second audit_events row. The Plane is always PlaneGit.
//
// A Record error is LOGGED and swallowed (fail-open, D-06/D-08): the caller's
// git operation must proceed regardless. recordGitEvent never returns an error
// for this reason.
func (h *ReadHandler) recordGitEvent(ctx context.Context, tenantID, actor, action, resource string, result audit.Result) {
	h.recordGitEventDetail(ctx, tenantID, actor, action, resource, result, nil)
}

// recordGitEventDetail is the Detail-carrying variant of recordGitEvent
// (Phase 29, PUSH-03/D-06): identical nil-guard, sanitization, and fail-open
// posture, plus an optional Detail JSONB payload on the Event (e.g.
// {"maturity":"LOW"} on a held push). A nil detail leaves Event.Detail unset,
// so recordGitEvent delegating here with nil is byte-identical to the
// pre-Phase-29 behaviour. The audit Result enum and the WriteAuditLine stdout
// format are untouched — maturity rides ONLY in Detail.
func (h *ReadHandler) recordGitEventDetail(ctx context.Context, tenantID, actor, action, resource string, result audit.Result, detail []byte) {
	if h.audit == nil {
		return
	}
	ev := audit.Event{
		TenantID: tenantID,
		Plane:    audit.PlaneGit,
		Actor:    sanitizeAuditField(actor),
		Action:   action,
		Resource: sanitizeAuditField(resource),
		Result:   result,
	}
	if detail != nil {
		ev.Detail = detail
	}
	if err := h.audit.Record(ctx, ev); err != nil {
		// Fail-open: log and continue. Never abort the git op on an audit write
		// failure (D-06/D-08). The error is logged without any secret — the
		// store never echoes credentials, and the resource is a shortHash.
		if h.logger != nil {
			h.logger.Printf("gateway: audit record failed (skipping): %v", err)
		}
	}
}
