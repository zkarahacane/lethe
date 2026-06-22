// Package pushverify owns the maturity-gated push-side verification state:
// the discrete LOW/HIGH push-trust derivation (D-01) and the Postgres-backed
// store over the migration-0010 tables (push_maturity signal rows +
// pending_push held-push capture).
//
// The maturity level is NEVER stored — only raw signals persist (a clean-push
// counter plus three timestamps), and Derive recomputes the level on every
// read so the stored row can never drift from the formula (D-02). A missing
// row maps to the zero State and therefore derives LOW: the fail-safe
// direction.
//
// All errors are wrapped "pushverify: %w" per the CLAUDE.md convention. The
// package reads no environment: the clean-push threshold is a parameter,
// resolved by cmd/lethe-gateway (ThresholdEnvVar) and passed in.
package pushverify

import (
	"errors"
	"time"
)

// Level is the discrete push-trust state. Exactly two values exist (D-01) —
// there is no intermediate or unknown level anywhere in the package.
type Level string

const (
	// LevelLow gates every push behind hold-for-review.
	LevelLow Level = "LOW"
	// LevelHigh lets clean pushes forward without a hold.
	LevelHigh Level = "HIGH"
)

// DefaultCleanPushThreshold is the number of clean approved pushes required
// before HIGH can clear (A1). Deployments tune it via the ThresholdEnvVar
// environment variable, read by cmd/lethe-gateway — never by this package.
const DefaultCleanPushThreshold = 3

// ThresholdEnvVar names the environment variable that overrides
// DefaultCleanPushThreshold. The env READ happens in cmd/lethe-gateway; this
// package only exports the name (no globals, no env read here).
const ThresholdEnvVar = "LETHE_PUSH_TRUST_THRESHOLD"

// Sentinel errors shared across the gateway seam and the api error mapping
// (plans 29-02/29-03). The api layer translates them to HTTP statuses.
var (
	// ErrNotFound — the pending push row is missing (api: 404).
	ErrNotFound = errors.New("pushverify: pending push not found")
	// ErrStale — the staged shadow content is gone or changed since the hold
	// (api: 409).
	ErrStale = errors.New("pushverify: staged shadow content stale")
	// ErrUpstream — the upstream push failed; the pending row stays intact
	// (api: 502).
	ErrUpstream = errors.New("pushverify: upstream push failed")
	// ErrBusy — the per-repo lock was not acquired within the deadline
	// (api: 503).
	ErrBusy = errors.New("pushverify: repo busy")
)

// State is exactly the persisted migration-0010 push_maturity signal set.
// The zero State is what a missing row derives from — always LOW.
type State struct {
	CleanPushCount      int64      `json:"clean_push_count"`
	LastFreezeAt        *time.Time `json:"last_freeze_at"`
	LastCleanPushAt     *time.Time `json:"last_clean_push_at"`
	RoundtripVerifiedAt *time.Time `json:"roundtrip_verified_at"`
}

// Derive computes the discrete LOW/HIGH push-trust level from the persisted
// signals (D-01, 29-RESEARCH Pattern 3). It is a PURE function:
//
//	HIGH ⇔ mappingCount > 0
//	     ∧ RoundtripVerifiedAt != nil
//	     ∧ (LastFreezeAt == nil ∨ RoundtripVerifiedAt >= LastFreezeAt)
//	     ∧ CleanPushCount >= threshold
//	     ∧ (LastFreezeAt == nil ∨ (LastCleanPushAt != nil ∧ LastCleanPushAt > LastFreezeAt))
//
// Anything else is LOW. The last conjunct is the freeze-quiet predicate: any
// freeze after the last clean push breaks stability until at least one NEW
// clean approved push lands — without resetting the counter.
func Derive(s State, mappingCount int, threshold int) Level {
	// Signal 1 — the mapping is non-empty: nothing is anonymized until frozen,
	// so an empty table means push verification has nothing to trust yet.
	if mappingCount <= 0 {
		return LevelLow
	}

	// Signal 2 — the round-trip proof ran, and ran for the CURRENT table: a
	// verification older than the last freeze proved a table that no longer
	// exists. The boundary counts (>=): freeze-time verification is current.
	if s.RoundtripVerifiedAt == nil {
		return LevelLow
	}
	if s.LastFreezeAt != nil && s.RoundtripVerifiedAt.Before(*s.LastFreezeAt) {
		return LevelLow
	}

	// Signal 3a — the clean approved push track record is long enough.
	if s.CleanPushCount < int64(threshold) {
		return LevelLow
	}

	// Signal 3b — freeze-quiet: no freeze since the last clean push. A freeze
	// breaks stability until at least one NEW clean push lands (strict >, so a
	// push at the exact freeze instant does not count). Never-frozen repos
	// satisfy this trivially.
	if s.LastFreezeAt != nil &&
		(s.LastCleanPushAt == nil || !s.LastCleanPushAt.After(*s.LastFreezeAt)) {
		return LevelLow
	}

	return LevelHigh
}
