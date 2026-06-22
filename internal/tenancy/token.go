// token.go — Personal Access Token (PAT) generation, hashing, and
// verification helpers.
//
// Threat model and hash choice (load-bearing rationale):
//
// A PAT is a HIGH-ENTROPY secret minted by the server — not a user-chosen
// password. With 32 bytes (256 bits) of crypto/rand entropy in the secret
// portion, the value is computationally infeasible to guess or brute-force,
// so the slow, deliberately-expensive password KDFs (bcrypt/scrypt/argon2)
// buy nothing here: their cost exists to defend LOW-entropy human passwords
// against offline dictionary attacks, a threat that does not apply to a random
// 256-bit token. The standard for API tokens (GitHub, GitLab) is therefore a
// single fast cryptographic hash — SHA-256 — over the raw token, stored as hex.
// Fast hashing also keeps the per-request auth lookup (Phase 11 FindByHash)
// cheap: O(1) hash + an indexed equality lookup on token_hash.
//
// The raw token is returned exactly ONCE from GenerateToken/its caller and is
// never persisted; only HashToken's output is stored. VerifyToken recomputes
// the hash and compares in constant time.
package tenancy

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"strings"
)

// tokenPrefix is the GitHub-PAT-style human-recognizable prefix. It makes a
// leaked Lethe token greppable in logs/secret-scanners and unambiguous about
// its origin. The prefix is part of the raw value and therefore part of what
// HashToken digests — it is not stripped before hashing.
const tokenPrefix = "lethe_"

// tokenEntropyBytes is the size of the random secret portion. 32 bytes = 256
// bits — well above the 128-bit floor for an unguessable secret, matching the
// entropy class of GitHub fine-grained PATs.
const tokenEntropyBytes = 32

// GenerateToken mints a new high-entropy PAT in the form
// "lethe_<base64url-no-pad>". The returned raw value is the ONLY time the
// secret exists in plaintext: the caller must surface it to the user once and
// persist only HashToken(raw). Returns a wrapped error only if the system CSPRNG
// fails (crypto/rand.Read), which is treated as fatal by callers.
func GenerateToken() (raw string, err error) {
	b := make([]byte, tokenEntropyBytes)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("tenancy: generate token: %w", err)
	}
	// URL-safe, unpadded base64 keeps the token a single shell-safe, copy-paste
	// friendly word with no '+', '/', or '=' that could trip up Basic-auth or
	// URL embedding in Phase 11.
	return tokenPrefix + base64.RawURLEncoding.EncodeToString(b), nil
}

// HashToken returns the lowercase hex SHA-256 digest of the raw token. This is
// the value stored in tokens.token_hash and looked up at auth time. Stable and
// deterministic: the same raw always hashes to the same hex string, so the
// stored hash is directly comparable to a recomputed one. See the file header
// for why a fast hash (not bcrypt/argon2) is correct for high-entropy PATs.
func HashToken(raw string) string {
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}

// VerifyToken reports whether raw hashes to the stored hex digest. The
// comparison is constant-time (crypto/subtle) so verification latency does not
// leak how many leading hash bytes matched — a timing-side-channel hygiene
// measure even though guessing a 256-bit token is already infeasible.
func VerifyToken(raw, storedHash string) bool {
	got := HashToken(raw)
	return subtle.ConstantTimeCompare([]byte(got), []byte(storedHash)) == 1
}

// LooksLikeToken is a cheap, NON-authenticating shape check: does the candidate
// carry the lethe_ prefix? Phase 11 auth middleware can use it to distinguish a
// PAT from other credential forms before doing the (more expensive) hash
// lookup. It performs NO validation of the secret — never gate access on this.
func LooksLikeToken(candidate string) bool {
	return strings.HasPrefix(candidate, tokenPrefix)
}
