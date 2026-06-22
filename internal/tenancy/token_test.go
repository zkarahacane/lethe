package tenancy

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestGenerateToken_Shape — a minted token carries the lethe_ prefix, is
// recognized by LooksLikeToken, and has substantial entropy past the prefix.
func TestGenerateToken_Shape(t *testing.T) {
	raw, err := GenerateToken()
	require.NoError(t, err)
	assert.True(t, strings.HasPrefix(raw, "lethe_"), "token must carry lethe_ prefix")
	assert.True(t, LooksLikeToken(raw))
	// 32 random bytes -> 43 base64url chars (unpadded) + 6-char prefix.
	secret := strings.TrimPrefix(raw, "lethe_")
	assert.GreaterOrEqual(t, len(secret), 43, "secret portion must be high-entropy")
}

// TestGenerateToken_Unique — two mints differ (CSPRNG, not a constant).
func TestGenerateToken_Unique(t *testing.T) {
	a, err := GenerateToken()
	require.NoError(t, err)
	b, err := GenerateToken()
	require.NoError(t, err)
	assert.NotEqual(t, a, b)
}

// TestHashToken_Deterministic — same raw -> same hex hash; different raw ->
// different hash; output is 64-char lowercase hex (SHA-256).
func TestHashToken_Deterministic(t *testing.T) {
	raw := "lethe_example-fixed-token-value"
	h1 := HashToken(raw)
	h2 := HashToken(raw)
	assert.Equal(t, h1, h2, "hash must be deterministic")
	assert.Len(t, h1, 64, "sha256 hex is 64 chars")
	assert.Equal(t, strings.ToLower(h1), h1, "hash must be lowercase hex")
	assert.NotEqual(t, h1, HashToken(raw+"x"), "different input must hash differently")
}

// TestVerifyToken_RoundTrip — generate -> hash -> verify succeeds; a wrong raw
// or wrong stored hash fails.
func TestVerifyToken_RoundTrip(t *testing.T) {
	raw, err := GenerateToken()
	require.NoError(t, err)
	hash := HashToken(raw)

	assert.True(t, VerifyToken(raw, hash), "correct raw must verify against its hash")
	assert.False(t, VerifyToken(raw+"tampered", hash), "tampered raw must not verify")
	assert.False(t, VerifyToken(raw, HashToken("other")), "wrong stored hash must not verify")
	assert.False(t, VerifyToken("", hash), "empty raw must not verify")
}

// TestParsePermission — read/write parse; anything else errors.
func TestParsePermission(t *testing.T) {
	for _, ok := range []string{"read", "write"} {
		p, err := ParsePermission(ok)
		require.NoError(t, err, "%q must parse", ok)
		assert.Equal(t, Permission(ok), p)
		assert.True(t, p.Valid())
	}
	for _, bad := range []string{"", "READ", "admin", "rw", "delete"} {
		_, err := ParsePermission(bad)
		assert.Error(t, err, "%q must be rejected", bad)
	}
}

// TestPermissionValid — the two constants are valid, the zero value is not.
func TestPermissionValid(t *testing.T) {
	assert.True(t, PermissionRead.Valid())
	assert.True(t, PermissionWrite.Valid())
	assert.False(t, Permission("").Valid())
	assert.False(t, Permission("write ").Valid())
}

// TestToken_Expired — nil ExpiresAt never expires; a past expiry is expired; a
// future expiry is not; the boundary (expiry == now) counts as expired.
func TestToken_Expired(t *testing.T) {
	now := time.Date(2026, 5, 30, 12, 0, 0, 0, time.UTC)
	past := now.Add(-time.Hour)
	future := now.Add(time.Hour)

	assert.False(t, (&Token{ExpiresAt: nil}).Expired(now), "no-expiry token never expires")
	assert.True(t, (&Token{ExpiresAt: &past}).Expired(now), "past expiry is expired")
	assert.False(t, (&Token{ExpiresAt: &future}).Expired(now), "future expiry is not expired")
	assert.True(t, (&Token{ExpiresAt: &now}).Expired(now), "expiry == now counts as expired")
}

// TestNewID_Unique — id mint returns distinct non-empty values.
func TestNewID_Unique(t *testing.T) {
	a, b := newID(), newID()
	assert.NotEmpty(t, a)
	assert.NotEqual(t, a, b)
}
