package pushverify

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

// tp returns a *time.Time for table literals.
func tp(t time.Time) *time.Time { return &t }

// TestDerive is the D-01 truth table: LOW never clears before the mapping is
// proven (empty mapping / unverified round-trip / short track record / freeze
// after the last clean push all derive LOW), and HIGH clears only when ALL
// three signals hold. The threshold is a parameter, never an env read here.
func TestDerive(t *testing.T) {
	// Fixed instants, strictly ordered: t1 < t2 < t3.
	t1 := time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)
	t2 := time.Date(2026, 6, 2, 10, 0, 0, 0, time.UTC)
	t3 := time.Date(2026, 6, 3, 10, 0, 0, 0, time.UTC)

	cases := []struct {
		name         string
		state        State
		mappingCount int
		threshold    int
		want         Level
	}{
		{
			// A missing push_maturity row maps to the zero State → LOW
			// (fail-safe direction).
			name:         "empty mapping derives LOW (zero state)",
			state:        State{},
			mappingCount: 0,
			threshold:    3,
			want:         LevelLow,
		},
		{
			name: "unverified round-trip derives LOW even with a long track record",
			state: State{
				CleanPushCount:  10,
				LastCleanPushAt: tp(t2),
				// RoundtripVerifiedAt nil — never proven.
			},
			mappingCount: 5,
			threshold:    3,
			want:         LevelLow,
		},
		{
			name: "round-trip verified BEFORE the last freeze is stale — LOW",
			state: State{
				CleanPushCount:      10,
				RoundtripVerifiedAt: tp(t1), // verified...
				LastFreezeAt:        tp(t2), // ...then the table changed
				LastCleanPushAt:     tp(t3), // even with a clean push after the freeze
			},
			mappingCount: 5,
			threshold:    3,
			want:         LevelLow,
		},
		{
			name: "track record one short of threshold derives LOW",
			state: State{
				CleanPushCount:      2, // threshold-1
				LastFreezeAt:        tp(t1),
				RoundtripVerifiedAt: tp(t1), // >= freeze
				LastCleanPushAt:     tp(t2), // > freeze
			},
			mappingCount: 5,
			threshold:    3,
			want:         LevelLow,
		},
		{
			name: "freeze AFTER the last clean push breaks stability — LOW until a new clean push",
			state: State{
				CleanPushCount:      5,      // >= threshold
				LastCleanPushAt:     tp(t2), // last clean push...
				LastFreezeAt:        tp(t3), // ...then a freeze
				RoundtripVerifiedAt: tp(t3), // re-verified at that freeze — still LOW
			},
			mappingCount: 5,
			threshold:    3,
			want:         LevelLow,
		},
		{
			name: "freeze with NO clean push ever derives LOW (nil last_clean_push_at)",
			state: State{
				CleanPushCount:      3, // stale counter shape, defensive
				LastFreezeAt:        tp(t1),
				RoundtripVerifiedAt: tp(t1),
				// LastCleanPushAt nil — the freeze-quiet predicate cannot hold.
			},
			mappingCount: 5,
			threshold:    3,
			want:         LevelLow,
		},
		{
			name: "all three signals satisfied derives HIGH",
			state: State{
				CleanPushCount:      3, // == threshold
				LastFreezeAt:        tp(t1),
				RoundtripVerifiedAt: tp(t1), // == freeze: >= holds on the boundary
				LastCleanPushAt:     tp(t2), // strictly after the freeze
			},
			mappingCount: 5,
			threshold:    3,
			want:         LevelHigh,
		},
		{
			name: "never frozen: freeze-quiet predicate trivially satisfied — HIGH",
			state: State{
				CleanPushCount:      3,
				RoundtripVerifiedAt: tp(t1),
				// LastFreezeAt nil AND LastCleanPushAt nil: both freeze-anchored
				// predicates are trivially true.
			},
			mappingCount: 1,
			threshold:    3,
			want:         LevelHigh,
		},
		{
			name: "clean push exactly AT the freeze instant is NOT after it — LOW (strict >)",
			state: State{
				CleanPushCount:      5,
				LastFreezeAt:        tp(t2),
				RoundtripVerifiedAt: tp(t2),
				LastCleanPushAt:     tp(t2), // == freeze: strict > fails
			},
			mappingCount: 5,
			threshold:    3,
			want:         LevelLow,
		},
		{
			name: "threshold honored: counter at threshold derives HIGH",
			state: State{
				CleanPushCount:      3,
				LastFreezeAt:        tp(t1),
				RoundtripVerifiedAt: tp(t1),
				LastCleanPushAt:     tp(t2),
			},
			mappingCount: 5,
			threshold:    3,
			want:         LevelHigh,
		},
		{
			name: "threshold honored: SAME state flips to LOW when threshold rises above counter",
			state: State{
				CleanPushCount:      3,
				LastFreezeAt:        tp(t1),
				RoundtripVerifiedAt: tp(t1),
				LastCleanPushAt:     tp(t2),
			},
			mappingCount: 5,
			threshold:    4, // crossed above CleanPushCount
			want:         LevelLow,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := Derive(tc.state, tc.mappingCount, tc.threshold)
			assert.Equal(t, tc.want, got)
		})
	}
}

// TestDefaultCleanPushThreshold pins the A1 tuning constant so a change is a
// conscious decision, and pins the env var NAME (the read itself lives in
// cmd/lethe-gateway, never in this package).
func TestDefaultCleanPushThreshold(t *testing.T) {
	assert.Equal(t, 3, DefaultCleanPushThreshold)
	assert.Equal(t, "LETHE_PUSH_TRUST_THRESHOLD", ThresholdEnvVar)
}

// TestSentinelErrors pins the exported sentinel set the api error mapping
// (plans 29-02/29-03) branches on.
func TestSentinelErrors(t *testing.T) {
	for name, err := range map[string]error{
		"ErrNotFound": ErrNotFound,
		"ErrStale":    ErrStale,
		"ErrUpstream": ErrUpstream,
		"ErrBusy":     ErrBusy,
	} {
		assert.Error(t, err, name)
	}
}
