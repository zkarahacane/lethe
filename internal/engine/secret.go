// Package engine — secret.go derives per-tenant engine secrets from a single
// master secret using HKDF (RFC 5869).
//
// Multi-tenant model (Phase 9): the gateway holds ONE master secret
// (LETHE_SECRET) and derives a distinct 32-byte secret per tenant. Because
// seedFromValue (generator.go) keys its HMAC-SHA256 with the engine secret,
// deriving a per-tenant secret yields per-tenant fakes for the same original —
// the cryptographic root of tenant isolation. Distinct tenants therefore map
// the same infrastructure value to different plausible fakes, with no shared
// state beyond the master.
//
// The single-tenant path (raw LETHE_SECRET passed straight to engine.New /
// engine.NewWithPatterns) is UNCHANGED. Derivation is opt-in via the Registry
// (registry.go).
package engine

import (
	"crypto/hkdf"
	"crypto/sha256"
	"fmt"
)

// tenantSecretSalt is the fixed, non-secret HKDF salt for tenant-secret
// derivation. Per RFC 5869 the salt need not be secret; a fixed application-
// scoped salt domain-separates Lethe's tenant secrets from any other HKDF use
// of the same master. The "-v1" suffix reserves room to rotate the derivation
// scheme without colliding with already-minted secrets.
var tenantSecretSalt = []byte("lethe-tenant-secret-v1")

// tenantSecretLength is the derived key length in bytes (256-bit), matching the
// HMAC-SHA256 keyspace seedFromValue consumes.
const tenantSecretLength = 32

// DeriveTenantSecret derives a deterministic 32-byte secret for tenantID from
// the master secret using HKDF-SHA256 (RFC 5869, crypto/hkdf, Go 1.24+).
//
// Properties:
//   - Deterministic: the same (master, tenantID) always yields the same 32
//     bytes — required so a tenant's fakes are stable across gateway restarts.
//   - Distinct: different tenantIDs yield different secrets (info binds the
//     tenant id into the expand step), so the same original anonymizes to
//     different fakes per tenant.
//   - Fail-fast: an empty master is rejected (mirrors the New / NewWithPatterns
//     empty-secret gate; D-08).
//
// Security: the derived secret is key material. NEVER log it, never include it
// in error messages, never persist it — it is held only in the per-tenant
// Engine. Callers receive the bytes and must treat them as such.
func DeriveTenantSecret(master []byte, tenantID string) ([]byte, error) {
	if len(master) == 0 {
		return nil, fmt.Errorf("engine: master secret must not be empty")
	}
	// info domain-separates per tenant: HKDF-Expand folds it into the output so
	// distinct tenant ids produce independent secrets from one master PRK.
	info := "tenant:" + tenantID
	secret, err := hkdf.Key(sha256.New, master, tenantSecretSalt, info, tenantSecretLength)
	if err != nil {
		return nil, fmt.Errorf("engine: derive tenant secret: %w", err)
	}
	return secret, nil
}
