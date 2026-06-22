// id.go — application-side primary-key generation for audit events.
//
// Mirrors internal/tenancy/id.go: audit_events.id is a TEXT PK holding an
// application-generated UUIDv4 string rather than a Postgres uuid column, so the
// schema carries no hard dependency on a uuid/pgcrypto extension. google/uuid is
// pure Go (no CGO) and already in the module graph.
package audit

import "github.com/google/uuid"

// newID returns a fresh random UUIDv4 in canonical string form. Used by
// AuditRepo.Record to populate the id column when the caller leaves it empty.
func newID() string {
	return uuid.NewString()
}
