// Package engine — generator.go contains plausible fake value generation
// using HMAC-SHA256 seeded gofakeit instances.
//
// Design (Plan 01-03):
//   - seedFromValue derives a uint64 seed from the original value using HMAC-SHA256
//     keyed with the server secret. This prevents mapping forgery if the bbolt
//     file leaks (GEN-05, T-01-10).
//   - 4 category-specific generators (FQDN, IPv4, Namespace, Hostname) each create
//     their own gofakeit.New(seed) instance — no shared faker state.
//   - generateForCategory dispatches by category and panics on unknown values
//     (programming error, not user input).
//   - (e *Engine) getOrGenerate adds a bijection collision retry loop on top
//     (up to 1000 attempts using seed+i) before returning an explicit error.
package engine

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base32"
	"encoding/binary"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/brianvoe/gofakeit/v7"
	"github.com/zkarahacane/lethe/internal/types"
)

// ErrUnknownCategory is the sentinel Propose returns when the requested
// category is not one of the five known constants (fqdn, ipv4, namespace,
// hostname, term). It exists because Propose is the FIRST path where a
// client-chosen (request-body) category can reach the engine:
// generateForCategory deliberately PANICS on unknown categories (its contract
// assumes only the detector's known constants reach it), so Propose validates
// up front and REST callers map this sentinel to a 400. The message carries no
// raw category value — client-controlled input is never echoed (T-JXB-03).
var ErrUnknownCategory = errors.New("engine: unknown category")

// opaqueRef returns a non-reversible hash prefix of s suitable for inclusion
// in error messages, log entries and metrics labels. It exists so the engine
// never leaks the plaintext infrastructure value into a diagnostic that may be
// shipped off-host (T-01-14, PROJECT thesis: "the mapping must NEVER touch
// the machine that talks to the LLM" — logs on the gateway are technically
// server-side but routinely shipped to a central log aggregator).
//
// The first 8 bytes of SHA-256 are base32-encoded for compactness and case
// insensitivity. SHA-256 (not HMAC) is sufficient here — the goal is collision
// resistance for diagnostic correlation, not authentication.
func opaqueRef(s string) string {
	h := sha256.Sum256([]byte(s))
	return base32.StdEncoding.EncodeToString(h[:8])
}

// envSuffixes lists the namespace environment discriminators preserved
// during anonymization. Order matters: longer suffixes (preprod, staging)
// MUST come before shorter ones (prod) so that the prefix match below picks
// the most specific suffix first.
var envSuffixes = []string{"preprod", "staging", "prod", "dev", "qa", "uat", "test"}

// sanitizeLabel converts a gofakeit word into a DNS/RFC-1123-safe label:
// lowercase, spaces and underscores become hyphens, anything else
// outside [a-z0-9-] is stripped. gofakeit's word lists occasionally include
// multi-word entries ("prairie dog", "fire ant") and capitalised proper nouns,
// neither of which are valid in DNS labels or K8s namespace names.
func sanitizeLabel(s string) string {
	s = strings.ToLower(s)
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z':
			b.WriteRune(r)
		case r >= '0' && r <= '9':
			b.WriteRune(r)
		case r == ' ' || r == '_' || r == '-':
			b.WriteRune('-')
		}
		// All other runes (punctuation, accents, control chars) are dropped.
	}
	out := b.String()
	// Collapse repeated hyphens and trim leading/trailing hyphens — RFC 1123
	// labels cannot start or end with `-`.
	for strings.Contains(out, "--") {
		out = strings.ReplaceAll(out, "--", "-")
	}
	out = strings.Trim(out, "-")
	if out == "" {
		// Defensive: gofakeit always returns non-empty words for the methods
		// we use, but if a future word list ever yielded all-punctuation we
		// fall back to a deterministic non-empty label.
		return "x"
	}
	return out
}

// seedFromValue derives a deterministic uint64 seed from the original value
// and the server secret using HMAC-SHA256.
//
// Security: HMAC with server secret prevents mapping forgery even if the
// bbolt file is leaked. Do NOT use plain hash(original) — use HMAC (GEN-05,
// T-01-10).
//
// The returned uint64 is the first 8 bytes of the HMAC digest interpreted
// as big-endian. For any reasonable input + non-empty secret this will be
// effectively non-zero (the probability of a 64-bit zero collision is 2^-64).
// gofakeit.New(0) would switch to crypto/rand mode and be non-deterministic
// (Pitfall 6, T-01-09) — we guard against this both with TestSeedFromValueNonZero
// (probabilistic spot-check) and with a runtime fallback below: if the first
// 8 bytes are exactly zero, fall back to bytes [8:16]; if those are also zero
// (probability 2^-128), use a constant non-zero salt. This keeps the function
// deterministic for every possible input and makes the zero-seed case
// impossible at runtime.
func seedFromValue(original string, secret []byte) uint64 {
	mac := hmac.New(sha256.New, secret)
	mac.Write([]byte(original))
	hash := mac.Sum(nil) // 32 bytes
	seed := binary.BigEndian.Uint64(hash[:8])
	if seed == 0 {
		seed = binary.BigEndian.Uint64(hash[8:16])
		if seed == 0 {
			// Astronomically improbable but mathematically possible. A
			// deterministic non-zero constant keeps the function pure.
			seed = 0xdeadbeefcafebabe
		}
	}
	return seed
}

// generateFQDN produces a plausible internal FQDN from the seeded faker (GEN-01).
//
// Output format: "<animal>.<noun>.<noun>.internal" — always 3 labels + the
// `internal` TLD. The result is lowercased because gofakeit may return
// title-cased words and DNS labels are case-insensitive but canonically lowercase.
//
// Example: "atlas.ridge.harbor.internal"
func generateFQDN(seed uint64) string {
	f := gofakeit.New(seed)
	return sanitizeLabel(f.Animal()) + "." +
		sanitizeLabel(f.Noun()) + "." +
		sanitizeLabel(f.Noun()) + ".internal"
}

// generateIPv4 produces a plausible IPv4 address preserving the original
// first octet (the /8 prefix) (GEN-02).
//
// Input:  "10.42.3.15"   → Output: "10.91.7.22"
// Input:  "192.168.1.1"  → Output: "192.<n>.<n>.<n>"
// Input:  "172.16.0.1"   → Output: "172.<n>.<n>.<n>"
//
// If the original is malformed (no dot) or carries a non-canonical first
// octet (leading zeros like "010", out-of-range values like "300", non-decimal
// characters), the prefix defaults to "10". The detector (DET-02) guarantees
// 4-octet inputs but strconv.Atoi accepts leading-zero forms during validation
// in isValidPrivateIPv4, so we re-canonicalize at the generator boundary.
//
// Octets are formatted with strconv.Itoa (NOT fmt.Sprintf("%03d", ...)) so the
// output never contains leading-zero octets like "010.x.y.z" which would
// be malformed in some downstream tooling.
func generateIPv4(original string, seed uint64) string {
	f := gofakeit.New(seed)
	prefix := "10"
	if idx := strings.IndexByte(original, '.'); idx > 0 {
		candidate := original[:idx]
		// Accept only canonical decimal octets in [0,255] without leading zeros.
		// The detector should have filtered out malformed values, but defend at
		// the boundary so a relaxed detector cannot leak a malformed IP into
		// the anonymized output.
		if n, err := strconv.Atoi(candidate); err == nil && n >= 0 && n <= 255 &&
			strconv.Itoa(n) == candidate {
			prefix = candidate
		}
	}
	o2 := f.IntRange(1, 254)
	o3 := f.IntRange(1, 254)
	o4 := f.IntRange(1, 254)
	return prefix + "." + strconv.Itoa(o2) + "." + strconv.Itoa(o3) + "." + strconv.Itoa(o4)
}

// generateNamespace produces a plausible Kubernetes namespace preserving
// the environment suffix from the original (GEN-03).
//
// Input:  "payment-service-prod"  → Output: "river-cascade-prod"
// Input:  "auth-svc-staging"      → Output: "harbor-meadow-staging"
//
// If the original does not end with a recognised env suffix (-prod, -staging,
// -dev, -qa, -uat, -test, -preprod) the fallback env is "dev". The detector
// (DET-03) guarantees an env suffix is present in real inputs, so the
// fallback is only relevant for defensive testing.
//
// CRITICAL: gofakeit nouns are title-cased — strings.ToLower is mandatory
// because K8s namespace names are restricted to lowercase RFC 1123 labels.
func generateNamespace(original string, seed uint64) string {
	f := gofakeit.New(seed)
	envSuffix := "dev"
	for _, s := range envSuffixes {
		if strings.HasSuffix(original, "-"+s) {
			envSuffix = s
			break
		}
	}
	return sanitizeLabel(f.Noun()) + "-" + sanitizeLabel(f.Noun()) + "-" + envSuffix
}

// generateHostname produces a plausible datacenter hostname (GEN-04).
//
// Output format: "<adjective>-<noun>-NN.zoneN" where NN is a zero-padded
// 2-digit integer in [1,99] and N is a single digit in [1,9].
//
// Example: "maple-leaf-07.zone4"
//
// CRITICAL: strings.ToLower on adjective+noun — gofakeit may return
// title-cased words, and DNS hostnames are canonically lowercase.
func generateHostname(seed uint64) string {
	f := gofakeit.New(seed)
	num := f.IntRange(1, 99)
	zone := f.IntRange(1, 9)
	return sanitizeLabel(f.Adjective()) + "-" + sanitizeLabel(f.Noun()) + "-" +
		fmt.Sprintf("%02d", num) + ".zone" + strconv.Itoa(zone)
}

// generateTerm produces a plausible single-word fake for an operator-supplied
// custom term (CategoryTerm), preserving the case pattern of the matched token.
//
// To keep case-variants of the same base term readable (e.g. "prometheus" and
// "Prometheus" and "PROMETHEUS" map to lower/Title/UPPER forms of the SAME base
// fake word), the base fake is derived from the LOWERCASED original. The
// matched token's case pattern is then applied to that base:
//
//	all-lower ("prometheus")  → lower base   ("zephyr")
//	Title     ("Prometheus")  → Title base   ("Zephyr")
//	ALL-UPPER ("PROMETHEUS")  → upper base   ("ZEPHYR")
//	mixed     ("ProMetheus")  → base as-is   ("zephyr")
//
// The base word is a single gofakeit noun, sanitized to [a-z0-9] (no spaces, no
// hyphens) so it is a plausible single identifier-like token unlikely to clash
// with the structured-detector fakes. Determinism: the base seed is
// HMAC(secret, lower(original)), so the same term always yields the same base.
//
// The seed argument carries the collision-retry offset added by getOrGenerate
// (base+i). Because that base was computed from the exact-case original, we
// re-derive a lower-cased base seed here and fold in the caller's offset so the
// retry loop still explores distinct candidates while keeping case-variants
// aligned to the same starting word.
func generateTerm(original string, secret []byte, seed uint64) string {
	lower := strings.ToLower(original)
	baseSeed := seedFromValue(lower, secret)
	// Fold the caller's retry offset (seed - seedFromValue(original)) onto the
	// lower-cased base seed so collisions still advance the candidate.
	offset := seed - seedFromValue(original, secret)
	f := gofakeit.New(baseSeed + offset)

	base := sanitizeTermWord(f.Noun())
	return applyCasePattern(original, base)
}

// sanitizeTermWord reduces a gofakeit word to a single lowercase [a-z0-9]
// token: spaces/underscores/hyphens and any other rune are stripped (NOT
// turned into hyphens — a term fake must be a single unbroken word). Falls
// back to a deterministic non-empty token if everything is stripped.
func sanitizeTermWord(s string) string {
	s = strings.ToLower(s)
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		}
	}
	out := b.String()
	if out == "" {
		return "term"
	}
	return out
}

// applyCasePattern rewrites base to follow the case pattern of token:
//   - token all-lowercase (or has no cased letters) → base lowercased
//   - token all-uppercase                            → base uppercased
//   - token Title-case (upper first, rest lower)     → base Title-cased
//   - anything else (mixed)                          → base unchanged (lower)
//
// base is assumed lowercase (sanitizeTermWord guarantees this).
func applyCasePattern(token, base string) string {
	hasLetter := false
	hasLower := false
	hasUpper := false
	for _, r := range token {
		switch {
		case r >= 'a' && r <= 'z':
			hasLetter = true
			hasLower = true
		case r >= 'A' && r <= 'Z':
			hasLetter = true
			hasUpper = true
		}
	}
	switch {
	case !hasLetter || (hasLower && !hasUpper):
		return base // all-lower / no cased letters
	case hasUpper && !hasLower:
		return strings.ToUpper(base)
	case isTitleCase(token):
		return titleCase(base)
	default:
		return base // mixed
	}
}

// isTitleCase reports whether token is Title-cased: first cased letter is
// upper and every subsequent letter is lower.
func isTitleCase(token string) bool {
	seenFirst := false
	for _, r := range token {
		isUpper := r >= 'A' && r <= 'Z'
		isLower := r >= 'a' && r <= 'z'
		if !isUpper && !isLower {
			continue
		}
		if !seenFirst {
			if !isUpper {
				return false
			}
			seenFirst = true
			continue
		}
		if isUpper {
			return false
		}
	}
	return seenFirst
}

// titleCase upper-cases the first letter of base (already lowercase).
func titleCase(base string) string {
	if base == "" {
		return base
	}
	r := []rune(base)
	if r[0] >= 'a' && r[0] <= 'z' {
		r[0] -= 'a' - 'A'
	}
	return string(r)
}

// generateForCategory dispatches to the category-specific generator.
//
// The seed parameter allows the bijection retry loop in getOrGenerate to
// try seed+1, seed+2, … on collision.
//
// Panics on unknown category — this is a programming error inside the engine
// (the detector is the only producer of Category values, and it can only emit
// the 4 known constants). Returning an error here would force every caller
// to handle an impossible branch.
//
// secret is needed by the term generator (CategoryTerm) to re-derive the
// lower-cased base seed; the structured generators ignore it.
func generateForCategory(original string, cat types.Category, seed uint64, secret []byte) string {
	switch cat {
	case types.CategoryFQDN:
		return generateFQDN(seed)
	case types.CategoryIPv4:
		return generateIPv4(original, seed)
	case types.CategoryNamespace:
		return generateNamespace(original, seed)
	case types.CategoryHostname:
		return generateHostname(seed)
	case types.CategoryTerm:
		return generateTerm(original, secret, seed)
	default:
		panic(fmt.Sprintf("engine: generateForCategory: unknown category %q", cat))
	}
}

// Mint is the exported freeze-time minter: it returns the fake for original,
// generating and persisting a new deterministic mapping if one does not yet
// exist (ENG-04, bijection-safe). It is the SAME primitive the engine used to
// invoke implicitly per detected span before Phase 26 ("the vanne") removed
// detection from the clone path. It is now an explicit, off-the-clone-path
// operation: freeze (inspect) and the advisory dry-run preview call it to
// populate a store; the clone itself (Anonymize) NEVER mints.
//
// Errors are already "engine:"-prefixed by getOrGenerate; Mint passes them
// through unchanged so callers see the same opaque-ref discipline.
func (e *Engine) Mint(original string, cat Category) (string, error) {
	return e.getOrGenerate(original, cat)
}

// Propose returns the deterministic fake the engine WOULD mint for original
// WITHOUT persisting anything (quick-260612-jxb).
//
// WHY IT EXISTS: the REST freeze handler fills empty manual-entry fakes before
// inspect.FreezeWithStats. Calling Mint there would store.Put the row BEFORE
// the inspect freeze guards run (ecosystem refusal, UTF-8 validation,
// bijection/conflict checks, empty-fake backstop) — a literal guard bypass: an
// ecosystem value would be persisted by the mint and then "refused" by a guard
// whose refusal counter would lie. Propose runs the SAME Get-first
// short-circuit (an existing row returns its existing fake) and the SAME
// seedFromValue/generateForCategory candidate loop with GetReverse collision
// probing as Mint/getOrGenerate, but it OMITS the final store.Put: the caller
// fills the proposal in memory only, and the unchanged freeze path performs
// the guarded, idempotent, audited write. A refused row's proposed fake is
// simply discarded.
//
// WHY IT VALIDATES THE CATEGORY: this is the first path where a client-chosen
// (admin-authenticated, but still request-body) category reaches the engine.
// generateForCategory's contract is to PANIC on unknown categories (a
// programming error when only detector constants can reach it) — that panic
// must stay unreachable from REST. Propose therefore validates cat against the
// five known constants FIRST and returns a wrapped ErrUnknownCategory (no raw
// category echo) on anything else; generateForCategory itself is untouched.
func (e *Engine) Propose(original string, cat Category) (string, error) {
	switch cat {
	case types.CategoryFQDN, types.CategoryIPv4, types.CategoryNamespace,
		types.CategoryHostname, types.CategoryTerm:
		// Known category — proceed to the deterministic derivation.
	default:
		return "", fmt.Errorf("engine: propose: %w", ErrUnknownCategory)
	}

	if fake, found, err := e.store.Get(original); err != nil {
		return "", fmt.Errorf("engine: store get: %w", err)
	} else if found {
		// Get-first short-circuit: an already-mapped original keeps its fake.
		return fake, nil
	}

	return e.generateCollisionFree(original, cat)
}

// getOrGenerate returns the fake value for original from the store if it
// already exists, otherwise it generates a new one with bijection collision
// retry (the shared generateCollisionFree loop) and persists the mapping
// (ENG-04, T-01-11). store.Put also enforces bijection at the storage layer —
// defence in depth.
func (e *Engine) getOrGenerate(original string, cat types.Category) (string, error) {
	if fake, found, err := e.store.Get(original); err != nil {
		return "", fmt.Errorf("engine: store get: %w", err)
	} else if found {
		return fake, nil
	}

	candidate, err := e.generateCollisionFree(original, cat)
	if err != nil {
		return "", err
	}
	if err := e.store.Put(original, candidate, cat); err != nil {
		return "", fmt.Errorf("engine: store put: %w", err)
	}
	return candidate, nil
}

// generateCollisionFree is the candidate-selection loop shared by getOrGenerate
// (persisting — Mint) and Propose (non-persisting): derive the HMAC seed base
// from original, then try seed, seed+1, seed+2, … up to 1000 attempts, probing
// the reverse bucket on each attempt to skip candidates already claimed by a
// DIFFERENT original. It performs NO store write — getOrGenerate persists the
// returned candidate via store.Put; Propose returns it as-is by design.
//
// Returns an error after 1000 retries; this is effectively impossible for the
// gofakeit vocabulary size but is bounded to prevent an infinite loop on
// pathological input. Error messages carry only opaque refs — never the raw
// value.
func (e *Engine) generateCollisionFree(original string, cat types.Category) (string, error) {
	base := seedFromValue(original, e.secret)
	for i := uint64(0); i < 1000; i++ {
		candidate := generateForCategory(original, cat, base+i, e.secret)

		existing, reverseFound, err := e.store.GetReverse(candidate)
		if err != nil {
			return "", fmt.Errorf("engine: store get reverse: %w", err)
		}
		if reverseFound && existing != original {
			continue // collision — try next seed offset
		}
		return candidate, nil
	}
	return "", fmt.Errorf("engine: bijection exhausted for value <%s> after 1000 retries", opaqueRef(original))
}
