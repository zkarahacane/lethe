// pushverify_forward.go owns the gateway side of the Phase 29 maturity-gated
// push verification: the capture-at-hold helpers handlePush's LOW branch calls
// (both-side diff, fake/real pairing, ref pinning, pending_push persistence)
// and — plan 29-02 Task 3 — the out-of-band ForwardHeldPush/RejectHeldPush
// replay primitives the api seam consumes.
//
// Two verified facts force the capture-at-hold shape (29-RESEARCH Pattern 4):
//
//  1. Git discards the quarantined push objects entirely when the pre-receive
//     hook rejects — the ANONYMIZED pushed objects never land in bare.git on a
//     hold and are unrecoverable afterwards. The fake-side diff is computable
//     ONLY inside the hook invocation, with the quarantine env still valid.
//  2. The push-direction marks are cleared at the start of the NEXT push, and
//     shadow.git itself is persistent but NOT durable (three verified wipe
//     vectors: freeze invalidation, fingerprint rebuild, startup reapers). The
//     materialized pending_push row is therefore the artifact of record;
//     shadow.git is a best-effort replay cache guarded by a staleness probe.
//
// Log discipline: shortHash(upstream) everywhere, sanitizeOIDs on any string
// that may embed an object id, and NO real (deanonymized) value in any log or
// client-facing line — real values exist ONLY inside the DB diff payload
// (admin-gated, D-10).
package gateway

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/zkarahacane/lethe/internal/audit"
	"github.com/zkarahacane/lethe/internal/pipeline"
	"github.com/zkarahacane/lethe/internal/pushverify"
)

const (
	// heldPushLine is the fixed Lethe-authored verdict line for a held push.
	// It deliberately does NOT say "upstream rejected" — the upstream never saw
	// the push; Lethe held it (29-RESEARCH Pattern 6, MAP-05).
	heldPushLine = "remote: lethe: push held for review — approve in the console"

	// heldQueueFullLine is the fixed verdict line when the per-repo pending
	// hold cap is reached (DoS bound — no new capture is staged).
	heldQueueFullLine = "remote: lethe: too many held pushes — review pending pushes in the console"

	// maxPendingHolds caps the pending_push rows per (tenant, repo). Past the
	// cap a LOW push is still rejected, but nothing new is captured (DoS bound,
	// 29-RESEARCH threat table).
	maxPendingHolds = 20

	// maxHeldDiffFiles / maxHeldDiffLines bound the materialized diff payload
	// (Phase-28 honest-cap precedent, D-09): the payload records CapHit plus
	// the TRUE totals so the review UI never silently under-reports.
	maxHeldDiffFiles = 200
	maxHeldDiffLines = 5000
)

// tenantMappingCount reads the per-tenant mapping-table size through the
// engine registry wired by WithTenantData — the mappingCount input of
// pushverify.Derive. Any failure (no registry, store build error, List error)
// is returned for the caller to FAIL CLOSED on: the gate is a security
// control (D-10), so an unreadable signal must hold the line, not open it.
func (h *ReadHandler) tenantMappingCount(tenantID string) (int, error) {
	if h.tenantRegistry == nil {
		return 0, fmt.Errorf("gateway: push verification: no tenant registry wired")
	}
	store, err := h.tenantRegistry.StoreFor(tenantID)
	if err != nil {
		return 0, fmt.Errorf("gateway: push verification: tenant store: %w", err)
	}
	if store == nil {
		return 0, fmt.Errorf("gateway: push verification: nil tenant store")
	}
	entries, err := store.List()
	if err != nil {
		return 0, fmt.Errorf("gateway: push verification: mapping count: %w", err)
	}
	return len(entries), nil
}

// captureHeldPush is handlePush's LOW branch (PUSH-01, D-03/D-04/D-05): it
// runs entirely INSIDE the hook invocation — after RunReverse + computeRefspecs,
// before any upstream contact — captures the full review/replay set, persists
// the pending_push row, and returns the held verdict so git natively rejects
// the push and the upstream stays untouched (Mechanism A, no rollback code).
//
// Every failure on the capture path maps to the unknown verdict (fail closed —
// never hold without a persisted record, never forward unreviewed). The
// single-audit-line invariant holds: each return path below writes exactly one
// WriteAuditLine.
func (h *ReadHandler) captureHeldPush(ctx context.Context, env pushEnvelope, clientIdentity string, start time.Time, ps pushScope, shadowDir string, refspecs []string, realParent string, exportEnv []string) pushResponse {
	auditUnknown := func() pushResponse {
		WriteAuditLine(h.logger, AuditFields{
			ReqID:    env.ReqID,
			Client:   clientIdentity,
			Upstream: ps.upstream,
			Refs:     formatRefsForAudit(env.Refs),
			Verdict:  "rejected:unknown",
			Duration: time.Since(start),
		})
		return pushResponse{Category: "unknown", Line: "remote: lethe: upstream rejected: unknown"}
	}

	// heldReturn is the shared terminal for both held variants: one audit line
	// (auditVerdict renders the held category as "rejected:held" — a VALUE in
	// the locked format, not a format change) + one git.push.held store event
	// with the maturity (and queue state) in Detail JSONB. Actor = the PUSHER
	// (D-06); approve/reject human-actor events are recorded api-side.
	heldReturn := func(verdict PushVerdict, detail []byte) pushResponse {
		WriteAuditLine(h.logger, AuditFields{
			ReqID:    env.ReqID,
			Client:   clientIdentity,
			Upstream: ps.upstream,
			Refs:     formatRefsForAudit(env.Refs),
			Verdict:  auditVerdict(verdict),
			Duration: time.Since(start),
		})
		h.recordGitEventDetail(ctx, ps.tenantID, clientIdentity, "git.push.held",
			shortHash(ps.upstream), audit.ResultDenied, detail)
		return pushResponse{Category: verdict.Category, Line: verdict.Line}
	}

	// 1. Cap guard (DoS bound): past maxPendingHolds the push is still held
	// (rejected), but nothing new is captured or persisted.
	pending, err := h.pushVerify.CountPending(ctx, ps.tenantID, ps.repoID)
	if err != nil {
		h.logger.Printf("gateway: push %s: held count: %v", shortHash(ps.upstream), err)
		return auditUnknown()
	}
	if pending >= maxPendingHolds {
		return heldReturn(
			PushVerdict{Category: "held", Line: heldQueueFullLine},
			[]byte(`{"maturity":"LOW","queue_full":true}`),
		)
	}

	// 2. The hold's identity.
	pushID := uuid.NewString()

	// 3. Resolve the shadow-side commit OID per refspec (the src half, before
	// ':', any '+' force prefix stripped). A DELETE refspec (":refs/...") has
	// no src and contributes no shadow OID — nothing to stage or diff.
	// shadowNews is ForwardHeldPush's staleness probe (Pitfall 1).
	type captureRef struct {
		shadowNew string // resolved shadow-side commit OID
		tupleIdx  int    // index into env.Refs (the fake-side tuple)
	}
	var captures []captureRef
	for i, spec := range refspecs {
		src := refspecSrc(spec)
		if src == "" {
			continue // DELETE — pure ref removal, nothing staged
		}
		out, rerr := runGitWithEnv(ctx, shadowDir, nil, "rev-parse", src+"^{commit}")
		if rerr != nil {
			h.logger.Printf("gateway: push %s: held resolve shadow oid: %v", shortHash(ps.upstream), rerr)
			return auditUnknown()
		}
		if i >= len(env.Refs) {
			h.logger.Printf("gateway: push %s: held refspec/tuple mismatch", shortHash(ps.upstream))
			return auditUnknown()
		}
		captures = append(captures, captureRef{shadowNew: strings.TrimSpace(string(out)), tupleIdx: i})
	}

	// 4 + 5. Capture BOTH diff sides per staged ref (29-RESEARCH Pattern 5):
	//   - REAL side: git diff <realParent|empty-tree> <shadowNew> in shadow.git
	//     (the deanonymized pushed delta vs the real upstream parent, D-05).
	//   - FAKE side: git diff <ref.Old|empty-tree> <ref.New> in bare.git under
	//     the quarantine env — resolvable ONLY now (hook lifetime).
	// Deanonymization is a pure content substitution that preserves line
	// structure (tested engine invariant, A4), so the two diffs pair
	// positionally; pairHeldDiffs degrades honestly when they do not.
	//
	// WR-03: each side STREAMS through captureDiffSide with the REMAINING
	// capture budgets, so capture-time memory is bounded by the caps, not the
	// push size. Both sides truncate at the same structural position when the
	// diffs align (structure-preserving substitution), so the kept portion
	// still pairs cleanly; capTruncated then forces CapHit with TRUE totals.
	var fakeFiles, realFiles []parsedDiffFile
	var capTruncated bool
	type diffSpan struct{ base, tip string }
	var realSpans []diffSpan // real-side (base, tip) pairs for the true-totals pass
	countLines := func(files []parsedDiffFile) int {
		n := 0
		for _, f := range files {
			n += len(f.lines)
		}
		return n
	}
	shadowEmptyTree := "" // lazily computed once per capture batch
	for _, c := range captures {
		ref := env.Refs[c.tupleIdx]

		// WR-01: resolve the real-diff base PER capture. A CREATE tuple
		// (Old == zero) always diffs against the empty tree — even in a MIXED
		// CREATE+UPDATE push where realParent is non-empty (it belongs to the
		// UPDATE's boundary, not to this CREATE). Diffing a CREATE against the
		// UPDATE's real parent showed the reviewer a delta computed against an
		// unrelated base and forced PairingDegraded on the whole payload.
		realBase := realParent
		if ref.Old == zeroOIDPush || realBase == "" {
			if shadowEmptyTree == "" {
				eb, eerr := emptyTreeOID(ctx, shadowDir, nil)
				if eerr != nil {
					h.logger.Printf("gateway: push %s: held empty-tree oid: %v", shortHash(ps.upstream), eerr)
					return auditUnknown()
				}
				shadowEmptyTree = eb
			}
			realBase = shadowEmptyTree
		}
		rf, rTrunc, derr := captureDiffSide(ctx, shadowDir, nil, realBase, c.shadowNew,
			maxHeldDiffFiles-len(realFiles), maxHeldDiffLines-countLines(realFiles))
		if derr != nil {
			// CR-01: a diff/parse failure means the review payload would be
			// silently incomplete — fail CLOSED, never stage the hold.
			h.logger.Printf("gateway: push %s: held real diff parse: %v", shortHash(ps.upstream), derr)
			return auditUnknown()
		}
		realFiles = append(realFiles, rf...)
		realSpans = append(realSpans, diffSpan{base: realBase, tip: c.shadowNew})

		fakeBase := ref.Old
		if fakeBase == zeroOIDPush {
			eb, eerr := emptyTreeOID(ctx, ps.repoDir, exportEnv)
			if eerr != nil {
				h.logger.Printf("gateway: push %s: held empty-tree oid: %v", shortHash(ps.upstream), eerr)
				return auditUnknown()
			}
			fakeBase = eb
		}
		ff, fTrunc, ferr := captureDiffSide(ctx, ps.repoDir, exportEnv, fakeBase, ref.New,
			maxHeldDiffFiles-len(fakeFiles), maxHeldDiffLines-countLines(fakeFiles))
		if ferr != nil {
			// CR-01: same fail-closed posture as the real side.
			h.logger.Printf("gateway: push %s: held fake diff parse: %v", shortHash(ps.upstream), ferr)
			return auditUnknown()
		}
		fakeFiles = append(fakeFiles, ff...)
		capTruncated = capTruncated || rTrunc || fTrunc
	}

	// 6. Pair fake/real per file+line position into the bounded payload.
	payload := pairHeldDiffs(fakeFiles, realFiles)

	// 6a (WR-03/D-09): when the bounded streaming parse truncated, the parsed
	// slices no longer carry the true totals — recompute them with a
	// --shortstat pass over the real side (one bounded output line per span)
	// and flag the cap so the UI shows the honest-cap banner.
	if capTruncated {
		payload.CapHit = true
		totalFiles, totalLines := 0, 0
		for _, span := range realSpans {
			tf, tl, serr := diffShortStat(ctx, shadowDir, nil, span.base, span.tip)
			if serr != nil {
				h.logger.Printf("gateway: push %s: held diff shortstat: %v", shortHash(ps.upstream), serr)
				return auditUnknown()
			}
			totalFiles += tf
			totalLines += tl
		}
		payload.TotalFiles = totalFiles
		payload.TotalLines = totalLines
	}

	// 6b (WR-02): count the commits this push introduces, so the review UI can
	// flag multi-commit pushes (the endpoints diff shows the COMBINED result;
	// content committed then reverted inside the range never appears in it).
	// Counted in shadow.git as the union of staged tips minus everything
	// reachable from the mirror's refs — at capture time the mirror's
	// refs/heads + refs/tags still point at the hold-time upstream state and
	// the staged commits hang off marks/pins only, so the count is exactly the
	// new commits. A count failure fails CLOSED like every other capture step.
	if len(captures) > 0 {
		args := []string{"rev-list", "--count"}
		for _, c := range captures {
			args = append(args, c.shadowNew)
		}
		args = append(args, "--not", "--branches", "--tags")
		out, cerr := runGitWithEnv(ctx, shadowDir, nil, args...)
		if cerr != nil {
			h.logger.Printf("gateway: push %s: held commit count: %v", shortHash(ps.upstream), cerr)
			return auditUnknown()
		}
		n, perr := strconv.Atoi(strings.TrimSpace(string(out)))
		if perr != nil {
			h.logger.Printf("gateway: push %s: held commit count parse: %v", shortHash(ps.upstream), perr)
			return auditUnknown()
		}
		payload.CommitCount = n
	}

	// 7. Pin reachability: refs/lethe/held/<pushID>/<i> per staged commit in
	// shadow.git (belt-and-braces, A5 — the materialized row + the staleness
	// probe carry the correctness load; the pin keeps the staged objects
	// ref-reachable regardless of how fast-import attached refs).
	shadowNews := make([]string, 0, len(captures))
	for i, c := range captures {
		shadowNews = append(shadowNews, c.shadowNew)
		pinRef := fmt.Sprintf("refs/lethe/held/%s/%d", pushID, i)
		if _, perr := runGitWithEnv(ctx, shadowDir, nil, "update-ref", pinRef, c.shadowNew); perr != nil {
			h.logger.Printf("gateway: push %s: held pin ref: %v", shortHash(ps.upstream), perr)
			return auditUnknown()
		}
	}

	// 8. Persist the pending_push row — the artifact of record. An insert
	// error fails closed: never hold without a persisted record. The pins are
	// best-effort removed so an unpersisted hold leaves no debris.
	refTuples := make([]pushverify.RefTuple, 0, len(env.Refs))
	for _, ref := range env.Refs {
		refTuples = append(refTuples, pushverify.RefTuple{Name: ref.Name, Old: ref.Old, New: ref.New})
	}
	row := pushverify.PendingPush{
		PushID:         pushID,
		TenantID:       ps.tenantID,
		RepoID:         ps.repoID,
		ReqID:          env.ReqID,
		ClientIdentity: clientIdentity,
		Refspecs:       refspecs, // verbatim, including any '+' force prefix
		RefTuples:      refTuples,
		ShadowNews:     shadowNews,
		RealParent:     realParent,
		Diff:           payload,
	}
	if ierr := h.pushVerify.InsertPending(ctx, row); ierr != nil {
		h.logger.Printf("gateway: push %s: held insert pending: %v", shortHash(ps.upstream), ierr)
		deleteHeldPins(ctx, shadowDir, pushID, len(shadowNews))
		return auditUnknown()
	}

	// 9 + 10. Terminal bookkeeping + the held verdict. RunPushHook already
	// exits non-zero for any non-accepted category: git discards the push,
	// the upstream stays untouched (D-03 Mechanism A).
	return heldReturn(
		PushVerdict{Category: "held", Line: heldPushLine},
		[]byte(`{"maturity":"LOW"}`),
	)
}

// refspecSrc returns the src half of a push refspec — the part before ':',
// with any '+' force prefix stripped. A DELETE refspec (":refs/...") yields "".
func refspecSrc(spec string) string {
	spec = strings.TrimPrefix(spec, "+")
	if i := strings.IndexByte(spec, ':'); i >= 0 {
		return spec[:i]
	}
	return spec
}

// refspecDst returns the dst half of a push refspec — the refname after ':'.
// A src-only refspec (no ':') yields "".
func refspecDst(spec string) string {
	if i := strings.IndexByte(spec, ':'); i >= 0 {
		return spec[i+1:]
	}
	return ""
}

// lsRemoteUpstreamTip reads the upstream's CURRENT tip for refname (the WR-07
// force-replay probe) via `git ls-remote`, with the same transient-credential
// injection as pushUpstream. It returns "" when the ref does not exist
// upstream. The error carries NO argv and NO stderr: both can embed the
// credential header or the raw upstream URL, neither of which may reach a log
// line (MAP-05 / D-04 discipline) — only the exit error and the short hash.
func lsRemoteUpstreamTip(ctx context.Context, dir, upstream, refname string, auth upstreamAuth) (string, error) {
	args := pipeline.GitLsRemoteArgsWithCred(upstream, refname,
		pipeline.UpstreamAuth{Type: auth.Type, Credential: auth.Credential})
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	var stdout bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = io.Discard
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("gateway: ls-remote %s: %w", shortHash(upstream), err)
	}
	fields := strings.Fields(strings.TrimSpace(stdout.String()))
	if len(fields) == 0 {
		return "", nil // the ref does not exist upstream
	}
	return fields[0], nil
}

// probeForceRefspecTips is the WR-07 TOCTOU guard for FORCE replays. A
// refspec captured with the '+' prefix replays with force and would silently
// CLOBBER any upstream movement between hold and approval (an out-of-band
// push that bypassed Lethe): git's non-fast-forward rejection — the ErrStale
// safety net for plain refspecs — never fires under force, and the diff the
// admin reviewed was computed against the hold-time base, so the actual
// destructive delta at approval time could be larger and never re-shown.
//
// For each force refspec, read the upstream's CURRENT dst tip and require it
// to match the hold-time expectation: RealParent for the boundary UPDATE
// (ref.Old was the upstream tip at hold time — servePush's cacheGet had just
// synced the mirror), absent for a CREATE. Any mismatch — or an unverifiable
// expectation — maps to ErrStale with the row INTACT, mirroring the
// non-fast-forward posture (the admin re-reviews). A probe transport failure
// maps to ErrUpstream (held-safe, retryable).
func (h *ReadHandler) probeForceRefspecTips(ctx context.Context, shadowDir, upstream string, auth upstreamAuth, row pushverify.PendingPush) error {
	for _, spec := range row.Refspecs {
		if !strings.HasPrefix(spec, "+") {
			continue // plain refspec — git's non-fast-forward rejection guards it
		}
		if refspecSrc(spec) == "" {
			continue // DELETE — no staged content to force-replay
		}
		dst := refspecDst(spec)
		if dst == "" {
			continue // src-only refspec — no dst ref to probe
		}
		var tuple *pushverify.RefTuple
		for i := range row.RefTuples {
			if row.RefTuples[i].Name == dst {
				tuple = &row.RefTuples[i]
				break
			}
		}
		if tuple == nil || (tuple.Old != zeroOIDPush && row.RealParent == "") {
			// No hold-time expectation derivable — never force-replay blind.
			return fmt.Errorf("gateway: forward held push: force refspec without verifiable base: %w", pushverify.ErrStale)
		}
		expected := "" // CREATE: the ref must still be absent upstream
		if tuple.Old != zeroOIDPush {
			expected = row.RealParent
		}
		current, err := lsRemoteUpstreamTip(ctx, shadowDir, upstream, dst, auth)
		if err != nil {
			return fmt.Errorf("gateway: forward held push: force-replay probe: %v: %w", err, pushverify.ErrUpstream)
		}
		if current != expected {
			return fmt.Errorf("gateway: forward held push: upstream moved under force refspec: %w", pushverify.ErrStale)
		}
	}
	return nil
}

// emptyTreeOID computes the empty-tree object id inside dir (via git, so the
// value is correct for the repo's object format — SHA-1 vs SHA-256). Git
// special-cases the empty tree, so diffing against it needs no object write.
func emptyTreeOID(ctx context.Context, dir string, extraEnv []string) (string, error) {
	out, err := runGitWithEnv(ctx, dir, extraEnv, "hash-object", "-t", "tree", "/dev/null")
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

// deleteHeldPins best-effort removes the refs/lethe/held/<pushID>/<i> pins.
// Errors are swallowed: the shadow tree may already be wiped (Pitfall 1), and
// pin cleanup must never mask the caller's primary outcome.
func deleteHeldPins(ctx context.Context, shadowDir, pushID string, n int) {
	for i := 0; i < n; i++ {
		pinRef := fmt.Sprintf("refs/lethe/held/%s/%d", pushID, i)
		_, _ = runGitWithEnv(ctx, shadowDir, nil, "update-ref", "-d", pinRef)
	}
}

const (
	// forwardLockTimeout bounds how long ForwardHeldPush waits for the
	// per-repo push lock before surfacing ErrBusy (api: 503). An in-flight
	// clone holds the same RWMutex's RLock for potentially minutes and must
	// not hang an admin request (29-RESEARCH Pitfall 5).
	forwardLockTimeout = 5 * time.Second
	// forwardLockRetryInterval is the TryLock polling cadence inside the
	// bounded acquisition loop.
	forwardLockRetryInterval = 50 * time.Millisecond
)

// tryAcquireRepoPushLock attempts the SAME per-(tenant,repo,upstream) push
// lock handlePush takes, but deadline-bounded: TryLock in a short retry loop
// honoring ctx, giving up after forwardLockTimeout with pushverify.ErrBusy.
// Shared by ForwardHeldPush AND RejectHeldPush (WR-06) — approve and reject
// are mutually exclusive per repo, like every other shadow-touching path.
func (h *ReadHandler) tryAcquireRepoPushLock(ctx context.Context, tenantID, repoID, upstream string) (func(), error) {
	deadline := time.Now().Add(forwardLockTimeout)
	for {
		if release, ok := h.cache.TryAcquirePushLockForRepo(tenantID, repoID, upstream); ok {
			return release, nil
		}
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("gateway: held push lock %s: %w", shortHash(upstream), pushverify.ErrBusy)
		}
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("gateway: held push lock %s: %w", shortHash(upstream), pushverify.ErrBusy)
		case <-time.After(forwardLockRetryInterval):
		}
	}
}

// ForwardHeldPush replays an approved held push out-of-band from shadow.git to
// the real upstream (D-03: no client re-push) — the gateway side of the api
// PushVerificationService seam (the plan-29-03 main.go adapter calls it; api
// itself never imports gateway, D-04).
//
// upstream + authType/credential arrive RESOLVED-FRESH from the caller (the
// adapter resolves them via the same repoRepo+credKey pair NewDBRepoResolver
// uses) — neither is ever persisted in the pending row, so credential rotation
// between hold and approval is harmless. They are plain scalars (the
// ResolvedRepo / pipeline.UpstreamAuth shape) because the caller lives in
// package main and cannot construct the gateway-internal upstreamAuth carrier;
// an empty authType is the public path (zero upstreamAuth).
//
// Sentinel mapping for the api layer (errors.Is-matchable through the wraps):
//   - pushverify.ErrBusy (503): the per-repo lock was not acquired in time.
//   - pushverify.ErrNotFound (404): no pending row — a second concurrent
//     approve sees no row after the first deletes it (idempotent-safe).
//   - pushverify.ErrStale (409, row INTACT): the staged shadow content is gone
//     or changed (the three verified wipe vectors — freeze invalidation,
//     fingerprint rebuild, reapers) or the upstream moved (non-fast-forward).
//     Semantically correct either way: a freeze between hold and approval
//     means the held bytes were produced by the OLD table — the admin rejects.
//   - pushverify.ErrUpstream (502, row INTACT): the upstream push failed for a
//     transport/auth/unknown reason; held-safe, retryable.
//
// The clean-push counter increments ONLY on an upstream-ACCEPTED verdict (the
// D-01 track-record signal) — never on the approve click.
//
// No git audit event is recorded here: the human-actor approve/reject audit is
// api-side (D-06).
func (h *ReadHandler) ForwardHeldPush(ctx context.Context, tenantID, repoID, upstream, authType string, credential []byte, pushID string) (PushVerdict, error) {
	if h.pushVerify == nil {
		return PushVerdict{}, fmt.Errorf("gateway: forward held push: push verification store not wired")
	}
	auth := upstreamAuth{Type: authType, Credential: credential}

	// 1. Bounded lock — the SAME lock instance the push/clone paths use for
	// this (tenant, repo, upstream), so a forward never races a live push.
	release, err := h.tryAcquireRepoPushLock(ctx, tenantID, repoID, upstream)
	if err != nil {
		return PushVerdict{}, err
	}
	defer release()

	// 2. Load the pending row (tenant + repo scoped).
	row, found, err := h.pushVerify.GetPending(ctx, tenantID, repoID, pushID)
	if err != nil {
		return PushVerdict{}, fmt.Errorf("gateway: forward held push: load pending: %w", err)
	}
	if !found {
		return PushVerdict{}, fmt.Errorf("gateway: forward held push: %w", pushverify.ErrNotFound)
	}

	// 3. Staleness probe (THE Pitfall-1 guard): the shadow tree must exist and
	// every staged commit OID must still resolve. `git cat-file -e` subsumes
	// the pinned-ref check — if the object is present (pinned or otherwise)
	// the replay is byte-faithful; if it is gone, no ref could resolve it
	// either. Any failure → ErrStale with the row INTACT (the admin rejects
	// per the UI copy; the materialized diff remains the artifact of record).
	shadowDir := filepath.Join(h.cache.MarksDirForRepo(tenantID, repoID, upstream), "shadow.git")
	if _, statErr := os.Stat(filepath.Join(shadowDir, "objects")); statErr != nil {
		return PushVerdict{}, fmt.Errorf("gateway: forward held push: shadow gone: %w", pushverify.ErrStale)
	}
	for _, oid := range row.ShadowNews {
		if _, cerr := runGitWithEnv(ctx, shadowDir, nil, "cat-file", "-e", oid+"^{commit}"); cerr != nil {
			return PushVerdict{}, fmt.Errorf("gateway: forward held push: staged commit missing: %w", pushverify.ErrStale)
		}
	}

	// 3b (WR-07): force-replay TOCTOU guard — re-validate the upstream's
	// current tip for every '+'-prefixed refspec before replaying. A plain
	// refspec is protected by git's own non-fast-forward rejection below; a
	// force refspec is not, and must never silently clobber upstream movement
	// that happened between hold and approval.
	if perr := h.probeForceRefspecTips(ctx, shadowDir, upstream, auth, row); perr != nil {
		return PushVerdict{}, perr
	}

	// 4. Replay: pushUpstream verbatim, refspecs exactly as captured at hold
	// (including any '+' force prefix). Upstream stderr stays inside the
	// gateway (MAP-05) — only the fixed-vocabulary verdict surfaces.
	verdict, _ := pushUpstream(ctx, shadowDir, upstream, row.Refspecs, auth)

	// 5. Accepted → bookkeeping: unpin, delete the row, and increment the
	// clean-push counter (upstream-ACCEPTED is the ONLY increment trigger).
	// Post-accept cleanup errors are logged fail-open: the upstream state is
	// the truth, and a leftover row/pin is reclaimed by a retried approve
	// (idempotent delete) or a reject.
	//
	// WR-04: deliberately NO MarkFreshForRepo here. The transparent-forward
	// analogy does not hold: on a transparent push the hook exited 0, so
	// receive-pack landed the new commits in the cached bare.git BEFORE
	// markFresh ran. On a HELD push the hook exited non-zero at hold time —
	// git discarded the quarantine and bare.git was never updated. After this
	// out-of-band replay the upstream has the new commit but the anonymized
	// mirror does not; advancing the TTL clock would actively serve clones a
	// mirror that is BEHIND the upstream the gateway itself just wrote to.
	// Let the TTL expire naturally so the next Get refetches.
	if verdict.Category == "accepted" {
		deleteHeldPins(ctx, shadowDir, pushID, len(row.ShadowNews))
		if derr := h.pushVerify.DeletePending(ctx, tenantID, repoID, pushID); derr != nil && h.logger != nil {
			h.logger.Printf("gateway: forward held push %s: delete pending (continuing): %v", shortHash(upstream), derr)
		}
		if rerr := h.pushVerify.RecordCleanPush(ctx, tenantID, repoID, time.Now().UTC()); rerr != nil && h.logger != nil {
			h.logger.Printf("gateway: forward held push %s: record clean push (continuing): %v", shortHash(upstream), rerr)
		}
		return verdict, nil
	}

	// 6. Non-accepted → row INTACT, pins INTACT. Map the fixed verdict
	// category to the typed sentinel — never upstream stderr bytes.
	switch verdict.Category {
	case "non-fast-forward":
		// The reviewed bytes can no longer apply as reviewed.
		return verdict, fmt.Errorf("gateway: forward held push: %s: %w", verdict.Category, pushverify.ErrStale)
	default:
		// auth-failed / upstream-unavailable / hook-rejected / unknown:
		// held-safe upstream failure.
		return verdict, fmt.Errorf("gateway: forward held push: %s: %w", verdict.Category, pushverify.ErrUpstream)
	}
}

// RejectHeldPush discards a held push: best-effort unpin + delete the pending
// row. NO upstream interaction happens — reject = upstream untouched by
// construction (D-03: the original push was natively rejected by git at hold
// time; nothing was ever forwarded). A missing row → pushverify.ErrNotFound
// (404, idempotent-safe). Pin removal ignores errors: the shadow tree may
// already be wiped (Pitfall 1). The human-actor audit is recorded api-side
// (D-06) — this method records no git event.
//
// WR-06: reject takes the SAME bounded per-(tenant,repo,upstream) push lock
// ForwardHeldPush holds. Without it, a reject could interleave with an
// in-flight approve's replay: the reject would delete the row and return 200
// with the "upstream left untouched" guarantee while the approve's replay
// landed on the upstream — a factually wrong response and a contradictory
// git.push.rejected audit event. Contention maps to pushverify.ErrBusy (503)
// like every other shadow-touching path.
func (h *ReadHandler) RejectHeldPush(ctx context.Context, tenantID, repoID, upstream, pushID string) error {
	if h.pushVerify == nil {
		return fmt.Errorf("gateway: reject held push: push verification store not wired")
	}

	release, lerr := h.tryAcquireRepoPushLock(ctx, tenantID, repoID, upstream)
	if lerr != nil {
		return fmt.Errorf("gateway: reject held push: %w", lerr)
	}
	defer release()

	row, found, err := h.pushVerify.GetPending(ctx, tenantID, repoID, pushID)
	if err != nil {
		return fmt.Errorf("gateway: reject held push: load pending: %w", err)
	}
	if !found {
		return fmt.Errorf("gateway: reject held push: %w", pushverify.ErrNotFound)
	}

	shadowDir := filepath.Join(h.cache.MarksDirForRepo(tenantID, repoID, upstream), "shadow.git")
	deleteHeldPins(ctx, shadowDir, pushID, len(row.ShadowNews))

	if derr := h.pushVerify.DeletePending(ctx, tenantID, repoID, pushID); derr != nil {
		return fmt.Errorf("gateway: reject held push: delete pending: %w", derr)
	}
	return nil
}

// parsedDiffFile / parsedDiffLine are the intermediate shape of one side of a
// unified diff before fake/real pairing.
type parsedDiffFile struct {
	file  string
	lines []parsedDiffLine
}

type parsedDiffLine struct {
	kind string // "context" | "added" | "removed"
	text string
}

// parseUnifiedDiffReader parses a unified diff STREAM into per-file body
// lines, stopping early — truncated=true — once the capture budgets are
// exhausted: maxFiles parsed file entries or maxLines parsed body lines
// (budgets <= 0 mean "no more room"; the next file header / body line
// truncates immediately). Header noise (index/mode/---/+++ lines, hunk
// headers, "\ No newline" markers) is skipped; only hunk body lines become
// parsedDiffLines. Binary files contribute a file entry with zero lines. The
// parser is shape-tolerant: a malformed region yields fewer lines rather than
// an error (the pairing step degrades honestly via PairingDegraded).
//
// WR-03: budget-bounded streaming is what keeps capture-time memory bounded
// by the caps instead of by the push size — the caller (captureDiffSide)
// feeds the subprocess stdout directly and kills it on truncation.
//
// CR-01: the scanner error IS checked. A single line longer than the 4 MiB
// scanner buffer previously made sc.Scan() return false with bufio.ErrTooLong
// and silently dropped everything after it — on BOTH diff sides at the same
// structural position, so the stored payload still paired cleanly with
// CapHit=false and UNDER-REPORTED totals, and "approval forwards the complete
// push" included the unreviewed tail. Any scan error now surfaces; the capture
// path maps it to the fail-closed unknown verdict (never persist a hold whose
// review payload is known-incomplete).
func parseUnifiedDiffReader(r io.Reader, maxFiles, maxLines int) ([]parsedDiffFile, bool, error) {
	var files []parsedDiffFile
	bodyLines := 0
	inHunk := false
	truncated := false
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
scan:
	for sc.Scan() {
		line := sc.Text()
		switch {
		case strings.HasPrefix(line, "diff --git "):
			if len(files) >= maxFiles {
				truncated = true
				break scan
			}
			files = append(files, parsedDiffFile{file: parseDiffGitPath(line)})
			inHunk = false
		case len(files) == 0:
			// Preamble before any file header — ignore.
		case !inHunk && strings.HasPrefix(line, "+++ b/"):
			files[len(files)-1].file = strings.TrimPrefix(line, "+++ b/")
		case strings.HasPrefix(line, "@@"):
			inHunk = true
		case !inHunk:
			// Per-file header block (index/mode/--- lines) — skip.
		case strings.HasPrefix(line, "+"), strings.HasPrefix(line, "-"), strings.HasPrefix(line, " "):
			if bodyLines >= maxLines {
				truncated = true
				break scan
			}
			kind := "context"
			switch line[0] {
			case '+':
				kind = "added"
			case '-':
				kind = "removed"
			}
			files[len(files)-1].lines = append(files[len(files)-1].lines, parsedDiffLine{kind: kind, text: line[1:]})
			bodyLines++
		default:
			// "\ No newline at end of file" and anything unexpected — skip.
		}
	}
	if err := sc.Err(); err != nil {
		return nil, false, fmt.Errorf("gateway: parse diff: %w", err)
	}
	return files, truncated, nil
}

// captureDiffSide streams ONE `git diff <base> <tip>` through the bounded
// unified-diff parser (WR-03): the subprocess stdout is consumed incrementally
// via StdoutPipe and the parse aborts — and the subprocess is killed — once
// the remaining capture budgets are exhausted. Capture-time memory is thereby
// bounded by maxHeldDiffFiles/maxHeldDiffLines instead of by the push size
// (the previous shape buffered the ENTIRE diff of both sides into memory
// before any cap applied, letting an authenticated multi-GB push hold
// gigabytes of gateway memory). A parse error (CR-01) or a git failure fails
// the capture; a kill-induced exit after truncation is expected and ignored.
func captureDiffSide(ctx context.Context, dir string, extraEnv []string, base, tip string, maxFiles, maxLines int) ([]parsedDiffFile, bool, error) {
	cmd := exec.CommandContext(ctx, "git", "diff", base, tip)
	cmd.Dir = dir
	if len(extraEnv) > 0 {
		cmd.Env = append(os.Environ(), extraEnv...)
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, false, fmt.Errorf("gateway: held diff pipe: %w", err)
	}
	if err := cmd.Start(); err != nil {
		return nil, false, fmt.Errorf("gateway: held diff start: %w", err)
	}
	files, truncated, perr := parseUnifiedDiffReader(stdout, maxFiles, maxLines)
	if truncated || perr != nil {
		// The parse stopped mid-stream: kill the subprocess so Wait can never
		// block on a writer stuck against the full pipe.
		_ = cmd.Process.Kill()
	}
	werr := cmd.Wait()
	if perr != nil {
		return nil, false, perr
	}
	if werr != nil && !truncated {
		return nil, false, fmt.Errorf("gateway: git diff: %w\nstderr: %s", werr, sanitizeOIDs(stderr.String()))
	}
	return files, truncated, nil
}

// diffShortStat returns the TRUE (changed files, insertions+deletions) totals
// of one `git diff` via --shortstat — a single bounded output line regardless
// of the diff size. Used to populate the honest D-09 totals when the bounded
// streaming parse truncated (WR-03): total_lines then counts CHANGED lines
// (insertions+deletions, no context), the closest honest total available
// without rematerializing the unbounded diff.
func diffShortStat(ctx context.Context, dir string, extraEnv []string, base, tip string) (int, int, error) {
	out, err := runGitWithEnv(ctx, dir, extraEnv, "diff", "--shortstat", base, tip)
	if err != nil {
		return 0, 0, err
	}
	files, lines := parseShortStat(string(out))
	return files, lines, nil
}

// parseShortStat parses git's shortstat line — " N files changed, X
// insertions(+), Y deletions(-)" with each clause optional — into
// (files, insertions+deletions). An empty/unrecognized input yields (0, 0).
func parseShortStat(s string) (files, lines int) {
	for _, part := range strings.Split(s, ",") {
		fields := strings.Fields(part)
		if len(fields) < 2 {
			continue
		}
		n, err := strconv.Atoi(fields[0])
		if err != nil {
			continue
		}
		switch {
		case strings.HasPrefix(fields[1], "file"):
			files = n
		case strings.HasPrefix(fields[1], "insertion"), strings.HasPrefix(fields[1], "deletion"):
			lines += n
		}
	}
	return files, lines
}

// parseDiffGitPath extracts the b-side path from a "diff --git a/x b/y" line.
// The +++ header overrides it when present; this is the fallback (covers
// deletions, whose +++ side is /dev/null).
func parseDiffGitPath(line string) string {
	if i := strings.LastIndex(line, " b/"); i >= 0 {
		return line[i+3:]
	}
	return line
}

// pairHeldDiffs pairs the fake-side and real-side parsed diffs positionally
// (per file, per line) into the bounded DiffPayload. Deanonymization preserves
// line structure (A4), so an aligned pairing is the expected case; ANY shape
// mismatch (file count, per-file line count, or per-line kind) falls back to
// real-side lines with empty Fake and PairingDegraded=true — the review still
// shows exactly what would land upstream. The payload is bounded at
// maxHeldDiffFiles/maxHeldDiffLines with CapHit + TRUE totals (D-09).
func pairHeldDiffs(fake, real []parsedDiffFile) pushverify.DiffPayload {
	aligned := len(fake) == len(real)
	for i := 0; aligned && i < len(real); i++ {
		if len(fake[i].lines) != len(real[i].lines) {
			aligned = false
			break
		}
		for j := range real[i].lines {
			if fake[i].lines[j].kind != real[i].lines[j].kind {
				aligned = false
				break
			}
		}
	}

	payload := pushverify.DiffPayload{
		Files:           make([]pushverify.DiffFile, 0, len(real)),
		TotalFiles:      len(real),
		PairingDegraded: !aligned,
	}
	for _, f := range real {
		payload.TotalLines += len(f.lines)
	}

	lineBudget := maxHeldDiffLines
	for i, rf := range real {
		if i >= maxHeldDiffFiles || lineBudget <= 0 {
			payload.CapHit = true
			break
		}
		df := pushverify.DiffFile{File: rf.file, Lines: make([]pushverify.DiffLine, 0, len(rf.lines))}
		for j, rl := range rf.lines {
			if lineBudget <= 0 {
				payload.CapHit = true
				break
			}
			dl := pushverify.DiffLine{Kind: rl.kind, Real: rl.text}
			if aligned {
				dl.Fake = fake[i].lines[j].text
			}
			df.Lines = append(df.Lines, dl)
			lineBudget--
		}
		payload.Files = append(payload.Files, df)
	}
	return payload
}
