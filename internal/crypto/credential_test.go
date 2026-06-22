package crypto_test

import (
	"bytes"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zkarahacane/lethe/internal/crypto"
)

// TestCredentialDeriveKey_Deterministic — the same master always yields the
// same 32-byte key (required so a stored credential decrypts across restarts).
func TestCredentialDeriveKey_Deterministic(t *testing.T) {
	master := []byte("a-very-secret-master-value")

	k1, err := crypto.DeriveCredentialKey(master)
	require.NoError(t, err)
	assert.Len(t, k1, 32, "derived key must be 32 bytes (AES-256)")

	k2, err := crypto.DeriveCredentialKey(master)
	require.NoError(t, err)
	assert.Equal(t, k1, k2, "same master must derive the same key")
}

// TestCredentialDeriveKey_DistinctMasters — different masters derive different
// keys (the info string is fixed, so distinction comes from the master alone).
func TestCredentialDeriveKey_DistinctMasters(t *testing.T) {
	k1, err := crypto.DeriveCredentialKey([]byte("master-one"))
	require.NoError(t, err)
	k2, err := crypto.DeriveCredentialKey([]byte("master-two"))
	require.NoError(t, err)
	assert.NotEqual(t, k1, k2, "distinct masters must derive distinct keys")
}

// TestCredentialDeriveKey_EmptyMaster — an empty master is rejected fail-fast,
// mirroring engine.DeriveTenantSecret.
func TestCredentialDeriveKey_EmptyMaster(t *testing.T) {
	_, err := crypto.DeriveCredentialKey(nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "master secret must not be empty")

	_, err = crypto.DeriveCredentialKey([]byte{})
	require.Error(t, err)
}

// TestCredentialRoundTrip — Encrypt then Decrypt returns the exact plaintext.
func TestCredentialRoundTrip(t *testing.T) {
	key, err := crypto.DeriveCredentialKey([]byte("round-trip-master"))
	require.NoError(t, err)

	plaintext := []byte("glpat-aBcDeFgHiJkLmNoPqRsT")
	ciphertext, err := crypto.Encrypt(key, plaintext)
	require.NoError(t, err)

	assert.NotEqual(t, plaintext, ciphertext, "ciphertext must not equal plaintext")
	assert.False(t, bytes.Contains(ciphertext, plaintext), "plaintext must not appear in ciphertext")

	got, err := crypto.Decrypt(key, ciphertext)
	require.NoError(t, err)
	assert.Equal(t, plaintext, got, "decrypt must return the exact plaintext")
}

// TestCredentialNonceUniqueness — two Encrypt calls on the same (key, plaintext)
// produce different ciphertexts (fresh random nonce per call).
func TestCredentialNonceUniqueness(t *testing.T) {
	key, err := crypto.DeriveCredentialKey([]byte("nonce-master"))
	require.NoError(t, err)
	plaintext := []byte("same-input-every-time")

	c1, err := crypto.Encrypt(key, plaintext)
	require.NoError(t, err)
	c2, err := crypto.Encrypt(key, plaintext)
	require.NoError(t, err)

	assert.NotEqual(t, c1, c2, "two encryptions of the same plaintext must differ (random nonce)")

	// Both still decrypt back to the same plaintext.
	d1, err := crypto.Decrypt(key, c1)
	require.NoError(t, err)
	d2, err := crypto.Decrypt(key, c2)
	require.NoError(t, err)
	assert.Equal(t, plaintext, d1)
	assert.Equal(t, plaintext, d2)
}

// TestCredentialDecrypt_WrongKey — decrypting with a different key returns an
// error (GCM auth failure), never the plaintext.
func TestCredentialDecrypt_WrongKey(t *testing.T) {
	good, err := crypto.DeriveCredentialKey([]byte("good-master"))
	require.NoError(t, err)
	bad, err := crypto.DeriveCredentialKey([]byte("bad-master"))
	require.NoError(t, err)

	ciphertext, err := crypto.Encrypt(good, []byte("secret-token"))
	require.NoError(t, err)

	got, err := crypto.Decrypt(bad, ciphertext)
	require.Error(t, err, "wrong key must fail authentication")
	assert.Nil(t, got, "no plaintext is returned on auth failure")
}

// TestCredentialDecrypt_Tampered — flipping a byte in the ciphertext fails the
// GCM authentication tag rather than returning forged plaintext.
func TestCredentialDecrypt_Tampered(t *testing.T) {
	key, err := crypto.DeriveCredentialKey([]byte("tamper-master"))
	require.NoError(t, err)

	ciphertext, err := crypto.Encrypt(key, []byte("authentic-payload"))
	require.NoError(t, err)

	tampered := make([]byte, len(ciphertext))
	copy(tampered, ciphertext)
	tampered[len(tampered)-1] ^= 0xFF // flip the last byte (inside the GCM tag)

	got, err := crypto.Decrypt(key, tampered)
	require.Error(t, err, "tampered ciphertext must fail authentication")
	assert.Nil(t, got)
}

// TestCredentialDecrypt_TooShort — a ciphertext shorter than the GCM nonce is
// rejected with a clear error, never a panic.
func TestCredentialDecrypt_TooShort(t *testing.T) {
	key, err := crypto.DeriveCredentialKey([]byte("short-master"))
	require.NoError(t, err)

	got, err := crypto.Decrypt(key, []byte{0x01, 0x02})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "too short")
	assert.Nil(t, got)
}
