// Package ancestry derives the anonymized↔real commit-SHA correspondence the
// push path needs to graft a deanonymized commit onto real upstream history
// (F2 / D-02..D-04).
//
// The map is NOT a new datastore. It is the join of the two clone-direction
// fast-export/fast-import marks files git already writes under the per-upstream
// MarksDir (D-03 — no repo duplication, no second copy of the parent objects;
// those already live in shadow.git from the lazy mirror clone):
//
//	export-marks.txt — mark → REAL upstream SHA (at clone time bare.git IS the
//	                   real upstream mirror, so fast-export source SHAs ARE the
//	                   real upstream SHAs).
//	import-marks.txt — mark → ANON SHA (the clone destination, post-transform).
//
// Joining on the shared mark-id yields anonToReal[anonSHA] = realSHA — the
// exact inverse of the join internal/gateway/shadow.go parsePushImportMarks
// already performs for the push direction.
//
// Design references:
//   - CONTEXT 06.1 D-04 — history linkage lives behind a pluggable
//     AncestryResolver interface + a New(ctx, marksDir) factory mirroring the
//     Phase 02.1 mapping.Store / mapping.New shape (factory.go:57,115). The
//     backend (marks-join now; a dedicated bbolt bucket or Postgres table
//     later) is swappable without touching the push path.
//   - CONTEXT 06.1 D-03 — derive the map from the EXISTING clone-direction
//     marks; do not mint a new store and do not duplicate the repo.
//   - CONTEXT 06.1 D-02 — RealParent returns the real upstream parent SHA so
//     the push path can graft onto real history; found=false on an unknown
//     anon SHA so the consumer (06.1-05) can REJECT an UPDATE rather than
//     silently flatten it to a new root (Pitfall 2).
//
// CLAUDE.md "interfaces defined by the consumer": the AncestryResolver
// contract is also (re-)declared in the consumer package (internal/gateway) in
// 06.1-05 and satisfied structurally by this impl without an import cycle —
// exactly as engine.Store (engine.go:34) is declared in engine and satisfied
// by mapping.BoltStore without mapping importing engine. This package exports
// the concrete factory New returning a value that satisfies that structural
// interface; the exported AncestryResolver here names the factory return type,
// mirroring how mapping.New returns mapping.Store.
//
// Binding rule: internal/ancestry MUST NOT import internal/gateway or
// internal/pipeline (no cycle).
package ancestry

import (
	"context"
	"fmt"
	"log"
)

// AncestryResolver maps an anonymized commit SHA (as it exists in the read-side
// bare.git) to the real upstream commit SHA it was derived from, so the push
// path can graft a new deanonymized commit onto real history (RESEARCH §"The
// AncestryResolver interface (D-04)").
type AncestryResolver interface {
	// RealParent returns the real upstream commit SHA for an anonymized commit
	// SHA. found=false means the anon SHA is unknown to the resolver (e.g. a
	// force-push of a branch the gateway never cloned, or the marks were wiped
	// by cache invalidation) — the caller decides whether to reject (D-02
	// safety) or treat as a new root.
	RealParent(anonSHA string) (realSHA string, found bool, err error)

	// Record persists an anon↔real commit-SHA pair. It is a no-op for the
	// marks-derived backend: the clone-direction marks files ARE the record, so
	// there is nothing to persist beyond what git already wrote.
	Record(anonSHA, realSHA string) error

	// Close releases any held resources. The marks-join backend holds none, so
	// Close is a no-op that returns nil. Mirrors mapping.Store.Close.
	Close() error
}

// New is the AncestryResolver factory, mirroring mapping.New(ctx, cacheDir)
// (factory.go:115): a fail-fast gate, a startup log line identifying the live
// backend, and a returned value that satisfies AncestryResolver.
//
// Today it always returns the marks-join resolver. The backend is selectable
// later (a dedicated bbolt bucket or Postgres table) without touching the push
// path — that is the whole point of the D-04 abstraction.
//
// Gate: an empty marksDir is a programming error (the caller always has a
// per-upstream MarksDir at push time), so New fails fast with an
// "ancestry:"-prefixed error rather than returning a resolver that would read
// the process working directory.
//
// The resolver is lazy: New does NOT read or require the marks files to exist
// yet. The join happens per-call inside RealParent, so a marksDir that has no
// marks files yet (or had them wiped by cache invalidation) is not an error at
// construction time — RealParent simply yields found=false.
//
// ctx is accepted to mirror mapping.New's signature and to leave room for a
// future ctx-aware backend (e.g. a DB-backed resolver); the marks-join backend
// performs only fast local file reads and does not consult it.
//
// All errors carry the "ancestry:" prefix per the CLAUDE.md convention.
func New(ctx context.Context, marksDir string) (AncestryResolver, error) {
	_ = ctx // reserved for a future ctx-aware backend; marks-join reads locally
	if marksDir == "" {
		return nil, fmt.Errorf("ancestry: marksDir is empty")
	}
	log.Printf("ancestry: backend=marks-join dir=%s", marksDir)
	return &marksResolver{marksDir: marksDir}, nil
}
