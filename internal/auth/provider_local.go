package auth

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"sync"

	"golang.org/x/crypto/argon2"
)

// argon2idVariant is the PHC algorithm tag the encoding uses and the parser
// requires. Only argon2id is accepted (not argon2i/argon2d).
const argon2idVariant = "argon2id"

// argon2Version is the argon2 version embedded in the PHC string. The
// golang.org/x/crypto/argon2 implementation is version 0x13 == 19.
const argon2Version = argon2.Version // 19

// errMalformedHash is an INTERNAL parse error. It never reaches a caller as-is:
// Authenticate maps a malformed stored hash to ErrInvalidCredentials so a
// corrupt row cannot become a distinguishable response (no oracle, no crash).
// It also never carries the hash bytes themselves.
var errMalformedHash = errors.New("auth: malformed password hash")

// argon2 cost-parameter ceilings (WR-04). parseArgon2 rejects a stored PHC string
// whose embedded params exceed these BEFORE calling argon2.IDKey, so a
// malicious/corrupt row (e.g. m=4294967295 ≈ 4 TiB) can never trigger a huge
// allocation that OOM-kills the gateway on the next verify. The ceilings sit far
// above the justified DefaultArgon2Params (64 MiB / t=3 / p=2) yet well below a
// resource-exhaustion regime: 1 GiB memory, 16 iterations, 16 lanes. An
// out-of-range value maps to errMalformedHash, which Authenticate already
// collapses to ErrInvalidCredentials (no oracle, no crash, no allocation).
const (
	maxArgon2MemoryKiB   = 1 << 20 // 1 GiB, in KiB (m=)
	maxArgon2Time        = 16      // iterations (t=)
	maxArgon2Parallelism = 16      // lanes (p=)
)

// dummyVerify lazily computes, ONCE, a fixed well-formed argon2id PHC string
// under THIS PROVIDER's params and verifies password against it — SOLELY to
// equalize timing when the user is absent or the stored hash is NULL/malformed.
// It closes the user-enumeration timing oracle (T-19-02-EN) by burning roughly
// the same CPU/memory a real verify would.
//
// Two reasons it is lazy + per-provider rather than a package-init global
// (WR-03):
//   - package init ran a 64 MiB argon2 hash on EVERY process/test start (incl.
//     the CLI that never logs anyone in); sync.Once defers that cost to the first
//     Authenticate that actually needs the dummy, and
//   - deriving from p.params (not the global default) keeps the equalization
//     FAITHFUL when the configured profile is tuned — the dummy burns the same
//     work the real stored hashes do.
//
// The dummy is NOT a credential (it hashes a fixed throwaway string), so it is
// not secret material; its encoded form is cached on the provider after the
// first build.
func (p *LocalPasswordProvider) dummyVerify(password string) {
	p.dummyOnce.Do(func() {
		dp := p.params
		// A fixed salt is fine here: the dummy is never compared for equality, it
		// exists only to burn equivalent CPU/memory. SaltLen mirrors the provider.
		salt := make([]byte, dp.SaltLen)
		digest := argon2.IDKey([]byte("lethe-dummy-verify"), salt, dp.Time, dp.Memory, dp.Parallelism, dp.KeyLen)
		p.dummyEncoded = encodeArgon2(dp, salt, digest)
	})
	// Burn an equivalent verify against the cached dummy; the result is discarded.
	_, _ = verifyEncoded(p.dummyEncoded, password)
}

// Argon2Params are the cost parameters for the local-password argon2id hash.
// They are encoded into every PHC hash string so they travel WITH the hash and
// can be raised over time without a migration: an old hash verifies under its
// own embedded params while new hashes use the current defaults.
type Argon2Params struct {
	Memory      uint32 // KiB of memory (the m= parameter).
	Time        uint32 // iterations (the t= parameter).
	Parallelism uint8  // lanes (the p= parameter).
	KeyLen      uint32 // derived digest length in bytes.
	SaltLen     uint32 // per-hash random salt length in bytes.
}

// DefaultArgon2Params returns the justified OWASP-aligned interactive-login
// profile: 64 MiB memory, 3 iterations, 2 lanes, 32-byte digest, 16-byte salt.
// Rationale: argon2id with m=64MiB/t=3 costs roughly tens of milliseconds per
// guess on commodity hardware — high enough to throttle offline cracking and
// online guessing while staying snappy for an interactive console sign-in. The
// values live in the PHC string, so raising them later is non-breaking.
func DefaultArgon2Params() Argon2Params {
	return Argon2Params{
		Memory:      64 * 1024, // 64 MiB
		Time:        3,
		Parallelism: 2,
		KeyLen:      32,
		SaltLen:     16,
	}
}

// LocalPasswordProvider is the OSS IdentityProvider: it verifies a human's
// password against an argon2id hash stored in the management-plane users table.
// It is the ONLY provider shipped here; OIDC/LDAP are enterprise providers that
// satisfy the same IdentityProvider interface without changing session issuance.
type LocalPasswordProvider struct {
	verifier CredentialVerifier
	params   Argon2Params

	// dummyOnce/dummyEncoded lazily memoize the timing-equalization dummy hash
	// under this provider's params (WR-03). The expensive argon2 build runs at most
	// once, on the first Authenticate that needs it, NOT at package init.
	dummyOnce    sync.Once
	dummyEncoded string
}

// NewLocalPasswordProvider constructs the provider over a CredentialVerifier
// (satisfied by *tenancy.UserRepo) and the argon2id cost params used when
// HASHING new passwords. Verification reads params from each stored PHC string,
// so these params govern new hashes only.
func NewLocalPasswordProvider(v CredentialVerifier, params Argon2Params) *LocalPasswordProvider {
	return &LocalPasswordProvider{verifier: v, params: params}
}

// Name returns the provider's config name.
func (p *LocalPasswordProvider) Name() string { return ProviderLocalPassword }

// SupportsPasswordLogin reports that the console SHOULD render the
// username/password form for this provider.
func (p *LocalPasswordProvider) SupportsPasswordLogin() bool { return true }

// Hash derives an argon2id digest of password under the provider's params and
// returns the self-describing PHC string
// "$argon2id$v=19$m=<KiB>,t=<iters>,p=<lanes>$<b64salt>$<b64hash>". A fresh
// CSPRNG salt is drawn per call, so two Hash calls on the same password differ.
//
// The password is SECRET: it is never logged and never embedded in an error.
func (p *LocalPasswordProvider) Hash(password string) (string, error) {
	salt := make([]byte, p.params.SaltLen)
	if _, err := rand.Read(salt); err != nil {
		// Carry no plaintext — only an opaque cause.
		return "", fmt.Errorf("auth: read salt: %w", err)
	}
	digest := argon2.IDKey([]byte(password), salt, p.params.Time, p.params.Memory, p.params.Parallelism, p.params.KeyLen)
	return encodeArgon2(p.params, salt, digest), nil
}

// Authenticate resolves a GLOBAL email to a user (AUTH-16 — no tenant), fetches
// the stored argon2id hash, and verifies password against it in constant time.
// The email-only lookup is unambiguous because the phase-20 0009 collision guard
// guarantees email→one users row; the session's active tenant is resolved later,
// at issuance, not here.
//
// User-enumeration defense (T-19-02-EN / T-21-01-EN): unknown email, NULL/empty
// stored hash, a malformed stored hash, and a wrong password ALL run an argon2id
// computation (a dummy verify when no usable stored hash exists) and ALL return
// the SAME ErrInvalidCredentials. The only branch that does NOT collapse to the
// sentinel is a genuine backend failure from the verifier (DB unavailable), which
// is returned wrapped so it stays operationally distinct.
//
// The password, the recomputed digest, and the stored hash are NEVER logged and
// NEVER placed in an error message.
func (p *LocalPasswordProvider) Authenticate(ctx context.Context, email, password string) (*Identity, error) {
	user, found, err := p.verifier.GetByEmail(ctx, email)
	if err != nil {
		return nil, fmt.Errorf("auth: resolve user: %w", err)
	}

	var stored string
	if found {
		hash, ok, hErr := p.verifier.GetPasswordHash(ctx, user.ID)
		if hErr != nil {
			return nil, fmt.Errorf("auth: load password hash: %w", hErr)
		}
		// ok==false would mean the row vanished between the two reads; treat as
		// absent. A NULL/empty hash also leaves stored == "".
		if ok {
			stored = hash
		}
	}

	if stored == "" {
		// No usable stored hash (unknown user OR NULL hash). Burn equivalent work
		// against the lazily-built, params-faithful dummy so timing does not betray
		// the user's absence, then fail identically to a wrong password.
		p.dummyVerify(password)
		return nil, ErrInvalidCredentials
	}

	ok, vErr := verifyEncoded(stored, password)
	if vErr != nil {
		// A malformed stored PHC string is treated as a credential failure (no
		// oracle, no crash) — never surfaced as a distinguishable error.
		return nil, ErrInvalidCredentials
	}
	if !ok {
		return nil, ErrInvalidCredentials
	}

	return &Identity{UserID: user.ID, Email: user.Email}, nil
}

// encodeArgon2 renders params + salt + digest as a PHC-style argon2id string.
// Salt and digest are base64 (RawStdEncoding, no padding) per the de-facto PHC
// convention used by the reference implementations.
func encodeArgon2(p Argon2Params, salt, digest []byte) string {
	return fmt.Sprintf("$%s$v=%d$m=%d,t=%d,p=%d$%s$%s",
		argon2idVariant,
		argon2Version,
		p.Memory, p.Time, p.Parallelism,
		base64.RawStdEncoding.EncodeToString(salt),
		base64.RawStdEncoding.EncodeToString(digest),
	)
}

// verifyEncoded parses a stored PHC argon2id string, recomputes the digest of
// password under the embedded params, and constant-time-compares it against the
// stored digest. It returns (match, nil) on a well-formed hash and
// (false, errMalformedHash) when the string cannot be parsed — the caller maps
// the latter to ErrInvalidCredentials. The comparison uses
// subtle.ConstantTimeCompare (no early-exit byte compare → no timing channel,
// T-19-02-TM).
func verifyEncoded(encoded, password string) (bool, error) {
	params, salt, want, err := parseArgon2(encoded)
	if err != nil {
		return false, err
	}
	got := argon2.IDKey([]byte(password), salt, params.Time, params.Memory, params.Parallelism, params.KeyLen)
	return subtle.ConstantTimeCompare(got, want) == 1, nil
}

// parseArgon2 reads m/t/p + salt + digest out of a PHC argon2id string. It is
// strict: the variant must be argon2id, the version must match, and every field
// must decode — otherwise it returns errMalformedHash WITHOUT echoing the input.
// KeyLen is derived from the decoded digest length so verifyEncoded recomputes
// at exactly the stored width regardless of the current default profile.
func parseArgon2(encoded string) (Argon2Params, []byte, []byte, error) {
	// $argon2id$v=19$m=65536,t=3,p=2$<b64salt>$<b64hash>
	parts := strings.Split(encoded, "$")
	if len(parts) != 6 || parts[0] != "" {
		return Argon2Params{}, nil, nil, errMalformedHash
	}
	if parts[1] != argon2idVariant {
		return Argon2Params{}, nil, nil, errMalformedHash
	}

	var version int
	if _, err := fmt.Sscanf(parts[2], "v=%d", &version); err != nil || version != argon2Version {
		return Argon2Params{}, nil, nil, errMalformedHash
	}

	var p Argon2Params
	if _, err := fmt.Sscanf(parts[3], "m=%d,t=%d,p=%d", &p.Memory, &p.Time, &p.Parallelism); err != nil {
		return Argon2Params{}, nil, nil, errMalformedHash
	}
	if p.Memory == 0 || p.Time == 0 || p.Parallelism == 0 {
		return Argon2Params{}, nil, nil, errMalformedHash
	}
	// Clamp attacker-influenceable cost params to sane maxima BEFORE the digest is
	// recomputed (WR-04). The params travel WITH the hash so they can be raised
	// without migration, but an unbounded m=/t=/p= from a malicious or corrupt row
	// could force argon2.IDKey into an enormous allocation (OOM/DoS). An
	// out-of-range value is treated as a malformed hash — collapsed to
	// ErrInvalidCredentials upstream — and never allocates.
	if p.Memory > maxArgon2MemoryKiB || p.Time > maxArgon2Time || p.Parallelism > maxArgon2Parallelism {
		return Argon2Params{}, nil, nil, errMalformedHash
	}

	salt, err := base64.RawStdEncoding.DecodeString(parts[4])
	if err != nil || len(salt) == 0 {
		return Argon2Params{}, nil, nil, errMalformedHash
	}
	digest, err := base64.RawStdEncoding.DecodeString(parts[5])
	if err != nil || len(digest) == 0 {
		return Argon2Params{}, nil, nil, errMalformedHash
	}

	p.SaltLen = uint32(len(salt))
	p.KeyLen = uint32(len(digest))
	return p, salt, digest, nil
}

// Compile-time assurance the provider satisfies the consumer-defined seam.
var _ IdentityProvider = (*LocalPasswordProvider)(nil)
