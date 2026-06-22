package inspect

// Namer maps an entity's real root token to a themed, coherent single-word
// fake root. The probe parameter is a collision offset: when the first fake
// candidate is already taken in the mapping Store, the caller increments probe
// and retries (matching the getOrGenerate retry loop in engine/generator.go).
//
// # Data-minimization seam
//
// Namer is the ONLY stage in the inspect pipeline that is safe to externalize
// to an off-box or cloud backend. A Namer implementation needs ONLY the shape
// and theme of the desired fake — it does NOT need the real infrastructure
// value to generate a plausible substitute. A future cloud Namer could receive
// a request like "give me a celestial-themed single word of FQDN-label shape"
// and return a result without ever learning the real root.
//
// This design preserves the core thesis even in future cloud-assisted tiers:
// real values never leave the gateway box via the Namer interface.
//
// Tier-0 implementation: HMAC-SHA256 seeding (via engine.SeedForRoot) plus
// gofakeit-based themed word generation and DNS-label sanitization. The same
// seeding contract as the engine generators is used so the advisory suggestion
// agrees byte-for-byte with what the frozen Store entry would yield (RESEARCH
// Pitfall 1).
//
// # IPv4 anonymization
//
// FakeIPv4 routes IPv4 candidates through the engine's structure-preserving
// private-IP generator (GEN-02) instead of token substitution. IP octets are
// numeric and never EqualFold a textual family root, so applyFakeRoot is a
// no-op on IPv4 — without this method every IPv4 candidate would pass through
// unchanged. FakeIPv4 preserves the private /8 prefix, keeps the 4-octet shape,
// and is deterministic from the same HMAC seeding contract as FakeRoot.
type Namer interface {
	FakeRoot(realRoot string, probe uint64) string
	FakeIPv4(original string, probe uint64) string
}
