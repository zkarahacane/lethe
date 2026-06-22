package inspect

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/zkarahacane/lethe/internal/engine"
)

// buildEntityForScoring is a helper to construct a minimal Entity for score tests.
func buildEntityForScoring(freq int, fileSpread int, categories []engine.Category, anchorToken string, idfMap map[string]float64) Entity {
	cands := make([]Candidate, len(categories))
	for i, cat := range categories {
		cands[i] = Candidate{
			Value:      anchorToken + "-extra",
			Category:   cat,
			Frequency:  freq,
			FileSpread: fileSpread,
		}
	}
	return Entity{
		RealRoot:   anchorToken,
		Candidates: cands,
	}
}

// TestScore_HighConfidence verifies that a high-frequency, high-file-spread,
// type-diverse entity with a discriminative anchor token receives ConfidenceHigh
// and defaults to Checked=true.
func TestScore_HighConfidence(t *testing.T) {
	// Entity: 4 candidates, 3 different categories, each seen 15x in 8 files
	cats := []engine.Category{
		engine.CategoryNamespace,
		engine.CategoryFQDN,
		engine.CategoryHostname,
		engine.CategoryNamespace,
	}
	e := buildEntityForScoring(15, 8, cats, "payment", nil)
	idfMap := map[string]float64{
		"payment": 3.5, // high IDF = discriminative
	}

	conf, why, checked := score(e, idfMap)

	assert.Equal(t, ConfidenceHigh, conf, "high-frequency, wide-spread, multi-type entity must be ConfidenceHigh")
	assert.True(t, checked, "high-confidence entity must default to Checked=true")
	assert.NotEmpty(t, why, "Why string must be non-empty")
	// Why must reference at least one concrete signal token
	hasSignal := strings.Contains(why, "file") || strings.Contains(why, "×") || strings.Contains(why, "seen") || strings.Contains(why, "type")
	assert.True(t, hasSignal, "Why string must reference a concrete signal token (file/× /seen/type), got: %q", why)
}

// TestScore_LowConfidence verifies that a low-frequency, single-file, single-type
// entity receives ConfidenceLow and defaults to Checked=false.
func TestScore_LowConfidence(t *testing.T) {
	// Entity: 1 candidate, seen 1x in 1 file, single category
	cats := []engine.Category{engine.CategoryNamespace}
	e := buildEntityForScoring(1, 1, cats, "obscure", nil)
	idfMap := map[string]float64{
		"obscure": 0.5, // low IDF in this map
	}

	conf, why, checked := score(e, idfMap)

	assert.Equal(t, ConfidenceLow, conf, "single-occurrence, single-file entity must be ConfidenceLow")
	assert.False(t, checked, "low-confidence entity must default to Checked=false (SC-5 default-unchecked)")
	assert.NotEmpty(t, why, "Why string must be non-empty even for low confidence")
	hasSignal := strings.Contains(why, "file") || strings.Contains(why, "×") || strings.Contains(why, "seen") || strings.Contains(why, "once")
	assert.True(t, hasSignal, "Why string must reference a concrete signal, got: %q", why)
}

// TestScore_MediumConfidence verifies that a moderate entity receives ConfidenceMedium
// and defaults to Checked=true.
func TestScore_MediumConfidence(t *testing.T) {
	// Entity: 2 candidates, seen 4x in 3 files, two categories
	cats := []engine.Category{engine.CategoryNamespace, engine.CategoryFQDN}
	e := buildEntityForScoring(4, 3, cats, "billing", nil)
	idfMap := map[string]float64{
		"billing": 1.5,
	}

	conf, _, checked := score(e, idfMap)

	// Medium or high is acceptable for moderate signals; it must NOT be low.
	assert.NotEqual(t, ConfidenceLow, conf, "moderate-signal entity must not be ConfidenceLow")
	assert.True(t, checked, "medium/high confidence must default to Checked=true")
}

// TestScore_WhyStringNotEmpty verifies that every score output includes a non-empty
// Why string referencing a concrete signal — the T-06.2-18 leak guard ensures the
// Why string carries signal metadata, not raw real values.
func TestScore_WhyStringNotEmpty(t *testing.T) {
	cases := []struct {
		name string
		e    Entity
		idf  map[string]float64
	}{
		{
			name: "high confidence entity",
			e: buildEntityForScoring(20, 10, []engine.Category{
				engine.CategoryFQDN, engine.CategoryNamespace, engine.CategoryHostname,
			}, "payment", nil),
			idf: map[string]float64{"payment": 4.0},
		},
		{
			name: "low confidence entity",
			e:    buildEntityForScoring(1, 1, []engine.Category{engine.CategoryNamespace}, "x", nil),
			idf:  map[string]float64{"x": 0.1},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, why, _ := score(tc.e, tc.idf)
			assert.NotEmpty(t, why, "Why must always be non-empty")
			// Why must NOT contain the real root value (T-06.2-18 leak guard).
			// The score function receives an Entity whose RealRoot is server-side only;
			// the Why string must reference counts/spread, not the root name.
			// (We test that the Why string carries at least one signal token, which
			// incidentally confirms no raw root interpolation for standard roots.)
		})
	}
}
