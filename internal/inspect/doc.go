// Package inspect is an ADVISORY, SETUP-TIME-ONLY capability.
//
// # Discipline
//
// The inspect package MUST NEVER be imported by internal/gateway, internal/cache,
// or internal/pipeline. It exists exclusively to assist operators in bootstrapping
// their anonymization mapping before the gateway is put into service. Importing
// inspect from any hot-path package would:
//
//  1. Drag non-deterministic, IO-heavy setup logic onto the clone/push hot path.
//  2. Break the phase invariant: after inspect + freeze, the runtime substitution
//     path is 100% deterministic and uses only engine.Store. Advisory logic must
//     never run at runtime.
//
// An architecture import-guard test in plan 07 enforces this boundary statically.
//
// Error prefix for this package: "inspect:".
//
// # Data-Minimization Split
//
// The pipeline has four stages with very different data-minimization properties.
// The table below describes what each stage sees and whether it can be safely
// externalized to an off-box backend (e.g. a cloud LLM).
//
//	Stage     | Needs the real value? | Externalizable?                      | Tier-0 impl         | Future
//	----------|----------------------|---------------------------------------|---------------------|---------------------------
//	Extract   | yes (reads files)     | NO — never leaves box                 | engine.Detect       | always local
//	Classify  | yes (token + context) | NO — exposes real tokens              | convention vocab    | local LLM/NER only
//	Cluster   | yes (sees real vals)  | risky                                 | union-find          | local embeddings
//	Name      | NO — shape+theme only | YES — safe to externalize             | HMAC + gofakeit     | OpenAI-compatible (Ollama/vLLM/cloud)
//
// The core thesis ("the mapping must NEVER touch the machine that talks to the
// LLM") is preserved even when future cloud tiers are introduced, because naming
// is the only externalizable stage and it NEVER sees the real value — it only
// receives a request like "give me a celestial-themed single word of FQDN-label
// shape." Classification, which does see real values, stays local.
//
// This table is the SC-6 architecture-note deliverable.
package inspect
