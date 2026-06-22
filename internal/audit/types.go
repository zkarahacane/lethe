// Package audit defines the queryable audit-store domain model and its
// Postgres-backed data-access layer (Phase 16 — Audit Store + Org Status +
// Invite Flow).
//
// Every management-plane mutation and git-plane operation is recorded as an
// Event scoped to one tenant. The actor is FREE TEXT (D-02): a mgmt event's
// actor is the authenticated user's email; a git event's actor is the sanitized
// X-Forwarded-User client value with an "unknown" fallback (a clone has no users
// row, so actor cannot be a FK). The store persists bytes verbatim and is NOT
// the log-injection surface — control-byte sanitization of free-text fields is
// the WRITERS' responsibility (api/gateway) before calling Record (D-04).
//
// Domain types carry NO JSON tags: the api package serializes through an
// explicit DTO, the same discipline the tenancy package follows. Errors are
// wrapped "audit: %w" per the CLAUDE.md convention.
package audit

import "time"

// Plane is which plane emitted an audit Event. The DB CHECK constraint on
// audit_events.plane enforces the same set; Valid is the application-side gate.
type Plane string

const (
	// PlaneGit marks a git-plane event (clone / push through the gateway).
	PlaneGit Plane = "git"
	// PlaneMgmt marks a management-plane event (an API mutation).
	PlaneMgmt Plane = "mgmt"
)

// Valid reports whether p is one of the recognized planes.
func (p Plane) Valid() bool {
	return p == PlaneGit || p == PlaneMgmt
}

// Result is the verdict an audit Event records. The DB CHECK constraint on
// audit_events.result enforces the same set; Valid is the application-side gate.
type Result string

const (
	// ResultOK marks a permitted, successful operation.
	ResultOK Result = "ok"
	// ResultDenied marks an authenticated-but-unauthorized operation (403).
	ResultDenied Result = "denied"
	// ResultUnauthorized marks an unauthenticated operation (401).
	ResultUnauthorized Result = "unauthorized"
)

// Valid reports whether r is one of the recognized results.
func (r Result) Valid() bool {
	return r == ResultOK || r == ResultDenied || r == ResultUnauthorized
}

// Event is one recorded audit entry, scoped to exactly one tenant. It carries NO
// JSON tags — the api package owns the wire DTO (no secret is ever serialized).
//
// Detail is the audit_events.detail JSONB column: structured per-action extras,
// nil when there are none. It is opaque to the store. Free-text fields (Actor,
// Action, Resource, Detail) are sanitized by the writer before Record (D-04);
// the store persists them verbatim.
type Event struct {
	ID        string
	TenantID  string
	Plane     Plane
	Actor     string
	Action    string
	Resource  string
	Result    Result
	Detail    []byte // JSONB; nil when no extras
	CreatedAt time.Time
}

// Filter is the consumer-side query the store's List accepts. The api handler
// builds it from query params: D-15 filters by actor/action/resource and a time
// range; D-18 paginates with the Before created_at cursor.
//
// Actor, Action and Resource add equality predicates when non-empty. Before
// (the cursor) excludes rows at-or-after it; After bounds the range from below.
// Limit is clamped to a sane default/max by the store when out of range.
type Filter struct {
	Actor    string
	Action   string
	Resource string
	Before   *time.Time
	After    *time.Time
	Limit    int
}
