package engine

import (
	"bytes"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestDeriveTenantSecret_Deterministic — the same (master, tenantID) always
// yields the same 32 bytes, so a tenant's fakes are stable across restarts.
func TestDeriveTenantSecret_Deterministic(t *testing.T) {
	master := []byte("master-secret")

	a, err := DeriveTenantSecret(master, "acme")
	require.NoError(t, err)
	b, err := DeriveTenantSecret(master, "acme")
	require.NoError(t, err)

	assert.Equal(t, a, b, "same (master, tenant) must derive identical secret")
	assert.Len(t, a, tenantSecretLength, "derived secret must be 32 bytes")
}

// TestDeriveTenantSecret_DistinctTenants — different tenant ids derive
// different secrets, the cryptographic root of per-tenant fakes.
func TestDeriveTenantSecret_DistinctTenants(t *testing.T) {
	master := []byte("master-secret")

	acme, err := DeriveTenantSecret(master, "acme")
	require.NoError(t, err)
	globex, err := DeriveTenantSecret(master, "globex")
	require.NoError(t, err)

	assert.False(t, bytes.Equal(acme, globex), "distinct tenants must derive distinct secrets")
}

// TestDeriveTenantSecret_DistinctMasters — rotating the master changes every
// tenant's derived secret.
func TestDeriveTenantSecret_DistinctMasters(t *testing.T) {
	a, err := DeriveTenantSecret([]byte("master-A"), "acme")
	require.NoError(t, err)
	b, err := DeriveTenantSecret([]byte("master-B"), "acme")
	require.NoError(t, err)

	assert.False(t, bytes.Equal(a, b), "distinct masters must derive distinct secrets for the same tenant")
}

// TestDeriveTenantSecret_EmptyMaster — an empty master is rejected (D-08 gate).
func TestDeriveTenantSecret_EmptyMaster(t *testing.T) {
	_, err := DeriveTenantSecret(nil, "acme")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "master secret must not be empty")

	_, err = DeriveTenantSecret([]byte{}, "acme")
	require.Error(t, err)
}

// TestDeriveTenantSecret_DerivedDiffersFromMaster — the derived secret is not
// the master itself (HKDF actually transforms it).
func TestDeriveTenantSecret_DerivedDiffersFromMaster(t *testing.T) {
	master := []byte("master-secret-that-is-32-bytes!!")
	derived, err := DeriveTenantSecret(master, "acme")
	require.NoError(t, err)
	assert.False(t, bytes.Equal(master, derived), "derived secret must differ from raw master")
}
