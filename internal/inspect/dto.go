package inspect

import "github.com/zkarahacane/lethe/internal/engine"

// ProposalVersion is the frozen version string for the JSON DTO contract.
// Bump this constant (and add a migration path) on any breaking schema change.
const ProposalVersion = "inspect.v1"

// Confidence is a three-tier human-readable confidence level attached to each
// suggestion and entity.
type Confidence string

const (
	// ConfidenceHigh indicates strong signal: high frequency, wide file-spread,
	// discriminative identifying token.
	ConfidenceHigh Confidence = "high"

	// ConfidenceMedium indicates moderate signal: seen in multiple files or
	// moderate frequency, but with some ambiguity.
	ConfidenceMedium Confidence = "medium"

	// ConfidenceLow indicates weak signal: rare occurrence or high false-positive
	// probability. Low-confidence entities default to Checked=false in the
	// review UI.
	ConfidenceLow Confidence = "low"
)

// Proposal is the top-level frozen JSON DTO emitted by lethe inspect.
//
// The Version field carries ProposalVersion and must be checked by consumers
// before processing the payload. Entities are sorted by ID for
// stable golden-fixture output.
//
// NOTE: Scanned-at / wall-clock timestamps are intentionally ABSENT from this
// struct. Including a timestamp in the golden-fixture output would cause
// non-deterministic golden diffs on every run (RESEARCH Pitfall 3). If a scan
// timestamp is required by a future consumer, it must be wrapped in a separate
// non-golden envelope and never included in this struct.
type Proposal struct {
	Version  string   `json:"version"`
	Repo     string   `json:"repo"`
	Entities []Entity `json:"entities"`
}

// Entity represents one identified infrastructure entity — a family of related
// candidate values that share the same real root (e.g. "payment") and will all
// receive the same coherent fake root (e.g. "river").
//
// RealRoot carries the original infrastructure root. It is tagged as json-omitted
// (see the struct field tag below) — it is a SERVER-SIDE ONLY field and MUST NEVER
// be serialized into the client-facing JSON DTO. This is the primary leak guard
// enforcing the core thesis: "the mapping must NEVER touch the machine that
// talks to the LLM." The TestDTO_LeakGuard test asserts this invariant as a
// regression test.
//
// ID is an opaque, deterministic identifier for the entity (derived from the
// real root by the orchestrator in plan 07 via the engine's opaque-ref
// mechanism). It is stable across repeated inspect runs on the same repo with
// the same secret so that a reviewer can refer to an entity by ID.
type Entity struct {
	ID         string      `json:"id"`
	RealRoot   string      `json:"-"`
	FakeRoot   string      `json:"fake_root"`
	Candidates []Candidate `json:"candidates"`
	Confidence Confidence  `json:"confidence"`
	Why        string      `json:"why"`
	Checked    bool        `json:"checked"`
}

// Candidate is one detected infrastructure identifier value and its aggregated
// statistics. Multiple candidates sharing a common identifying token form a
// single Entity.
//
// Value is the raw infrastructure string as found in the source files
// (e.g. "payment-service-prod"). Category uses the engine.Category alias so
// JSON values ("fqdn", "ipv4", "namespace", "hostname", "term") are consistent
// with the engine's constants.
//
// FileSpread is the count of distinct files in which Value was detected. A high
// FileSpread combined with high Frequency is the primary "real identifier vs
// noise" signal.
type Candidate struct {
	Value      string          `json:"value"`
	Category   engine.Category `json:"category"`
	Frequency  int             `json:"frequency"`
	FileSpread int             `json:"file_spread"`
	Suggestion Suggestion      `json:"suggestion"`

	// Checked is the PER-CANDIDATE approval toggle (quick-260612-hyz FIX 3),
	// additive — NO ProposalVersion bump. Tri-state contract:
	//
	//   - nil (field absent — every legacy payload): inherit the ENTITY-level
	//     decision exactly as before this field existed. This is the chosen
	//     Go-idiomatic representation because a plain bool cannot distinguish
	//     absent from false.
	//   - explicit false: the freeze loop skips THIS candidate's rows silently
	//     (not written, not Refused-counted, excluded from the skipped math) —
	//     an explicit false only ever NARROWS what is written (T-Q12-01).
	//   - explicit true: identical to nil under a checked entity (the entity
	//     gate still applies first).
	Checked *bool `json:"checked,omitempty"`
}

// Suggestion is the recommended anonymization for one Candidate.
//
// Fake is the deterministic fake value produced by the Namer using the same
// HMAC-SHA256 seeding contract as the engine generators. Confidence and Why
// carry the same explainability tier and rationale as the parent Entity.
//
// SubMappings carries the per-segment decomposition of a multi-segment org
// identifier (Phase 27 / D-03): one entry per org-classified token that was
// rewritten, pairing the original segment with its fake. It is consumed by
// Freeze (Plan 02) — which emits one Store row per sub-mapping, including the
// bare org-root row so the store-driven sweep substitutes the root everywhere,
// inside compounds too — and by the dry-run preview (Plan 03). The compound's
// full fake stays in Fake; SubMappings exposes the decomposition behind it.
//
// LEAK GUARD: SubMapping.Original carries a RAW org segment and MUST NEVER be
// serialized into the client-facing JSON (json:"-"), exactly like
// Entity.RealRoot. Only the Fake side is client-visible. TestSubMapping_LeakGuard
// asserts this invariant.
type Suggestion struct {
	Fake        string       `json:"fake"`
	Confidence  Confidence   `json:"confidence"`
	Why         string       `json:"why"`
	SubMappings []SubMapping `json:"sub_mappings,omitempty"`
}

// SubMapping is one original→fake segment pair within a multi-segment org
// identifier's decomposition (D-03). Original is the raw org segment (or org
// root) and is SERVER-SIDE ONLY — it carries the json:"-" leak guard so it never
// crosses to the LLM-facing side (the core thesis). Fake is the client-visible
// pseudonym for that segment. Freeze persists both as Store rows; the suggest
// payload exposes only the Fake.
type SubMapping struct {
	Original string `json:"-"`
	Fake     string `json:"fake"`
}
