// id.go — application-side primary-key generation.
//
// Management entities use TEXT PKs holding application-generated UUIDv4 strings
// rather than Postgres uuid columns + a server-side default. This avoids a hard
// dependency on a uuid/pgcrypto extension being installed on the target
// Postgres (managed flavors vary), keeps the schema portable, and lets tests
// construct rows without a round-trip. google/uuid is pure Go, no CGO, and is
// already in the module graph.
package tenancy

import "github.com/google/uuid"

// newID returns a fresh random UUIDv4 in canonical string form. Used by the
// repositories' Create methods to populate the id column. uuid.NewString panics
// only if the system CSPRNG is unavailable — the same fatal condition under
// which GenerateToken errors — which is acceptable for an ID mint.
func newID() string {
	return uuid.NewString()
}
