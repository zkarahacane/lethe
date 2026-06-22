package main

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

const (
	rawToken  = "lethe_pat_RAWSECRET"       // matches fake genToken
	tokenHash = "HASH(lethe_pat_RAWSECRET)" // matches fake hashToken(raw)
)

// TestTokenCreate_PrintsRawExactlyOnce is the core secrecy invariant: the raw
// token appears on stdout exactly once with a one-time notice, the stored value
// is the HASH (never the raw), and the hash is never printed.
func TestTokenCreate_PrintsRawExactlyOnce(t *testing.T) {
	f := newFakeStores()
	defer f.install()()

	code, out, errb := runArgs(t, "token", "create", "--user", "usr-1", "--name", "ci")
	require.Equal(t, 0, code)
	require.Empty(t, errb)

	// raw printed exactly once
	require.Equal(t, 1, strings.Count(out, rawToken), "raw token must appear exactly once on stdout")
	// one-time notice present
	require.Contains(t, out, "will NOT be shown again")
	// the hash must NEVER be printed
	require.NotContains(t, out, tokenHash)
	require.NotContains(t, out, "HASH(")

	// persisted record stores ONLY the hash, never the raw token
	require.Len(t, f.tokens, 1)
	require.Equal(t, tokenHash, f.tokens[0].TokenHash)
	require.NotEqual(t, rawToken, f.tokens[0].TokenHash, "raw token must not be persisted")
}

// TestTokenCreate_WithScopesAndExpiry verifies scopes/expiry are parsed and
// passed through, and the raw is still the only secret on stdout.
func TestTokenCreate_WithScopesAndExpiry(t *testing.T) {
	f := newFakeStores()
	defer f.install()()

	code, out, _ := runArgs(t, "token", "create", "--user", "usr-1",
		"--scopes", "clone,push", "--expires", "24h")
	require.Equal(t, 0, code)
	require.Equal(t, 1, strings.Count(out, rawToken))

	require.Len(t, f.tokens, 1)
	require.Equal(t, []string{"clone", "push"}, f.tokens[0].Scopes)
	require.NotNil(t, f.tokens[0].ExpiresAt)
	require.Equal(t, fixedTime.Add(24*60*60*1e9), *f.tokens[0].ExpiresAt)
}

// TestTokenList_NeverPrintsHash ensures listing tokens never leaks the stored
// hash and never prints the raw (which is unrecoverable anyway).
func TestTokenList_NeverPrintsHash(t *testing.T) {
	f := newFakeStores()
	defer f.install()()

	// seed a token via create
	_, _, _ = runArgs(t, "token", "create", "--user", "usr-1", "--name", "ci",
		"--scopes", "clone", "--expires", "1h")

	code, out, _ := runArgs(t, "token", "list", "--user", "usr-1")
	require.Equal(t, 0, code)

	// shows id/name/scopes/created/expires columns
	require.Contains(t, out, "ID")
	require.Contains(t, out, "NAME")
	require.Contains(t, out, "SCOPES")
	require.Contains(t, out, "EXPIRES")
	require.Contains(t, out, "tok-1")
	require.Contains(t, out, "ci")
	require.Contains(t, out, "clone")

	// NEVER the hash, NEVER the raw
	require.NotContains(t, out, tokenHash)
	require.NotContains(t, out, "HASH(")
	require.NotContains(t, out, rawToken)
}

func TestTokenCreate_MissingUser(t *testing.T) {
	f := newFakeStores()
	defer f.install()()
	code, _, errb := runArgs(t, "token", "create")
	require.Equal(t, 2, code)
	require.Contains(t, errb, "requires --user")
}

func TestTokenCreate_BadExpires(t *testing.T) {
	f := newFakeStores()
	defer f.install()()
	code, out, errb := runArgs(t, "token", "create", "--user", "usr-1", "--expires", "whenever")
	require.Equal(t, 1, code)
	require.Empty(t, out, "no token should be printed on a parse error")
	require.Contains(t, errb, "neither")
	require.Empty(t, f.tokens, "no token persisted on parse error")
}

func TestTokenRevoke(t *testing.T) {
	f := newFakeStores()
	defer f.install()()
	_, _, _ = runArgs(t, "token", "create", "--user", "usr-1")

	code, out, _ := runArgs(t, "token", "revoke", "--id", "tok-1")
	require.Equal(t, 0, code)
	require.Contains(t, out, "revoked token tok-1")
	require.Empty(t, f.tokens)

	// Revoking an absent id is an idempotent no-op success, mirroring
	// tenancy.TokenRepo.Delete (SQL DELETE affecting zero rows is not an
	// error) — the same contract every other lethe-admin delete verb follows.
	code, out, _ = runArgs(t, "token", "revoke", "--id", "tok-1")
	require.Equal(t, 0, code)
	require.Contains(t, out, "revoked token tok-1")
}
