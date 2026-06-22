package auth

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zkarahacane/lethe/internal/tenancy"
)

// fakeVerifier is an in-memory CredentialVerifier: it maps a GLOBAL email
// (AUTH-16 — no tenant disambiguation) to a user and a user id to a stored
// password hash, so the provider can be exercised with no Postgres. It mirrors
// the tenancy.UserRepo semantics exactly:
//   - GetByEmail miss            -> (nil, false, nil)
//   - GetPasswordHash miss user  -> ("", false, nil)
//   - GetPasswordHash NULL hash  -> ("", true, nil)   (stored as the empty string)
//   - GetPasswordHash has a hash -> (hash, true, nil)
type fakeVerifier struct {
	users  map[string]*tenancy.User // key: email (global lookup)
	hashes map[string]string        // key: userID; value: PHC string ("" == NULL)
	hasRow map[string]bool          // key: userID; whether the user row exists
}

func newFakeVerifier() *fakeVerifier {
	return &fakeVerifier{
		users:  map[string]*tenancy.User{},
		hashes: map[string]string{},
		hasRow: map[string]bool{},
	}
}

// add registers a user with a password hash, keyed by its GLOBAL email. Pass an
// empty hash to model a user whose password_hash column is NULL. tenantID is
// retained only to populate the user's TenantID field — the lookup itself is by
// email alone (AUTH-16).
func (f *fakeVerifier) add(tenantID, userID, email, hash string) {
	u := &tenancy.User{ID: userID, TenantID: tenantID, Email: email, Role: "member", Status: "active"}
	f.users[email] = u
	f.hashes[userID] = hash
	f.hasRow[userID] = true
}

func (f *fakeVerifier) GetByEmail(_ context.Context, email string) (*tenancy.User, bool, error) {
	u, ok := f.users[email]
	if !ok {
		return nil, false, nil
	}
	return u, true, nil
}

func (f *fakeVerifier) GetPasswordHash(_ context.Context, id string) (string, bool, error) {
	if !f.hasRow[id] {
		return "", false, nil
	}
	return f.hashes[id], true, nil
}

func newLocalProvider(v CredentialVerifier) *LocalPasswordProvider {
	return NewLocalPasswordProvider(v, DefaultArgon2Params())
}

func TestLocalPasswordProvider_NameAndSupportsLogin(t *testing.T) {
	p := newLocalProvider(newFakeVerifier())
	assert.Equal(t, "local-password", p.Name())
	assert.True(t, p.SupportsPasswordLogin())
}

func TestLocalPasswordProvider_HashEncodingAndDeterminismOfSalt(t *testing.T) {
	p := newLocalProvider(newFakeVerifier())

	h1, err := p.Hash("correct horse battery staple")
	require.NoError(t, err)
	h2, err := p.Hash("correct horse battery staple")
	require.NoError(t, err)

	// The justified default profile must be encoded in the PHC string.
	assert.True(t, strings.HasPrefix(h1, "$argon2id$v=19$m=65536,t=3,p=2$"),
		"hash must start with the justified default profile, got %q", h1)

	// Two hashes of the same password MUST differ (per-call random salt).
	assert.NotEqual(t, h1, h2, "a fresh random salt must make repeated hashes differ")

	// The plaintext must never appear inside the encoded hash.
	assert.NotContains(t, h1, "correct horse battery staple")
}

func TestLocalPasswordProvider_AuthenticateRoundTrip(t *testing.T) {
	v := newFakeVerifier()
	p := newLocalProvider(v)

	const (
		tenantID = "tnt_1"
		userID   = "usr_1"
		email    = "alice@example.com"
		password = "S3cret-passw0rd!"
	)
	hash, err := p.Hash(password)
	require.NoError(t, err)
	v.add(tenantID, userID, email, hash)

	id, err := p.Authenticate(context.Background(), email, password)
	require.NoError(t, err)
	require.NotNil(t, id)
	assert.Equal(t, userID, id.UserID)
	assert.Equal(t, email, id.Email)
}

func TestLocalPasswordProvider_FailuresAreIndistinguishable(t *testing.T) {
	v := newFakeVerifier()
	p := newLocalProvider(v)

	const (
		tenantID = "tnt_1"
		password = "S3cret-passw0rd!"
	)
	goodHash, err := p.Hash(password)
	require.NoError(t, err)
	v.add(tenantID, "usr_known", "known@example.com", goodHash)
	// A user with a NULL (empty) hash: PAT-only / invited / future-SSO.
	v.add(tenantID, "usr_nohash", "nohash@example.com", "")

	tampered := goodHash[:len(goodHash)-4] // truncated PHC string

	cases := []struct {
		name           string
		email          string
		password       string
		registerStored func() // optional extra setup
	}{
		{name: "wrong password", email: "known@example.com", password: "wrong"},
		{name: "unknown email", email: "ghost@example.com", password: password},
		{name: "null hash user", email: "nohash@example.com", password: password},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			id, err := p.Authenticate(context.Background(), tc.email, tc.password)
			assert.Nil(t, id, "no identity on failure")
			require.Error(t, err)
			assert.True(t, errors.Is(err, ErrInvalidCredentials),
				"every credential failure must map to ErrInvalidCredentials, got %v", err)
			// The error must not leak the stored hash or the password.
			assert.NotContains(t, err.Error(), goodHash)
			assert.NotContains(t, err.Error(), password)
		})
	}

	t.Run("tampered/truncated stored PHC string", func(t *testing.T) {
		v.add(tenantID, "usr_tampered", "tampered@example.com", tampered)
		// Must NOT panic; must map to ErrInvalidCredentials (no oracle, no crash).
		id, err := p.Authenticate(context.Background(), "tampered@example.com", password)
		assert.Nil(t, id)
		require.Error(t, err)
		assert.True(t, errors.Is(err, ErrInvalidCredentials),
			"a malformed stored hash must be treated as ErrInvalidCredentials, got %v", err)
	})
}

// TestParseArgon2_ClampsAbsurdParams proves parseArgon2 REJECTS a stored PHC
// string whose cost params exceed the sane ceilings BEFORE argon2.IDKey would
// allocate (WR-04). An absurd m= (≈4 TiB) maps to errMalformedHash — never a huge
// allocation — and is collapsed to ErrInvalidCredentials by Authenticate.
func TestParseArgon2_ClampsAbsurdParams(t *testing.T) {
	// A well-formed salt+digest segment lifted from a real default-profile hash so
	// only the params differ across cases.
	p := newLocalProvider(newFakeVerifier())
	good, err := p.Hash("anything")
	require.NoError(t, err)
	parts := splitDollar(good) // ["", "argon2id", "v=19", "m=65536,t=3,p=2", salt, digest]
	require.Len(t, parts, 6)
	saltSeg, digestSeg := parts[4], parts[5]

	mk := func(paramSeg string) string {
		return "$argon2id$v=19$" + paramSeg + "$" + saltSeg + "$" + digestSeg
	}

	cases := []struct {
		name      string
		paramSeg  string
		wantValid bool
	}{
		{name: "absurd m= (4 TiB)", paramSeg: "m=4294967295,t=3,p=2"},
		{name: "m= just over 1 GiB ceiling", paramSeg: "m=1048577,t=3,p=2"},
		{name: "t= over ceiling", paramSeg: "m=65536,t=17,p=2"},
		{name: "p= over ceiling", paramSeg: "m=65536,t=3,p=17"},
		{name: "at ceiling is accepted", paramSeg: "m=1048576,t=16,p=16", wantValid: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, _, _, perr := parseArgon2(mk(tc.paramSeg))
			if tc.wantValid {
				assert.NoError(t, perr, "params at the ceiling must parse")
				return
			}
			require.Error(t, perr)
			assert.True(t, errors.Is(perr, errMalformedHash),
				"out-of-range params must be errMalformedHash (no allocation), got %v", perr)
		})
	}
}

// TestAuthenticate_AbsurdStoredParamsAreInvalidCredentials proves that a stored
// row with an absurd m= surfaces as a uniform ErrInvalidCredentials at the
// Authenticate boundary (no oracle, no OOM) — the end-to-end WR-04 guarantee.
func TestAuthenticate_AbsurdStoredParamsAreInvalidCredentials(t *testing.T) {
	v := newFakeVerifier()
	p := newLocalProvider(v)

	good, err := p.Hash("S3cret-passw0rd!")
	require.NoError(t, err)
	parts := splitDollar(good)
	require.Len(t, parts, 6)
	absurd := "$argon2id$v=19$m=4294967295,t=3,p=2$" + parts[4] + "$" + parts[5]

	v.add("tnt_1", "usr_absurd", "absurd@example.com", absurd)

	id, err := p.Authenticate(context.Background(), "absurd@example.com", "S3cret-passw0rd!")
	assert.Nil(t, id)
	require.Error(t, err)
	assert.True(t, errors.Is(err, ErrInvalidCredentials),
		"an absurd-param stored hash must be ErrInvalidCredentials (never an allocation), got %v", err)
}

// TestLocalPasswordProvider_DummyVerifyLazyAndParamsFaithful proves the timing-
// equalization dummy is built lazily (WR-03): authenticating an UNKNOWN user
// burns a real argon2 verify (so absence is not a fast path) and succeeds without
// a package-init dummy. It also confirms the dummy tracks the provider's params
// by constructing the provider with a tuned (smaller) profile.
func TestLocalPasswordProvider_DummyVerifyLazyAndParamsFaithful(t *testing.T) {
	// A deliberately small profile so the test stays fast while still exercising the
	// per-provider (not global-default) dummy derivation.
	tuned := Argon2Params{Memory: 8 * 1024, Time: 1, Parallelism: 1, KeyLen: 32, SaltLen: 16}
	v := newFakeVerifier()
	p := NewLocalPasswordProvider(v, tuned)

	// Unknown user → ErrInvalidCredentials, and the dummy verify ran (no panic, no
	// fast-path). A second call reuses the memoized dummy (sync.Once) without error.
	for i := 0; i < 2; i++ {
		id, err := p.Authenticate(context.Background(), "ghost@example.com", "whatever")
		assert.Nil(t, id)
		assert.True(t, errors.Is(err, ErrInvalidCredentials))
	}

	// The dummy was built under THIS provider's tuned params (faithful timing
	// equalization): it parses back to the tuned profile.
	require.NotEmpty(t, p.dummyEncoded, "dummy must be built lazily on first need")
	params, _, _, perr := parseArgon2(p.dummyEncoded)
	require.NoError(t, perr)
	assert.Equal(t, tuned.Memory, params.Memory, "dummy must use the provider's memory param")
	assert.Equal(t, tuned.Time, params.Time)
	assert.Equal(t, tuned.Parallelism, params.Parallelism)
}

// errVerifier is a CredentialVerifier whose GetByEmail returns a backend error —
// to prove Authenticate surfaces it WRAPPED, distinct from ErrInvalidCredentials.
type errVerifier struct{ err error }

func (e errVerifier) GetByEmail(_ context.Context, _ string) (*tenancy.User, bool, error) {
	return nil, false, e.err
}

func (e errVerifier) GetPasswordHash(_ context.Context, _ string) (string, bool, error) {
	return "", false, nil
}

// TestLocalPasswordProvider_BackendErrorIsWrappedNotInvalidCredentials proves a
// backend failure from the verifier is returned as a wrapped error that is
// operationally distinct — it does NOT satisfy errors.Is(err, ErrInvalidCredentials)
// (so an operator can tell a store outage from a bad credential, while a remote
// attacker still cannot — the unauthenticated handler maps it to a generic 500).
func TestLocalPasswordProvider_BackendErrorIsWrappedNotInvalidCredentials(t *testing.T) {
	backendErr := errors.New("db unavailable")
	p := NewLocalPasswordProvider(errVerifier{err: backendErr}, DefaultArgon2Params())

	id, err := p.Authenticate(context.Background(), "alice@example.com", "whatever")
	assert.Nil(t, id)
	require.Error(t, err)
	assert.False(t, errors.Is(err, ErrInvalidCredentials),
		"a backend failure must NOT collapse into ErrInvalidCredentials")
	assert.True(t, errors.Is(err, backendErr), "the underlying backend error must be wrapped, not swallowed")
}

// splitDollar splits a PHC string on '$' for the param-substitution tests.
func splitDollar(s string) []string { return strings.Split(s, "$") }
