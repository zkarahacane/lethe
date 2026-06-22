// mapping_suggest.go — the intelligent mapping-suggestion management surface
// (the `internal/inspect` advisory pipeline wired into the per-tenant REST API).
//
// Two admin-gated, tenant-scoped handlers bridge the inspect engine into the
// management plane so the admin console can request a mapping proposal and freeze
// approved suggestions into the live per-tenant bijection:
//
//   - handleSuggestMapping POST /repos/{id}/mapping/suggest
//     Materializes an EPHEMERAL HEAD work tree from the repo's cached bare mirror,
//     runs inspect.Inspect over it with the tenant's REAL engine (HMAC-seeded from
//     the server secret, so the proposed fakes match what the gateway mints), and
//     returns the inspect.Proposal verbatim. proposal.Repo is overwritten with the
//     repo's LOGICAL path so the server filesystem path never leaks to the client.
//
//   - handleFreezeMapping POST /repos/{id}/mapping/freeze
//     Decodes the (admin-edited) proposal and calls inspect.Freeze into the
//     tenant's REAL store, so frozen fakes are the ones the runtime gateway
//     produces and conflicts are detected against the live table.
//
// SECURITY — the anonymization thesis at the type level:
//   - inspect.Entity.RealRoot is json:"-", so the proposal wire body structurally
//     omits every real infrastructure ROOT (the primary leak guard; a regression
//     test asserts it). The proposal DOES carry candidates[].value (the real infra
//     values) — that is the intended admin-review payload: these endpoints are
//     admin-only and audited, mirroring the reveal endpoint.
//   - Raw values NEVER appear in error messages or logs: the inspect layer already
//     uses opaque refs for its conflict/version errors, and the materialization
//     path here surfaces only sanitized, value-free messages.
//   - The server filesystem path of the ephemeral work tree is never serialized:
//     proposal.Repo is replaced with the registry path before the response.
package api

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/zkarahacane/lethe/internal/audit"
	"github.com/zkarahacane/lethe/internal/engine"
	"github.com/zkarahacane/lethe/internal/inspect"
)

// ErrRepoNotMirrored is the sentinel a SuggestService returns from
// MaterializeWorkTree when the repo's upstream has never been mirrored AND cannot
// be fetched on demand. The suggest handler maps it to a 409 with a sanitized
// hint rather than a 500 — the repo must be cloned through the gateway (or be
// reachable for an on-demand fetch) before a server-side scan is possible.
var ErrRepoNotMirrored = errors.New("api: repo not yet mirrored")

// SuggestService is the consumer-defined seam between the API and the gateway's
// repo-materialization + per-tenant engine plumbing (the same cache the gateway
// uses on clone, and the same engine.Registry that mints deterministic fakes).
// It is the OPTIONAL suggest plane: a concrete adapter is assembled in the
// gateway's main.go over the bare-mirror cache + engine.Registry; defining the
// interface HERE keeps internal/api buildable standalone (the api package never
// imports the cache / pipeline wiring, only this consumer interface plus the
// engine/inspect value types it already consumes).
//
// Audit-style OPTIONALITY: SuggestService is nil-tolerant on Deps. A nil service
// means the two suggest endpoints fail CLEANLY with 503 (never a panic), so a
// build that does not wire the suggest plane (e.g. the single-tenant gateway)
// still serves the rest of the API.
type SuggestService interface {
	// MaterializeWorkTree resolves the (tenantID, repoID, upstream) repo to its
	// cached bare mirror — ensuring the mirror exists / is fetched via the SAME
	// clone-mirror path the gateway uses on clone — and then checks out an
	// EPHEMERAL HEAD work tree from it. It returns the work-tree path, a cleanup
	// closure the caller MUST defer (full removal of the temp tree), and an error.
	//
	// When the repo has never been mirrored and cannot be fetched, it returns
	// ErrRepoNotMirrored (wrapped) so the handler can answer 409 rather than 500.
	// authType / credential carry the upstream auth (decrypted by the adapter,
	// which owns the credential key); an empty authType is the public path.
	MaterializeWorkTree(ctx context.Context, tenantID, repoID, upstream, authType string, credential []byte) (workTree string, cleanup func(), err error)

	// EngineForRepo returns the tenant's REAL anonymization engine AND its REAL
	// per-tenant store for (tenantID, repoID) — the exact pair the runtime gateway
	// uses. inspect.Inspect consumes the engine's Namer (HMAC-seeded from the
	// server secret) to mint deterministic fakes; inspect.Freeze writes to the
	// store. Using the real pair is what makes frozen fakes match the gateway's
	// output and conflicts detectable against the live bijection (NOT the throwaway
	// preview engine, which only powers the stateless snippet dry-run).
	EngineForRepo(ctx context.Context, tenantID, repoID string) (eng *engine.Engine, store engine.Store, err error)
}

// MappingInvalidator is the OPTIONAL, nil-tolerant cache-invalidation seam the
// freeze handler uses to make a newly-frozen mapping table LIVE for the next
// clone (Phase 26 Plan 02, Task 2). After a successful inspect.Freeze writes
// original→fake rows into the per-tenant store, the freeze handler calls
// InvalidateRepo so the repo's per-(tenant,repo) cache subtree is cleared and
// the next GetForRepo is a guaranteed slow-path rebuild from the new table —
// closing FRONT 1 end-to-end via the management REST API (API-01).
//
// Audit-style OPTIONALITY: it is nil-tolerant on Deps. A nil invalidator means
// the freeze still SUCCEEDS (200) with NO eager cache wipe — Task 1's
// store-content-tag fingerprint rotation alone still forces a rebuild on the
// next SLOW-path Get, so correctness degrades gracefully (only the TTL-window
// fast-path optimization is skipped). The concrete implementation is assembled
// in the gateway's main.go over the *cache.Cache; defining the interface HERE
// keeps internal/api free of the cache wiring.
type MappingInvalidator interface {
	// InvalidateRepo clears the per-(tenant,repo) cache so the next clone of that
	// repo rebuilds the anonymized mirror. It is called ONLY from the admin-gated,
	// active-tenant, tenant-scoped freeze handler, AFTER a successful store write,
	// so it is always tenant+repo scoped (never cross-tenant). An error is logged
	// and swallowed by the caller (the freeze write is authoritative), so the 200
	// freeze response is never failed by a cleanup error.
	InvalidateRepo(ctx context.Context, tenantID, repoID string) error
}

// requireSuggestService is the nil-guard for the OPTIONAL suggest seam, mirroring
// requireMappingService. When Deps.Suggest is nil the suggest plane is not wired
// into this build, so the endpoint fails CLEANLY with 503 (never a panic). It is
// called AFTER the auth + admin gates so an unauthenticated/non-admin caller
// still gets 401/403.
func (s *server) requireSuggestService(w http.ResponseWriter) bool {
	if s.deps.Suggest == nil {
		writeError(w, s.deps.Logger, http.StatusServiceUnavailable, "mapping suggestion service is not configured")
		return false
	}
	return true
}

// ---------------------------------------------------------------------------
// Suggest (server-side inspect over the repo's HEAD) — admin-only, audited
// ---------------------------------------------------------------------------

// suggestRequest is the OPTIONAL body of POST /repos/{id}/mapping/suggest. The
// only knob is include_low (inspect.Options.IncludeLow): default false hides
// low-confidence entities until the operator opts in. The body is omittable
// entirely (an empty body is treated as the default), so a client can POST with
// no payload at all.
type suggestRequest struct {
	IncludeLow bool `json:"include_low"`
}

// handleSuggestMapping runs the inspect advisory pipeline against the repo's HEAD
// SERVER-SIDE and returns the resulting inspect.Proposal (D-08-style admin gate).
//
// Guard order: principal → requireAdmin → requireSuggestService → loadRepoScoped
// (404 cross-tenant) — a member never reaches the materialization or the engine.
//
// Materialization: the repo {id} is resolved to its cached bare mirror (the SAME
// cache the gateway clones from) and an EPHEMERAL HEAD work tree is checked out;
// inspect.Inspect requires a real git work tree (it runs `git ls-files`). The
// work tree is fully removed on return via the deferred cleanup. If the repo has
// never been mirrored and cannot be fetched, the handler answers 409 with a
// sanitized hint (never a 500).
//
// Engine: inspect runs with the tenant's REAL engine so the proposed fakes are
// the ones a real clone would mint (deterministic, HMAC-seeded from the server
// secret) and conflicts are computed against the live per-tenant bijection.
//
// Leak guard: proposal.Repo is OVERWRITTEN with the repo's LOGICAL path (the
// registry path like "team/app") before serialization — the temp filesystem path
// never reaches the client. inspect.Entity.RealRoot is json:"-", so no real root
// is ever serialized.
func (s *server) handleSuggestMapping(w http.ResponseWriter, r *http.Request) {
	p, ok := s.principal(w, r)
	if !ok {
		return
	}
	if !s.requireAdmin(w, p) {
		return
	}
	if !s.requireSuggestService(w) {
		return
	}
	repo, ok := s.loadRepoScoped(w, r, p, r.PathValue("id"))
	if !ok {
		return
	}

	// The body is optional: tolerate an empty body as the default options. Only
	// decode strictly when a body is actually present so a no-payload POST works.
	var req suggestRequest
	if r.ContentLength != 0 {
		if !s.decodeJSON(w, r, &req) {
			return
		}
	}

	ctx := r.Context()

	// Resolve the tenant's REAL engine + store. Both must be the runtime pair so
	// the minted fakes agree with the gateway and conflicts hit the live table.
	eng, _, err := s.deps.Suggest.EngineForRepo(ctx, p.Tenant.ID, repo.ID)
	if err != nil {
		// EngineForRepo failures are server-side (store/secret derivation); surface
		// a generic 500 — the error is logged by fail and never echoes a raw value.
		s.fail(w, err)
		return
	}

	// Materialize an ephemeral HEAD work tree from the cached bare mirror. The
	// cleanup MUST run on every path; defer it immediately after a non-error return.
	workTree, cleanup, err := s.deps.Suggest.MaterializeWorkTree(
		ctx, p.Tenant.ID, repo.ID, repo.Upstream, repo.UpstreamAuthType, repo.UpstreamCredential)
	if err != nil {
		if errors.Is(err, ErrRepoNotMirrored) {
			// 409: the repo must flow through the gateway (or be fetchable) first.
			// The message carries no raw upstream/value — only operator guidance.
			writeError(w, s.deps.Logger, http.StatusConflict,
				"repo not yet mirrored — clone it through the gateway first")
			return
		}
		s.fail(w, err)
		return
	}
	defer cleanup()

	// Load the repo's letheignore (analysis-purpose) skip list and feed it into the
	// inspect run as IgnoreGlobs, so files matching a configured glob (vendored deps,
	// lockfiles, Dockerfiles, generated code) are skipped during extraction and
	// contribute no candidates. The Ignore seam is OPTIONAL: when it is not wired
	// (nil) or the lookup fails, suggest still runs with NO globs (full scan) — the
	// skip list is a noise-reduction convenience, never a correctness dependency.
	ignoreGlobs := s.loadIgnoreGlobs(ctx, p.Tenant.ID, repo.ID)

	proposal, err := inspect.Inspect(ctx, workTree, eng, inspect.Options{
		IncludeLow:  req.IncludeLow,
		IgnoreGlobs: ignoreGlobs,
	})
	if err != nil {
		// inspect wraps every error with opaque refs / neutral context (no raw infra
		// value), so it is safe to surface as a generic 500 (logged by fail).
		s.fail(w, err)
		return
	}

	// LEAK GUARD: replace the work-tree filesystem path with the repo's LOGICAL
	// registry path. inspect.Inspect sets proposal.Repo = repoPath (the temp dir);
	// the client must only ever see "team/app", never a server fs path.
	proposal.Repo = repo.Path

	s.recordAudit(ctx, p, "mapping.suggest", repo.ID, audit.ResultOK)
	writeJSON(w, s.deps.Logger, http.StatusOK, proposal)
}

// ---------------------------------------------------------------------------
// Freeze (apply an approved proposal to the live per-tenant store) — admin-only
// ---------------------------------------------------------------------------

// freezeResponse is the body of a successful POST /repos/{id}/mapping/freeze. It
// reports how many candidate mappings were written (frozen) vs. already-present /
// unchecked (skipped), plus the proposal version that was applied. inspect.Freeze
// itself returns only an error, so the handler counts frozen/skipped by diffing
// the store before/after — see handleFreezeMapping.
type freezeResponse struct {
	Frozen  int `json:"frozen"`
	Skipped int `json:"skipped"`
	// Refused is the number of approved candidate rows the freeze-side
	// ecosystem/import-derived guard SKIPPED (Phase-28 / SUGG-04, D-04 surfacing).
	// It is additive: an ecosystem/framework term or language keyword that slipped
	// into the approved set (a hand-edited or mis-approved proposal) is refused by
	// inspect.FreezeWithStats (continue, never written) while every legit org token
	// in the same batch is still frozen. Always present (0 when nothing is refused),
	// so the SPA can render "· {refused} refused" alongside "{skipped} skipped".
	Refused int    `json:"refused"`
	Version string `json:"version"`
}

// handleFreezeMapping applies an admin-approved inspect.Proposal to the tenant's
// REAL store (the live per-tenant bijection).
//
// Guard order: principal → requireAdmin → requireActiveTenant (suspended-org
// write → 403) → requireSuggestService → loadRepoScoped (404 cross-tenant) — a
// member never reaches the store write.
//
// The request body is the SAME proposal JSON the suggest endpoint returned, with
// the admin's per-entity `checked` toggles. It is decoded into an inspect.Proposal
// and passed to inspect.Freeze, which reads only ent.Checked + ent.Candidates[].
// {Value, Suggestion.Fake, Category} — all present in the round-tripped DTO
// (RealRoot is json:"-" and not needed by Freeze).
//
// Errors:
//   - version mismatch (p.Version != inspect.ProposalVersion) → 400 (the inspect
//     layer returns "unsupported proposal version" before any Put).
//   - conflict (a value already mapped to a DIFFERENT fake, or a reverse
//     collision) → 409 with inspect's sanitized, opaque-ref message (no raw value).
//   - any other store error → 500.
func (s *server) handleFreezeMapping(w http.ResponseWriter, r *http.Request) {
	p, ok := s.principal(w, r)
	if !ok {
		return
	}
	if !s.requireAdmin(w, p) {
		return
	}
	if !s.requireActiveTenant(w, p) {
		return
	}
	if !s.requireSuggestService(w) {
		return
	}
	repo, ok := s.loadRepoScoped(w, r, p, r.PathValue("id"))
	if !ok {
		return
	}

	var proposal inspect.Proposal
	if !s.decodeJSON(w, r, &proposal) {
		return
	}

	ctx := r.Context()

	// The tenant's REAL engine + store — inspect.Freeze writes the approved fakes
	// to the store so they match the gateway's runtime output and conflicts hit
	// the live table; the engine mints the empty manual-entry fakes below.
	eng, store, err := s.deps.Suggest.EngineForRepo(ctx, p.Tenant.ID, repo.ID)
	if err != nil {
		s.fail(w, err)
		return
	}

	// Manual-entry minting (quick-260612-jxb): a checked candidate whose
	// Suggestion.Fake is empty gets a server-minted deterministic fake via the
	// NON-PERSISTING engine.Propose — the same HMAC-seeded derivation the
	// tenant's runtime engine uses, minus the store write.
	//
	// CONTRACT: this loop fills the proposal IN MEMORY only. The store write
	// stays EXCLUSIVELY inside inspect.FreezeWithStats/freezeRow, so the
	// ecosystem guard, the UTF-8 guard, the bijection/collision checks, and the
	// freeze-side empty-fake backstop are never bypassed by the mint — a refused
	// row's proposed fake is simply discarded. Everything downstream (storeLen
	// accounting, countCheckedCandidates, the audit event, the cache
	// invalidation, the freeze signals, the response shape) is UNTOUCHED.
	//
	// Iterate by INDEX — range yields copies; the assignment must mutate the
	// proposal's actual candidates.
	for i := range proposal.Entities {
		ent := &proposal.Entities[i]
		// Mirror FreezeWithStats' gate: the handler always freezes with
		// IncludeLow:false, so an unchecked entity never reaches the store —
		// don't mint for it either.
		if !ent.Checked {
			continue
		}
		for j := range ent.Candidates {
			c := &ent.Candidates[j]
			// An explicitly-unchecked candidate is skipped by the freeze loop —
			// skip the mint too (nil inherits the entity-level decision).
			if c.Checked != nil && !*c.Checked {
				continue
			}
			if c.Suggestion.Fake != "" || strings.TrimSpace(c.Value) == "" {
				continue
			}
			fake, perr := eng.Propose(c.Value, c.Category)
			if perr != nil {
				if errors.Is(perr, engine.ErrUnknownCategory) {
					// A client-chosen unknown category → 400 (T-JXB-06). The
					// wrapped sentinel message is sanitized (no raw-category
					// echo), mirroring the isInspectVersionError branch below.
					writeError(w, s.deps.Logger, http.StatusBadRequest, perr.Error())
					return
				}
				// Store I/O during the Get/GetReverse probes — internal 500.
				s.fail(w, perr)
				return
			}
			c.Suggestion.Fake = fake
		}
	}

	// Count frozen vs. skipped by diffing the store size around Freeze. inspect.
	// Freeze returns only an error; the bijection is append-only (no deletes), so
	// the post-minus-pre delta is exactly the number of newly-written candidates.
	// A List error is non-fatal for the count — it degrades to 0 rather than
	// failing the whole freeze (the write is the authoritative outcome). The total
	// candidate count across CHECKED entities bounds "skipped".
	before := storeLen(store)
	checkedCandidates := countCheckedCandidates(&proposal)

	// FreezeWithStats applies the approved proposal AND returns the freeze-side
	// refused count (Phase-28 / SUGG-04 surfacing, D-04). Freeze semantics are
	// owned by Plan 01 — the handler only SURFACES the count it already computes; it
	// does not change the guard or bump ProposalVersion.
	stats, err := inspect.FreezeWithStats(store, &proposal, inspect.FreezeOptions{IncludeLow: false})
	if err != nil {
		// Map inspect's sanitized errors to status codes. The messages already use
		// opaque refs (no raw value), so they are safe to pass through verbatim.
		if isInspectVersionError(err) {
			writeError(w, s.deps.Logger, http.StatusBadRequest, err.Error())
			return
		}
		if isInspectConflictError(err) {
			writeError(w, s.deps.Logger, http.StatusConflict, err.Error())
			return
		}
		// Anything else is an internal store/IO failure — generic 500 (logged).
		s.fail(w, err)
		return
	}

	after := storeLen(store)
	frozen := after - before
	if frozen < 0 {
		frozen = 0
	}
	// "skipped" = checked candidates that were neither newly-frozen NOR refused
	// (already-present idempotent no-ops). Refused rows are accounted separately so
	// the two counts do not double-count (a refused ecosystem term is NOT a skipped
	// idempotent no-op).
	skipped := checkedCandidates - frozen - stats.Refused
	if skipped < 0 {
		skipped = 0
	}

	s.recordAudit(ctx, p, "mapping.suggest.approved", repo.ID, audit.ResultOK)

	// Make the newly-frozen table LIVE for the next clone (Phase 26 Plan 02, Task
	// 2; FRONT 1 / API-01). The store write above is authoritative — Task 1's
	// store-content-tag fingerprint rotation ALREADY forces a rebuild on the next
	// slow-path Get — so this eager invalidation is a TTL-window optimization
	// (clear the per-(tenant,repo) cache so the next Get is guaranteed slow-path).
	// It runs AFTER the full admin → active-tenant → suggest-service → tenant-scope
	// guard chain, so only an authorized admin freeze reaches it and it is strictly
	// scoped to THIS (tenant, repo) — never cross-tenant (T-26.2-02/-03). The seam
	// is OPTIONAL (nil-guarded): a nil invalidator means the freeze still returns
	// 200 (the fingerprint rotation covers correctness). An invalidation error is
	// logged and SWALLOWED (fail-open, T-26.2-05) — a cleanup failure must never
	// fail the 200 freeze response.
	if s.deps.MappingInvalidator != nil {
		if ierr := s.deps.MappingInvalidator.InvalidateRepo(ctx, p.Tenant.ID, repo.ID); ierr != nil {
			s.deps.Logger.Printf("api: freeze: cache invalidate (non-fatal): %v", ierr)
		}
	}

	// Maturity signals (Phase 29 / D-01, signals 1+2): RecordFreeze stamps
	// last_freeze_at on every successful freeze; MarkRoundtripVerified stamps
	// roundtrip_verified_at only after the freeze-time Anonymize→Deanonymize
	// byte-identity proof over the just-frozen table.
	// This REST freeze handler is the sole store writer in multi-tenant mode
	// (CONTEXT D-01) — CLI freeze is the standalone build and carries no push
	// gate — so the post-freeze chokepoint here catches EVERY table change the
	// push gate must distrust. The seam is OPTIONAL (nil ⇒ no signals) and the
	// signals are fail-open (logged, never fail the freeze): a missing signal
	// can only keep the repo LOW, the safe direction. The freeze RESPONSE shape
	// is UNCHANGED (Phase-28 D-04/D-06 locks).
	if s.deps.PushVerification != nil {
		s.recordFreezeSignals(ctx, p.Tenant.ID, repo.ID, store)
	}

	writeJSON(w, s.deps.Logger, http.StatusOK, freezeResponse{
		Frozen:  frozen,
		Skipped: skipped,
		Refused: stats.Refused,
		Version: inspect.ProposalVersion,
	})
}

// ---------------------------------------------------------------------------
// Helpers
// ---------------------------------------------------------------------------

// storeLen returns the number of entries currently in store, or 0 if List errors.
// Used to compute the frozen-count delta around inspect.Freeze (the bijection is
// append-only, so a positive delta equals the number of newly-written mappings).
func storeLen(store engine.Store) int {
	entries, err := store.List()
	if err != nil {
		return 0
	}
	return len(entries)
}

// countCheckedCandidates returns the total number of candidates across CHECKED
// entities — the upper bound on what Freeze (with IncludeLow=false) will attempt
// to write. It mirrors Freeze's checked/IncludeLow gate — INCLUDING the
// per-candidate Checked gate (quick-260612-hyz FIX 3: an explicitly-unchecked
// candidate is skipped silently by the freeze loop, so it must not inflate
// "skipped") — so "skipped" = checked candidates minus newly-frozen ones
// (already-present, idempotent no-ops) minus refused ones.
func countCheckedCandidates(p *inspect.Proposal) int {
	n := 0
	for _, ent := range p.Entities {
		if !ent.Checked {
			continue
		}
		for _, c := range ent.Candidates {
			if c.Checked != nil && !*c.Checked {
				continue
			}
			n++
		}
	}
	return n
}

// isInspectVersionError reports whether err is inspect.Freeze's version-mismatch
// error (mapped to 400). inspect wraps it "inspect: freeze: unsupported proposal
// version %q"; matching the stable substring keeps the api package decoupled from
// a typed inspect error (none is exported) while staying robust to the %w wrap.
func isInspectVersionError(err error) bool {
	return strings.Contains(err.Error(), "unsupported proposal version")
}

// isInspectConflictError reports whether err is one of inspect.Freeze's
// bijection-conflict errors (mapped to 409): a value already mapped differently,
// a reverse vocabulary collision, or a store-level bijection rejection. All of
// these carry only opaque refs (no raw value), so the message passes through.
func isInspectConflictError(err error) bool {
	msg := err.Error()
	return strings.Contains(msg, "conflict") ||
		strings.Contains(msg, "collision") ||
		strings.Contains(msg, "bijection")
}
