// push.go wires the push pipeline into the gateway (Plan 04-05). It owns five
// surfaces that together implement D-03..D-15 for git-receive-pack:
//
//  1. servePush — the HTTP method. It mirrors serveCGI (cgi.go): resolve the
//     bare.git path via cache.Get (which installs the pre-receive hook,
//     Plan 04-02), store the client identity keyed by req_id, then dispatch
//     git-http-backend with two extra env vars (LETHE_PUSH_SOCKET +
//     LETHE_PUSH_REQ_ID) so the hook subprocess can dial back.
//  2. HandlePushEnvelope — the UDS-side orchestration. git-receive-pack runs
//     the pre-receive hook, which execs `lethe-gateway push-hook` (RunPushHook),
//     which dials the UDS and sends a pushEnvelope. HandlePushEnvelope takes the
//     per-upstream push lock (D-05), writes push.lock + push.intent (D-06),
//     lazily inits shadow.git (D-02), deanonymizes via Cache.RunReverse (D-12),
//     computes refspecs (D-09), pushes upstream, advances the TTL on success
//     (D-11), and emits exactly one audit line on every return path (D-15).
//  3. StartPushSocket — the UDS server the hook subprocess connects to.
//  4. RunPushHook — the `lethe-gateway push-hook` subcommand entry point.
//  5. (requireIdentityHeader lives in middleware.go — D-14.)
//
// D-03 (Mechanism A): atomicity is provided NATIVELY by git. The bare.git refs
// update only if the pre-receive hook exits 0; the hook exits non-zero whenever
// HandlePushEnvelope returns a non-accepted verdict. There is NO git update-ref
// rollback code in Lethe (D-04).
//
// MAP-05 / D-12 (store-read-only): the only mapping involvement on the push path
// is Cache.RunReverse (engine.Deanonymize). receive-pack lands the anonymized
// bytes into bare.git with NO engine involvement. The only bytes that reach the
// client are the fixed-vocabulary PushVerdict.Line — upstream stderr stays
// inside the gateway.
//
// Log discipline: every error wrap and log line uses shortHash(upstream); the
// raw upstream URL NEVER appears.
package gateway

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/cgi"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/zkarahacane/lethe/internal/ancestry"
	"github.com/zkarahacane/lethe/internal/audit"
	"github.com/zkarahacane/lethe/internal/config"
	"github.com/zkarahacane/lethe/internal/pushverify"
)

// zeroOIDPush is the 40-char all-zeroes object ID git uses on the pre-receive
// hook stdin to mark a ref creation (oldrev) or deletion (newrev). It is a
// duplicate of shadow.go's zeroOID, named distinctly to avoid a redeclaration
// within the package while keeping push.go self-documenting.
const zeroOIDPush = "0000000000000000000000000000000000000000"

// HookRefspec is one (old, new, name) triple as carried over the UDS wire from
// the push-hook subprocess to HandlePushEnvelope. It is the JSON-tagged wire
// form of shadow.go's HookTuple (which is the in-process struct computeRefspecs
// consumes).
type HookRefspec struct {
	Old  string `json:"old"`
	New  string `json:"new"`
	Name string `json:"name"`
}

// pushEnvelope is the request the push-hook subprocess sends over the UDS.
//
//   - ReqID correlates the push with the originating HTTP request (the audit
//     line + the pendingPushClients identity lookup).
//   - UpstreamSha is hex(sha256(upstream)) derived by the hook from GIT_DIR;
//     HandlePushEnvelope resolves it against h.upstreamSha. The raw upstream URL
//     never travels over the wire or the hook command line.
//   - Refs is the per-ref tuple list from the hook's stdin.
//   - ObjectDir / AltObjectDirs carry git's push-quarantine object directories
//     (GIT_OBJECT_DIRECTORY + GIT_ALTERNATE_OBJECT_DIRECTORIES). When the
//     pre-receive hook fires, the pushed objects live in a quarantine incoming
//     directory and are NOT yet in the permanent object store. A separate
//     fast-export subprocess (RunReverse) cannot see them unless it inherits
//     these env vars. The hook captures them from its own environment and the
//     gateway re-applies them to the fast-export stage so it can resolve both
//     the newly-pushed (quarantined) commits and any pre-existing objects.
type pushEnvelope struct {
	ReqID         string        `json:"req_id"`
	UpstreamSha   string        `json:"upstream_sha"`
	Refs          []HookRefspec `json:"refs"`
	ObjectDir     string        `json:"object_dir,omitempty"`
	AltObjectDirs string        `json:"alt_object_dirs,omitempty"`
}

// pushResponse is the verdict HandlePushEnvelope returns over the UDS. Category
// feeds the hook's exit code (accepted → 0, else 1); Line is the fixed-vocabulary
// `remote: ...` string the hook writes to its stderr (MAP-05).
type pushResponse struct {
	Category string `json:"category"`
	Line     string `json:"line"`
}

// servePush is the git-receive-pack HTTP method (D-03 Mechanism A). It mirrors
// serveCGI (cgi.go) — same git-http-backend invocation — plus three push-specific
// steps:
//
//  1. D-14 inline fallback: reject with 401 if the configured identity header is
//     absent (defense-in-depth; requireIdentityHeader in middleware.go catches
//     this earlier in the chain).
//  2. Push-disabled guard: if no UDS path is wired, return 503 (the gateway was
//     built without WithPushSocketPath).
//  3. Resolve bare.git via cache.Get (this also installs the pre-receive hook +
//     http.receivepack=true on the bare.git, Plan 04-02's Run success path).
//  4. Store the client identity keyed by req_id so HandlePushEnvelope can record
//     it in the audit line.
//  5. Dispatch git-http-backend with LETHE_PUSH_SOCKET + LETHE_PUSH_REQ_ID
//     appended to the D-01 env so the hook subprocess can dial back.
func (h *ReadHandler) servePush(w http.ResponseWriter, r *http.Request, entry config.RepoEntry, auth upstreamAuth, smartSuffix string) {
	// D-14 (defense-in-depth): reject a push lacking the client identity header.
	if h.remoteUserHeader != "" && r.Header.Get(h.remoteUserHeader) == "" {
		http.Error(w,
			"remote: lethe: missing client identity header (LETHE_REMOTE_USER_HEADER="+h.remoteUserHeader+")\n",
			http.StatusUnauthorized)
		return
	}

	// Push must be explicitly enabled (a UDS path wired). Without it the hook
	// has nowhere to dial back, so reject up front rather than spawning
	// git-receive-pack into a dead end.
	if h.pushSocketPath == "" {
		h.logger.Printf("gateway: push disabled (no socket) upstream=%s req_id=%s",
			shortHash(entry.Upstream), reqIDFromContext(r.Context()))
		http.Error(w, "remote: lethe: push disabled", http.StatusServiceUnavailable)
		return
	}

	// Resolve bare.git (mirrors cgi.go:80-94). cache.Get also ensures the
	// pre-receive hook + http.receivepack are installed (Plan 04-02 Run path).
	// Phase 15: a token-auth repo routes through cacheGet -> cache.GetWithAuth so
	// the bare-mirror clone/fetch authenticates to the real upstream; a public
	// repo takes the unchanged cache.Get path. The clone-direction credential is
	// the same one a follow-up push reuses (the mirror is refreshed on the next
	// Get within this servePush before receive-pack runs).
	bareRepoPath, err := h.cacheGet(r.Context(), entry.Upstream, auth)
	if err != nil {
		h.logger.Printf("gateway: cache refresh upstream=%s req_id=%s err=%v",
			shortHash(entry.Upstream),
			reqIDFromContext(r.Context()),
			err,
		)
		http.Error(w, "upstream refresh failed", http.StatusBadGateway)
		return
	}
	bareRepoParent := filepath.Dir(bareRepoPath)

	// Store the authenticated client identity keyed by req_id. The hook
	// subprocess is NOT trusted to carry the identity (it only knows the
	// upstream sha + req_id); HandlePushEnvelope loads it from here.
	//
	// Source of truth for the identity:
	//   - remoteUserHeader set (trusted reverse proxy in front): read the
	//     proxy-injected header (the guard above already rejected an absent one).
	//   - remoteUserHeader disabled (PAT-direct topology, e.g. make demo): there
	//     is no proxy header, but the gateway authenticated the client itself via
	//     PAT, so derive the identity from the authenticated principal. This keeps
	//     the audit line populated (PAT user email) instead of "unknown".
	reqID := reqIDFromContext(r.Context())
	clientIdentity := r.Header.Get(h.remoteUserHeader)
	if h.remoteUserHeader == "" {
		clientIdentity = actorFromCtx(r.Context())
	}
	h.pendingPushClients.Store(reqID, clientIdentity)
	defer h.pendingPushClients.Delete(reqID)

	handler := &cgi.Handler{
		Path: h.gitHTTPBackendPath,
		Dir:  bareRepoParent,
		Env: []string{
			"GIT_PROJECT_ROOT=" + bareRepoParent,
			"GIT_HTTP_EXPORT_ALL=1",
			"PATH_INFO=/bare.git" + smartSuffix,
			// Push-specific: the hook subprocess reads these to dial the UDS
			// and correlate the push with this request.
			"LETHE_PUSH_SOCKET=" + h.pushSocketPath,
			"LETHE_PUSH_REQ_ID=" + reqID,
		},
		Stderr: h.logger.Writer(),
	}
	serveCGIHandler(handler, w, r)
}

// HandlePushEnvelope is the UDS-side orchestration of one push (D-05..D-15). It
// is invoked by StartPushSocket's accept loop with the envelope decoded from the
// hook subprocess. It returns a pushResponse whose Category drives the hook's
// exit code and whose Line is the only byte sequence that reaches the client.
//
// Invariant: every return path emits EXACTLY ONE audit line (D-15 / T-04-19).
func (h *ReadHandler) HandlePushEnvelope(ctx context.Context, env pushEnvelope) pushResponse {
	start := time.Now()

	// Phase 13A: a TENANT push records (tenantID, upstream) keyed by req_id at
	// dispatch time (servePushTenant). When present, switch to the tenant-scoped
	// orchestration — the per-tenant bare.git parent dir name is
	// hex(sha256(tenantID||NUL||upstream)), which is NOT in h.upstreamSha (that
	// index only holds single-tenant hex(sha256(upstream))), so the tenant push
	// is resolved here by req_id rather than by the sha index. The single-tenant
	// path below is byte-identical when no tenant record exists.
	if v, loaded := h.pendingPushTenant.LoadAndDelete(env.ReqID); loaded {
		if info, ok := v.(tenantPushInfo); ok {
			return h.handleTenantPushEnvelope(ctx, env, info, start)
		}
	}

	// Resolve the upstream from the sha index. An unknown sha means the hook
	// reported an upstream the gateway is not configured for — reject with the
	// generic unknown verdict (no upstream to short-hash beyond the sha itself).
	entry, ok := h.upstreamSha[env.UpstreamSha]
	if !ok {
		WriteAuditLine(h.logger, AuditFields{
			ReqID:    env.ReqID,
			Client:   "unknown",
			Upstream: "", // shortHash("") is stable; no real upstream to hash
			Refs:     formatRefsForAudit(env.Refs),
			Verdict:  "rejected:unknown",
			Duration: time.Since(start),
		})
		return pushResponse{Category: "unknown", Line: "remote: lethe: upstream rejected: unknown"}
	}

	// Client identity was stashed by servePush keyed by req_id. Load+delete so a
	// crashed handler does not leak the entry (servePush's defer also deletes it,
	// but the success path here clears it eagerly).
	clientIdentity := "unknown"
	if v, loaded := h.pendingPushClients.LoadAndDelete(env.ReqID); loaded {
		if s, isStr := v.(string); isStr && s != "" {
			clientIdentity = s
		}
	}

	return h.handlePush(ctx, env, clientIdentity, start, pushScope{
		upstream: entry.Upstream,
		marksDir: h.cache.MarksDir(entry.Upstream),
		repoDir:  h.cache.RepoDir(entry.Upstream),
		acquireLock: func() func() {
			return h.cache.AcquirePushLock(entry.Upstream)
		},
		runReverse: func(ctx context.Context, srcBareDir, dstBareDir string, posRevs, negRevs, exportEnv []string, realParent string) error {
			return h.cache.RunReverse(ctx, srcBareDir, dstBareDir, posRevs, negRevs, exportEnv, realParent)
		},
		markFresh: func() { h.cache.MarkFresh(entry.Upstream) },
	})
}

// pushScope captures the cache-keyed surfaces handlePush needs so a single push
// orchestration body serves BOTH the single-tenant path (keyed on upstream) and
// the tenant-scoped path (keyed on (tenantID, upstream)). Single-tenant
// observable behaviour is byte-identical: the closures forward to the same cache
// methods HandlePushEnvelope called inline before the refactor.
type pushScope struct {
	// tenantID is the opaque tenant UUID for the tenant-scoped push path, or ""
	// for the single-tenant path. It is used ONLY as a bounded metric label on
	// the deanonymize pipeline observation — never logged, never put in any
	// upstream-facing surface.
	tenantID string
	// repoID is the per-repo routing id (Phase 17) for the per-repo push path,
	// or "" everywhere else (legacy tenant scope, single-tenant). Together with
	// tenantID it keys the Phase 29 push-verification gate: an empty repoID is
	// the gate-bypass key — the push path stays byte-identical to the ungated
	// build. Never logged, never client-facing.
	repoID   string
	upstream string
	// auth is the resolved upstream auth (Phase 15) for the reverse-push to the
	// real upstream. The ZERO value is the public path (no credential injected),
	// keeping the single-tenant and public-repo push argv byte-identical.
	auth        upstreamAuth
	marksDir    string
	repoDir     string
	acquireLock func() func()
	runReverse  func(ctx context.Context, srcBareDir, dstBareDir string, posRevs, negRevs, exportEnv []string, realParent string) error
	markFresh   func()
}

// handleTenantPushEnvelope is the tenant-scoped entry to the push orchestration
// (Phase 13A). It loads the client identity, then runs the shared handlePush
// body against the TENANT-SCOPED cache surfaces (MarksDirForTenant /
// RepoDirForTenant / RunReverseForTenant / AcquirePushLockForTenant /
// MarkFreshForTenant) so the push deanonymizes with the correct tenant engine
// and stays isolated from every other tenant's repo.
func (h *ReadHandler) handleTenantPushEnvelope(ctx context.Context, env pushEnvelope, info tenantPushInfo, start time.Time) pushResponse {
	clientIdentity := "unknown"
	if v, loaded := h.pendingPushClients.LoadAndDelete(env.ReqID); loaded {
		if s, isStr := v.(string); isStr && s != "" {
			clientIdentity = s
		}
	}

	tenantID := info.tenantID
	repoID := info.repoID
	upstream := info.upstream

	// Phase 17: when the dispatch recorded a per-repo routing (repoID != ""), the
	// forward clone served from the PER-REPO bare.git (RepoDirForRepo), so the
	// reverse pass MUST operate on that same per-repo dir/marks/lock. Deanonymize is
	// store-driven and the bijection store is shared per-tenant (no repo dimension,
	// D-06), so restoring originals is correct regardless of which repo engine
	// drives it — only the on-disk dir must match the forward path. An empty repoID
	// falls back to the tenant-scoped surfaces, preserving the pre-Phase-17 path for
	// any record without a routed repoID.
	if repoID != "" {
		return h.handlePush(ctx, env, clientIdentity, start, pushScope{
			tenantID: tenantID,
			repoID:   repoID,
			upstream: upstream,
			auth:     info.auth,
			marksDir: h.cache.MarksDirForRepo(tenantID, repoID, upstream),
			repoDir:  h.cache.RepoDirForRepo(tenantID, repoID, upstream),
			acquireLock: func() func() {
				return h.cache.AcquirePushLockForRepo(tenantID, repoID, upstream)
			},
			runReverse: func(ctx context.Context, srcBareDir, dstBareDir string, posRevs, negRevs, exportEnv []string, realParent string) error {
				return h.cache.RunReverseForRepo(ctx, tenantID, repoID, srcBareDir, dstBareDir, posRevs, negRevs, exportEnv, realParent)
			},
			markFresh: func() { h.cache.MarkFreshForRepo(tenantID, repoID, upstream) },
		})
	}

	return h.handlePush(ctx, env, clientIdentity, start, pushScope{
		tenantID: tenantID,
		upstream: upstream,
		auth:     info.auth,
		marksDir: h.cache.MarksDirForTenant(tenantID, upstream),
		repoDir:  h.cache.RepoDirForTenant(tenantID, upstream),
		acquireLock: func() func() {
			return h.cache.AcquirePushLockForTenant(tenantID, upstream)
		},
		runReverse: func(ctx context.Context, srcBareDir, dstBareDir string, posRevs, negRevs, exportEnv []string, realParent string) error {
			return h.cache.RunReverseForTenant(ctx, tenantID, srcBareDir, dstBareDir, posRevs, negRevs, exportEnv, realParent)
		},
		markFresh: func() { h.cache.MarkFreshForTenant(tenantID, upstream) },
	})
}

// handlePush is the shared push orchestration (D-05..D-15) behind both
// HandlePushEnvelope (single-tenant) and handleTenantPushEnvelope (tenant). It
// is parameterized by pushScope so the cache keying differs while the lock /
// shadow / ancestry / merge-floor / deanonymize / refspec / upstream-push /
// audit discipline lives in exactly ONE place. The `entry.Upstream` of the
// pre-refactor body is `ps.upstream` here; every other path/lock/runReverse call
// routes through ps so the single-tenant invocation is byte-identical.
func (h *ReadHandler) handlePush(ctx context.Context, env pushEnvelope, clientIdentity string, start time.Time, ps pushScope) pushResponse {
	// auditUnknown is the shared early-return helper for every failure that maps
	// to the unknown verdict. It keeps the single-audit-line invariant trivially
	// true: every failing branch calls it exactly once and returns.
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

	// D-05: take the per-upstream write lock for the ENTIRE pipeline. This is the
	// SAME RWMutex the read path RLocks, so a concurrent clone queues behind us.
	release := ps.acquireLock()
	defer release()

	marksDir := ps.marksDir

	// D-06: atomic push.lock creation. O_CREATE|O_EXCL detects a stale lock left
	// by a prior crash — in that case reject (the operator's reaper,
	// ReapStalePushLockfiles, cleans it up at the next startup). We deliberately
	// do NOT remove a pre-existing lock here.
	pushLockPath := filepath.Join(marksDir, "push.lock")
	lf, err := os.OpenFile(pushLockPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		if errors.Is(err, os.ErrExist) {
			h.logger.Printf("gateway: push stale lock upstream=%s req_id=%s",
				shortHash(ps.upstream), env.ReqID)
			return auditUnknown()
		}
		h.logger.Printf("gateway: push %s: create lock: %v", shortHash(ps.upstream), err)
		return auditUnknown()
	}
	fmt.Fprintf(lf, "pid=%d\nreq_id=%s\nstarted=%s\n", os.Getpid(), env.ReqID, time.Now().UTC().Format(time.RFC3339))
	_ = lf.Close()
	defer func() { _ = os.Remove(pushLockPath) }()

	// push.intent — a human-readable postmortem aid recording what the push was
	// trying to do. Best-effort: a write failure does not abort the push.
	intentPath := filepath.Join(marksDir, "push.intent")
	_ = os.WriteFile(intentPath, []byte(formatRefspecsForIntent(env.Refs)), 0600)
	defer func() { _ = os.Remove(intentPath) }()

	// D-02: lazily init shadow.git (clone-mirror on first push, no-op after).
	shadowDir, err := ensureShadow(ctx, ps.upstream, marksDir)
	if err != nil {
		h.logger.Printf("gateway: push %s: ensure shadow: %v", shortHash(ps.upstream), err)
		return auditUnknown()
	}

	// F2 (D-02/D-04): construct the AncestryResolver AFTER the identity gate (the
	// graft must never precede or weaken auth). It derives the anon→real
	// commit-SHA map by joining the clone-direction marks under marksDir (D-03 —
	// no second clone, no new datastore). A construction failure fails the push
	// closed (an UPDATE must never proceed un-grafted and silently flatten).
	resolver, err := ancestry.New(ctx, marksDir)
	if err != nil {
		h.logger.Printf("gateway: push %s: ancestry resolver: %v", shortHash(ps.upstream), err)
		return auditUnknown()
	}
	defer func() { _ = resolver.Close() }()

	// CR-01 / D-02 never-flatten floor (primary): count the UPDATE tuples (both
	// Old and New non-zero) — each contributes ONE from-less boundary commit to
	// the fast-export stream. The stream graft places a SINGLE RealParent and
	// cannot disambiguate two boundaries; two refs branching from the SAME real
	// base resolve to the SAME realParent, so the per-parent distinct-value guard
	// alone (removed below) would NOT fire and the second boundary would be
	// emitted as a flattened root. Deriving boundaryRefs from the ref TUPLES
	// directly (independent of the resolved realParent values) closes that
	// same-base bypass: a push needing more than one boundary graft is rejected as
	// a whole, never partially grafted, never flattened. A CREATE (Old==zero) and
	// a DELETE (New==zero) contribute no boundary and do not count.
	boundaryRefs := 0
	for _, ref := range env.Refs {
		if ref.New != zeroOIDPush && ref.Old != zeroOIDPush {
			boundaryRefs++
		}
	}
	if boundaryRefs > 1 {
		h.logger.Printf("gateway: push %s: multi-ref boundary graft unsupported, reject (never flatten)",
			shortHash(ps.upstream))
		return auditUnknown()
	}

	// Categorize the hook tuples and derive the fast-export rev bounds. A CREATE
	// (Old == zero) contributes only a positive rev; an UPDATE contributes both a
	// positive (New) and a negative (Old); a DELETE (New == zero) contributes
	// neither — it is a pure ref removal handled by computeRefspecs.
	hookTuples := make([]HookTuple, 0, len(env.Refs))
	var positiveRevs, negativeRevs []string
	// realParent is the resolved real upstream first-parent SHA grafted onto the
	// boundary commit so the deanonymized push lands as a CHILD of real history
	// (F2). It is set ONLY for an UPDATE whose anon oldrev resolves to a known
	// real SHA; it stays "" for a CREATE (a legitimate new-branch root needs no
	// graft). It is server-side only — it NEVER reaches a client-facing line.
	var realParent string
	exportEnv := quarantineEnv(env.ObjectDir, env.AltObjectDirs)
	for _, ref := range env.Refs {
		hookTuples = append(hookTuples, HookTuple{Old: ref.Old, New: ref.New, Refname: ref.Name})
		if ref.New == zeroOIDPush {
			continue // DELETE — no rev bounds
		}
		positiveRevs = append(positiveRevs, ref.New)
		if ref.Old == zeroOIDPush {
			continue // CREATE — new-branch root, no parent to graft
		}
		// UPDATE — bound the export below the old tip.
		negativeRevs = append(negativeRevs, ref.Old)

		// F2 never-flatten floor (RESEARCH A4 / Open Question Q1): if any commit
		// this push introduces is a MERGE (>1 parent), fast-export under `--not`
		// silently DROPS the second parent — even when it is the push's own
		// oldRev (proven, git 2.50.1). The stream graft only re-parents the
		// single first parent, so a dropped merge parent cannot be recovered —
		// REJECT rather than flatten. A check failure fails the push closed.
		hasMerge, err := introducesMergeCommit(ctx, ps.repoDir, ref.Old, ref.New, exportEnv)
		if err != nil {
			h.logger.Printf("gateway: push %s: merge-boundary check: %v", shortHash(ps.upstream), err)
			return auditUnknown()
		}
		if hasMerge {
			h.logger.Printf("gateway: push %s: reject merge commit in pushed range (never flatten) ref=%s",
				shortHash(ps.upstream), ref.Name)
			return auditUnknown()
		}

		// Resolve the real upstream first-parent SHA for this UPDATE's anon
		// oldrev. found=false (unknown anon parent — e.g. cache invalidation
		// wiped the marks) → REJECT, never graft as a root, never flatten
		// (Pitfall 2 / SC-2). An error fails closed (server-side log only).
		rp, found, rerr := resolver.RealParent(ref.Old)
		if rerr != nil {
			h.logger.Printf("gateway: push %s: resolve real parent: %v", shortHash(ps.upstream), rerr)
			return auditUnknown()
		}
		if !found {
			h.logger.Printf("gateway: push %s: unknown anon parent, reject (never flatten) ref=%s",
				shortHash(ps.upstream), ref.Name)
			return auditUnknown()
		}
		// The multi-boundary case (CR-01) — including two refs sharing the SAME
		// real base, which resolve to the SAME realParent and would bypass a
		// distinct-value guard — is already rejected by the boundaryRefs>1 floor
		// above (derived from the ref tuples, independent of resolved parents).
		// With boundaryRefs<=1 guaranteed here, exactly one UPDATE tuple reaches
		// this assignment, so realParent is set once and never overwritten. D-02
		// never-flatten floor: the single graft re-parents the single boundary.
		realParent = rp
	}

	// D-12: deanonymize the new commits into shadow.git via Cache.RunReverse
	// (the ONLY mapping involvement on the push path). Skip for all-delete pushes
	// (Landmine 5: nothing to export).
	//
	// The pushed commits are still quarantined when the pre-receive hook fires, so
	// the fast-export must inherit git's quarantine object directories (carried in
	// the envelope) to resolve them. exportEnv re-applies those env vars to the
	// fast-export stage; an empty slice leaves the stage on the inherited process
	// env (defensive: a hook that did not report quarantine dirs still works for a
	// repo whose objects are already in the permanent store).
	if len(positiveRevs) > 0 {
		// Each push runs under git's OWN quarantine object directory, and that
		// quarantine is migrated/removed once the originating receive-pack exits.
		// The push-direction fast-export marks (written below by RunReverse) are
		// per-upstream files; a PRIOR push left marks referencing objects that
		// lived in ITS now-vanished quarantine. If this push's fast-export imported
		// those stale marks it would fail with "object not found" (a concurrent /
		// sequential distinct-ref push race). The push direction does not benefit
		// from cross-push incremental marks (each push has a fresh quarantine), so
		// clear the push marks before each RunReverse to guarantee a clean export.
		_ = os.Remove(filepath.Join(marksDir, "push-export-marks.txt"))
		_ = os.Remove(filepath.Join(marksDir, "push-import-marks.txt"))

		// F2: realParent (resolved above, server-side) grafts the boundary commit
		// onto real upstream history so the deanonymized push is a CHILD, not a
		// flattened root (D-02). It is "" for a CREATE — no graft, root is correct.
		revStart := time.Now()
		err := ps.runReverse(ctx, ps.repoDir, shadowDir, positiveRevs, negativeRevs, exportEnv, realParent)
		h.recordDeanonymize(ps.tenantID, time.Since(revStart), err)
		if err != nil {
			h.logger.Printf("gateway: push %s: run reverse: %v", shortHash(ps.upstream), err)
			return auditUnknown()
		}
	}

	// D-09: compute the per-ref refspecs from the populated push-direction marks.
	exportMarksPath := filepath.Join(marksDir, "push-export-marks.txt")
	importMarksPath := filepath.Join(marksDir, "push-import-marks.txt")
	_, _, refspecs, err := computeRefspecs(ctx, shadowDir, exportMarksPath, importMarksPath, hookTuples)
	if err != nil {
		h.logger.Printf("gateway: push %s: compute refspecs: %v", shortHash(ps.upstream), err)
		return auditUnknown()
	}

	// Defensive no-op: a push that resolved to zero refspecs has nothing to send
	// upstream. Treat it as accepted (D-11 advances the TTL).
	if len(refspecs) == 0 {
		ps.markFresh()
		WriteAuditLine(h.logger, AuditFields{
			ReqID:    env.ReqID,
			Client:   clientIdentity,
			Upstream: ps.upstream,
			Refs:     formatRefsForAudit(env.Refs),
			Verdict:  "accepted",
			Duration: time.Since(start),
		})
		return pushResponse{Category: "accepted", Line: ""}
	}

	// Phase 29 maturity gate (PUSH-01/PUSH-02/D-10). It sits strictly AFTER the
	// zero-refspec early-accept — so every gated push has already passed the
	// boundary/merge/unknown-parent floors and is single-boundary, linear,
	// non-empty, and replayable — and BEFORE pushUpstream, so nothing reaches
	// the real upstream ungated. The gate is bypassed BYTE-IDENTICALLY when the
	// seam is not wired (single-tenant/legacy build) or the push is not
	// per-repo routed (empty tenantID or repoID). Unlike the deliberately
	// fail-open audit seam, a maturity-read error on a GATED repo fails CLOSED
	// (reject): the gate is a security control (D-10).
	gatedHigh := false
	if h.pushVerify != nil && ps.tenantID != "" && ps.repoID != "" {
		state, _, gerr := h.pushVerify.GetState(ctx, ps.tenantID, ps.repoID)
		if gerr != nil {
			h.logger.Printf("gateway: push %s: maturity state read: %v", shortHash(ps.upstream), gerr)
			return auditUnknown()
		}
		mappingCount, merr := h.tenantMappingCount(ps.tenantID)
		if merr != nil {
			h.logger.Printf("gateway: push %s: maturity mapping count: %v", shortHash(ps.upstream), merr)
			return auditUnknown()
		}
		if pushverify.Derive(state, mappingCount, h.pushTrustThreshold) == pushverify.LevelLow {
			// LOW → HOLD: capture everything review/forward needs (refspecs,
			// ref tuples, shadow OIDs, realParent, BOTH diff sides) while the
			// quarantine env is still valid, persist pending_push, and return
			// the held verdict so git natively rejects (upstream untouched).
			return h.captureHeldPush(ctx, env, clientIdentity, start, ps, shadowDir, refspecs, realParent, exportEnv)
		}
		// HIGH → transparent forward (PUSH-02): proceed to the existing tail;
		// only the terminal audit event gains the maturity Detail below.
		gatedHigh = true
	}

	// Push from shadow.git to the real upstream. pushUpstream captures + classifies
	// upstream stderr internally (MAP-05); we only ever see the fixed verdict line.
	verdict, _ := pushUpstream(ctx, shadowDir, ps.upstream, refspecs, ps.auth)

	// D-11: advance the TTL clock so a follow-up clone within the window skips the
	// redundant upstream fetch — only on a clean accept.
	if verdict.Category == "accepted" {
		ps.markFresh()
	}

	// D-15: the single terminal audit line.
	WriteAuditLine(h.logger, AuditFields{
		ReqID:    env.ReqID,
		Client:   clientIdentity,
		Upstream: ps.upstream,
		Refs:     formatRefsForAudit(env.Refs),
		Verdict:  auditVerdict(verdict),
		Duration: time.Since(start),
	})

	// Phase 16 (D-08 dual-write / D-09): in ADDITION to the unchanged
	// WriteAuditLine grep-log above (the locked audit_test.go format invariant
	// must not break), mirror this terminal push verdict to the queryable audit
	// store, fail-open. The actor is the already-loaded clientIdentity
	// (X-Forwarded-User, "unknown" fallback — D-02); recordGitEvent sanitizes it
	// (T-16-13) and is a nil-safe no-op when no store is wired. The resource is the
	// shortHash of the upstream (never the raw URL — T-16-16).
	//
	// Phase 29 (PUSH-03/D-06): a GATED transparent forward carries the maturity
	// level in the Detail JSONB; the ungated path keeps the exact pre-Phase-29
	// call (byte-identical legacy). No Result enum change, no format change.
	if gatedHigh {
		h.recordGitEventDetail(ctx, ps.tenantID, clientIdentity, "git.push",
			shortHash(ps.upstream), pushVerdictToResult(verdict), []byte(`{"maturity":"HIGH"}`))
	} else {
		h.recordGitEvent(ctx, ps.tenantID, clientIdentity, "git.push",
			shortHash(ps.upstream), pushVerdictToResult(verdict))
	}

	return pushResponse{Category: verdict.Category, Line: verdict.Line}
}

// pushVerdictToResult maps a PushVerdict to the audit-store Result for the
// git-plane push event (D-09): an "accepted" verdict is ResultOK; every other
// category ("rejected:*", "unknown") is ResultDenied. This is the store-side
// sibling of auditVerdict (which formats the stdout WriteAuditLine verdict
// field) — the two are intentionally separate so the locked stdout grep-format
// is untouched.
func pushVerdictToResult(v PushVerdict) audit.Result {
	if v.Category == "accepted" {
		return audit.ResultOK
	}
	return audit.ResultDenied
}

// quarantineEnv builds the env-var slice the fast-export stage needs to resolve
// the push-quarantined objects: GIT_OBJECT_DIRECTORY points at the quarantine
// incoming dir (the new commits) and GIT_ALTERNATE_OBJECT_DIRECTORIES points at
// the repo's permanent object store (pre-existing commits). Empty inputs yield a
// nil slice so the caller leaves the subprocess on the inherited process env.
func quarantineEnv(objectDir, altObjectDirs string) []string {
	var env []string
	if objectDir != "" {
		env = append(env, "GIT_OBJECT_DIRECTORY="+objectDir)
	}
	if altObjectDirs != "" {
		env = append(env, "GIT_ALTERNATE_OBJECT_DIRECTORIES="+altObjectDirs)
	}
	return env
}

// auditVerdict maps a PushVerdict to the audit-line verdict field: "accepted"
// stays bare; every other category is namespaced "rejected:<category>".
func auditVerdict(v PushVerdict) string {
	if v.Category == "accepted" {
		return "accepted"
	}
	return "rejected:" + v.Category
}

// formatRefspecsForIntent renders the hook refs as a multi-line "name old new"
// block written to push.intent — a postmortem aid that survives only for the
// duration of the push (it is defer-removed).
func formatRefspecsForIntent(refs []HookRefspec) string {
	var b strings.Builder
	for _, r := range refs {
		fmt.Fprintf(&b, "%s %s %s\n", r.Name, r.Old, r.New)
	}
	return b.String()
}

// auditRecordSep is the record separator joining per-ref records inside the D-15
// audit line's refs= field. It is `;` — DISTINCT from both the per-record field
// separator (`,`, inside "name,old->new") AND the outer audit-line field
// separator (` `, which delimits the key=value pairs in WriteAuditLine). A space
// record separator would have collided with the outer key=value framing (the
// refs= value would gain spaces and a naive line splitter would read the second
// ref record as a stray token outside refs=); `;` avoids both collisions and
// never appears in a ref name (refs/heads/…, refs/tags/…) or a 7-hex short OID.
const auditRecordSep = ";"

// formatRefsForAudit renders the refs as a summary for the D-15 audit line. Each
// ref renders as "name,oldShort->newShort" (the FIELD separator inside a record
// is `,`); records are joined with auditRecordSep (`;`, the RECORD separator).
// Short = first 7 hex chars; the all-zero OID renders as "0000000" (its first 7
// chars). An empty ref list yields "".
//
// WR-01: the field separator (`,`) and the record separator (`;`) are now
// DISTINCT, so a multi-ref audit line is unambiguously machine-parseable — split
// on `;` to get records, split each record on `,` to get name + old->new.
// Previously both were `,`, which made a 2-ref line indistinguishable.
func formatRefsForAudit(refs []HookRefspec) string {
	parts := make([]string, 0, len(refs))
	for _, r := range refs {
		parts = append(parts, fmt.Sprintf("%s,%s->%s", r.Name, shortOID(r.Old), shortOID(r.New)))
	}
	return strings.Join(parts, auditRecordSep)
}

// shortOID returns the first 7 chars of an object ID for the audit summary. A
// shorter-than-7 value is returned as-is (defensive; real OIDs are 40 chars).
func shortOID(oid string) string {
	if len(oid) < 7 {
		return oid
	}
	return oid[:7]
}

// fullOIDRE matches a standalone 40-hex (SHA-1) or 64-hex (SHA-256) git object
// id. The word boundaries keep it from biting into longer hex runs or
// embedded substrings; git object ids appear as discrete argv tokens / stderr
// words. Ordered 64 before 40 so a SHA-256 id is matched whole, not as its
// 40-char prefix + tail.
var fullOIDRE = regexp.MustCompile(`\b[0-9a-fA-F]{64}\b|\b[0-9a-fA-F]{40}\b`)

// sanitizeOIDs reduces every full git object id (40-hex or 64-hex) embedded in s
// to its shortOID form, so a string built from a git argv + stderr can be logged
// without leaking full SHAs into shipped operator logs (LO-02 — the same opacity
// discipline CR-06 codified for resolveShadowOld/computeRefspecs). It reuses the
// package's single shortOID helper rather than inventing a parallel shortener.
func sanitizeOIDs(s string) string {
	return fullOIDRE.ReplaceAllStringFunc(s, shortOID)
}

// StartPushSocket starts the Unix-domain-socket server the push-hook subprocess
// dials. It removes any stale socket, listens, tightens the mode to 0600
// (T-04-16: only the gateway's UID can connect), and spawns an accept loop that
// decodes each pushEnvelope, dispatches it to handler, and encodes the response
// back. A goroutine watches ctx.Done() and closes the listener to stop the loop.
//
// The returned cleanup func removes the socket file (best-effort). Plan 04-06
// calls StartPushSocket(ctx, sockPath, h.HandlePushEnvelope) at gateway startup.
//
// Decode/encode errors on a connection are non-fatal: the connection is dropped
// and the accept loop continues. The handler itself owns the audit/log
// discipline for a well-formed envelope.
func StartPushSocket(ctx context.Context, sockPath string, handler func(ctx context.Context, env pushEnvelope) pushResponse) (func(), error) {
	_ = os.Remove(sockPath) // clear a stale socket from a prior crash

	listener, err := net.Listen("unix", sockPath)
	if err != nil {
		return nil, fmt.Errorf("gateway: push socket listen: %w", err)
	}
	// T-04-16: restrict the socket to the gateway's UID.
	if err := os.Chmod(sockPath, 0600); err != nil {
		_ = listener.Close()
		return nil, fmt.Errorf("gateway: push socket chmod: %w", err)
	}

	// Stop the accept loop when the context is cancelled.
	go func() {
		<-ctx.Done()
		_ = listener.Close()
	}()

	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				// Accept fails when the listener is closed (shutdown) — exit.
				return
			}
			go handlePushConn(ctx, conn, handler)
		}
	}()

	cleanup := func() { _ = os.Remove(sockPath) }
	return cleanup, nil
}

// maxEnvelopeBytes bounds the size of a single pushEnvelope JSON read off the
// UDS (WR-04). The envelope is small and bounded: a req_id, an upstream string,
// a bounded ref list (req_id + sha + refname per ref) and two quarantine dir
// paths. 1 MiB is generous headroom over any legitimate envelope while capping a
// crafted/oversized one — an attacker who reaches the 0600 gateway-UID socket
// cannot stream an unbounded body to exhaust memory.
const maxEnvelopeBytes = 1 << 20 // 1 MiB

// envelopeDecodeTimeout bounds the time a single handlePushConn goroutine will
// wait for a complete envelope (WR-04). A wedged/slow writer cannot hold the
// goroutine — and its accept slot — open indefinitely; the deadline fires, the
// decode errors, and the connection is dropped.
const envelopeDecodeTimeout = 10 * time.Second

// handlePushConn services a single UDS connection: decode the envelope, run the
// handler, encode the response, close. Decode/encode errors drop the connection
// (non-fatal — a malformed envelope is not allowed to crash the accept loop).
//
// WR-04 (defense-in-depth on the 0600 gateway-UID socket): the decode is bounded
// in BOTH size and time. The reader is wrapped in io.LimitReader(conn,
// maxEnvelopeBytes) so an oversized body can never exhaust memory, and a
// connection deadline (envelopeDecodeTimeout) is set before Decode so a wedged or
// slow writer cannot hold the goroutine + accept slot open indefinitely. A
// LimitReader-truncated or deadline-expired decode surfaces as a normal decode
// error and takes the existing non-fatal drop path — the error-handling posture
// is unchanged.
func handlePushConn(ctx context.Context, conn net.Conn, handler func(ctx context.Context, env pushEnvelope) pushResponse) {
	defer conn.Close()
	// Bound how long we wait for a complete envelope. Best-effort: a conn type
	// without deadline support simply skips the bound (LimitReader still applies).
	_ = conn.SetDeadline(time.Now().Add(envelopeDecodeTimeout))
	var env pushEnvelope
	if err := json.NewDecoder(io.LimitReader(conn, maxEnvelopeBytes)).Decode(&env); err != nil {
		return
	}
	resp := handler(ctx, env)
	_ = json.NewEncoder(conn).Encode(resp)
}

// RunPushHook is the `lethe-gateway push-hook` subcommand entry point — the
// other half of the Mechanism A trigger. The pre-receive hook (installed by
// Plan 04-02) execs this with --socket=$LETHE_PUSH_SOCKET; git feeds the hook
// the per-ref tuples on stdin and exports GIT_DIR + LETHE_PUSH_REQ_ID in the env.
//
// It builds a pushEnvelope, dials the UDS, exchanges JSON, writes the verdict
// line to stderr (forwarded to the client as `remote: ...` by git-receive-pack),
// and returns nil iff the verdict is accepted. A non-nil return signals main.go
// to os.Exit(1), which makes git-receive-pack abort the ref update (D-04: the
// bare.git refs update natively only when the hook exits 0).
func RunPushHook(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("push-hook", flag.ContinueOnError)
	sockPath := fs.String("socket", "", "UDS path to the gateway push socket")
	if err := fs.Parse(args); err != nil {
		return fmt.Errorf("gateway: push-hook: parse args: %w", err)
	}
	if *sockPath == "" {
		return fmt.Errorf("gateway: push-hook: --socket is required")
	}

	// Derive the upstream sha from GIT_DIR. git-receive-pack sets GIT_DIR for the
	// hook to the bare.git the push targets; its parent directory name is the
	// hex(sha256(upstream)) the cache keys on (cache layout: repos/<sha>/bare.git).
	//
	// git frequently exports GIT_DIR as a RELATIVE path (commonly ".") because the
	// hook's working directory is already the bare repo. Resolve it to an absolute
	// path against the hook's cwd before deriving the sha, so the parent-dir lookup
	// is reliable regardless of whether git used an absolute or relative GIT_DIR.
	gitDir := os.Getenv("GIT_DIR")
	if gitDir == "" {
		gitDir = "."
	}
	if !filepath.IsAbs(gitDir) {
		wd, err := os.Getwd()
		if err != nil {
			return fmt.Errorf("gateway: push-hook: resolve GIT_DIR cwd: %w", err)
		}
		gitDir = filepath.Join(wd, gitDir)
	}
	parts := strings.Split(filepath.Clean(gitDir), string(filepath.Separator))
	if len(parts) < 2 {
		return fmt.Errorf("gateway: push-hook: cannot derive upstream from GIT_DIR")
	}
	upstreamSha := parts[len(parts)-2] // directory before "bare.git"

	reqID := os.Getenv("LETHE_PUSH_REQ_ID")

	// Read the per-ref tuples from stdin: "<old> <new> <refname>" per line.
	var refs []HookRefspec
	sc := bufio.NewScanner(os.Stdin)
	for sc.Scan() {
		line := strings.Fields(sc.Text())
		if len(line) == 3 {
			refs = append(refs, HookRefspec{Old: line[0], New: line[1], Name: line[2]})
		}
	}
	if err := sc.Err(); err != nil {
		return fmt.Errorf("gateway: push-hook: read stdin: %w", err)
	}

	// Capture git's push-quarantine object directories so the gateway's
	// fast-export can resolve the newly-pushed (quarantined) commits. These are
	// set by git-receive-pack in the pre-receive hook environment; they are
	// gateway-controlled paths (no client bytes), so forwarding them over the UDS
	// is safe within the trust boundary.
	env := pushEnvelope{
		ReqID:         reqID,
		UpstreamSha:   upstreamSha,
		Refs:          refs,
		ObjectDir:     os.Getenv("GIT_OBJECT_DIRECTORY"),
		AltObjectDirs: os.Getenv("GIT_ALTERNATE_OBJECT_DIRECTORIES"),
	}

	conn, err := net.Dial("unix", *sockPath)
	if err != nil {
		return fmt.Errorf("gateway: push-hook: dial socket: %w", err)
	}
	defer conn.Close()

	if err := json.NewEncoder(conn).Encode(env); err != nil {
		return fmt.Errorf("gateway: push-hook: encode envelope: %w", err)
	}
	var resp pushResponse
	if err := json.NewDecoder(conn).Decode(&resp); err != nil {
		return fmt.Errorf("gateway: push-hook: decode response: %w", err)
	}

	// Forward the fixed-vocabulary line to the client (git-receive-pack relays
	// hook stderr to the pushing client as `remote: ...`).
	if resp.Line != "" {
		fmt.Fprintln(os.Stderr, resp.Line)
	}

	if resp.Category == "accepted" {
		return nil
	}
	return fmt.Errorf("push rejected: %s", resp.Category)
}
