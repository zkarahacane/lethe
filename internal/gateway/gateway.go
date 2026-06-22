// Gateway public constructor. New is the contract Plan 03 will consume from
// cmd/lethe-gateway/main.go — its signature is locked here.
//
// Middleware chain order is mandated by D-02: forceProtocolV1 is OUTERMOST.
// Any downstream handler that observes a request MUST see Git-Protocol
// already deleted. Then requestID injects the X-Request-Id correlation
// value; then accessLog records the per-request metric line; then
// routeRequest performs D-04 routing and either fails closed (404/403)
// or delegates to the CGI dispatcher.
package gateway

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"log"
	"net/http"
	"sync"
	"time"

	"github.com/zkarahacane/lethe/internal/cache"
	"github.com/zkarahacane/lethe/internal/config"
	"github.com/zkarahacane/lethe/internal/engine"
	"github.com/zkarahacane/lethe/internal/metrics"
	"github.com/zkarahacane/lethe/internal/pushverify"
)

// ReadHandler is the gateway's HTTP-tier struct. Fields are intentionally
// unexported — operators construct it via New and consume the returned
// http.Handler.
//
// Field discipline:
//   - cache: source of the on-disk bare.git path (and Plan 01's
//     patterns.fp sentinel + refresh-on-miss).
//   - repoMap: O(1) lookup table built once at New time from cfg.Repos.
//   - gitHTTPBackendPath: absolute path to the system git-http-backend
//     binary, resolved by Plan 03's Gate D (`git --exec-path` +
//     filepath.Join).
//   - logger: backs both the access log (middleware.go) and the
//     git-http-backend stderr capture (cgi.go uses logger.Writer()).
//   - dispatchCGI: per-instance seam pointing at h.serveCGI by default;
//     tests reassign it to a spy. Per-instance (vs. package-level var)
//     keeps state isolated under concurrent -race subtests.
type ReadHandler struct {
	cache              *cache.Cache
	repoMap            map[string]config.RepoEntry
	gitHTTPBackendPath string
	logger             *log.Logger

	// dispatchCGI / dispatchPush carry the resolved per-repo upstreamAuth (Phase
	// 15). For the single-tenant repoMap path it is always the zero (public)
	// value; for a resolved (multi-tenant) token repo it carries the auth type +
	// decrypted credential the serve method forwards to the auth-carrying cache
	// Get. A zero value takes the unchanged public path.
	dispatchCGI func(w http.ResponseWriter, r *http.Request, entry config.RepoEntry, auth upstreamAuth, smartSuffix string)

	// dispatchPush is the per-instance push-dispatch seam, defaulting to
	// h.servePush (set in New). Tests reassign it to a spy to assert routing
	// without spawning git-http-backend — the same pattern as dispatchCGI.
	dispatchPush func(w http.ResponseWriter, r *http.Request, entry config.RepoEntry, auth upstreamAuth, smartSuffix string)

	// dispatchCGITenant / dispatchPushTenant are the Phase 13A tenant-scoped
	// dispatch seams, defaulting to h.serveCGITenant / h.servePushTenant (set in
	// New). They mirror dispatchCGI / dispatchPush but carry the resolved
	// tenantID (Phase 13A) and the resolved upstreamAuth (Phase 15) so the serve
	// methods can key the tenant-scoped cache AND authenticate a token-auth
	// upstream. Tests reassign them to spies to assert tenant routing without
	// spawning git-http-backend. Only used when the tenant data-path is enabled.
	dispatchCGITenant  func(w http.ResponseWriter, r *http.Request, tenantID, repoID string, entry config.RepoEntry, auth upstreamAuth, smartSuffix string)
	dispatchPushTenant func(w http.ResponseWriter, r *http.Request, tenantID, repoID string, entry config.RepoEntry, auth upstreamAuth, smartSuffix string)

	// Phase 4 push fields (Plan 04-05).
	//
	//   - remoteUserHeader: the request header carrying the client identity
	//     the reverse proxy injects (default "X-Forwarded-User"). D-13/D-14:
	//     push routes require it; an empty value is treated as missing.
	//   - pushSocketPath: the Unix-domain-socket path the pre-receive hook
	//     subprocess dials back to (LETHE_PUSH_SOCKET). Empty disables push
	//     (servePush returns 503) — the constructor leaves it empty unless
	//     WithPushSocketPath wires it (Plan 04-06 from <cacheDir>/lethe-push.sock).
	//   - upstreamSha: reverse index hex(sha256(entry.Upstream)) → entry, built
	//     once at New time. The pre-receive hook reports the upstream by its
	//     sha (derived from GIT_DIR); HandlePushEnvelope resolves it here.
	//   - pendingPushClients: req_id → client identity, populated by servePush
	//     before the CGI dispatch and consumed (load+delete) by
	//     HandlePushEnvelope so the audit line records the authenticated client
	//     without trusting the hook subprocess to carry it.
	remoteUserHeader   string
	pushSocketPath     string
	upstreamSha        map[string]config.RepoEntry
	pendingPushClients sync.Map

	// resolver is the Phase 10 multi-tenant repo resolver. When non-nil
	// (wired via WithRepoResolver), routeRequest resolves /<tenant>/<repo...>
	// against the DB-backed registry INSTEAD of the in-memory repoMap; when
	// nil (the default), routing uses the single-tenant repoMap exactly as
	// before. This keeps the new behaviour fully opt-in and backward
	// compatible.
	resolver RepoResolver

	// grants is the Phase 12 RBAC grant checker. When non-nil (wired via
	// WithGrantChecker), routeTenant authorizes the authenticated principal
	// against the resolved (tenantID, repoID) before dispatching read vs push.
	// When nil (the default), no authorization runs and routing behaves exactly
	// as the pre-RBAC gateway — both the single-tenant repoMap path and the
	// resolver-without-checker path are unchanged. This keeps RBAC fully opt-in
	// and backward compatible.
	grants GrantChecker

	// audit is the Phase 16 git-plane audit recorder. When non-nil (wired via
	// WithAuditRecorder), the clone-path hook in routeTenant and the push-path
	// hooks in push.go record a git-plane audit_events row to the queryable store
	// (alongside the unchanged WriteAuditLine stdout dual-write — D-08). The
	// recording is best-effort/fail-open (D-06): a Record error is logged and the
	// git op proceeds. When nil (the default), recordGitEvent is a no-op so the
	// single-tenant path and any build without an audit store are byte-identical.
	audit AuditRecorder

	// tenantDataPath enables the Phase 13A tenant-scoped data-path. When true
	// (wired via WithTenantData) AND a RepoResolver is set, routeTenant serves
	// clones and routes pushes through the TENANT-SCOPED cache methods
	// (GetForTenant / RunReverseForTenant) so each tenant's repo is anonymized
	// with its own engine. The cache must have been built with a RunnerProvider
	// (cache.NewWithProvider) for this to function. When false (the default),
	// routeTenant uses the shared single cache/runner exactly as the Phase
	// 10/12 path — fully opt-in and backward compatible.
	tenantDataPath bool

	// tenantRegistry retains the engine registry wired via WithTenantData. The
	// data-path uses it only through the cache's RunnerProvider; the gateway
	// keeps the reference for documentation and to validate the option at
	// construction time (a non-nil registry is what flips tenantDataPath on).
	tenantRegistry *engine.Registry

	// pendingPushTenant maps req_id → tenantPushInfo for IN-FLIGHT TENANT pushes
	// only. It is populated by the tenant-scoped push dispatch (servePushTenant)
	// and consumed (load+delete) by HandlePushEnvelope so the push deanonymizes
	// with the correct tenant engine and lands in the tenant-scoped shadow repo.
	// The single-tenant push path never touches this map, so its behaviour is
	// byte-identical.
	pendingPushTenant sync.Map

	// metrics is the observability recorder. It is ALWAYS non-nil — New defaults
	// it to metrics.Nop() so the instrumentation calls in the middleware chain
	// and the serve methods are unconditional no-ops when metrics are disabled
	// (LETHE_METRICS_ADDR unset). WithMetrics swaps in the real Prometheus
	// recorder. Holding a no-op (rather than a nil guard on the hot path) keeps
	// the disabled-metrics behaviour byte-identical and the call sites clean.
	metrics metrics.Recorder

	// readiness is the OPTIONAL /readyz checker. nil by default (WithReadiness
	// not supplied) → readyzMux is absent from the chain and /readyz routes
	// normally (existing 404). When wired, GET /readyz pings the backing store
	// under a bounded timeout (503 when degraded). Liveness (/healthz) is
	// unaffected — it stays the static 200.
	readiness ReadinessChecker

	// pushVerify is the Phase 29 maturity-gated push-verification store seam.
	// nil by default (WithPushVerification not supplied) → the maturity gate in
	// handlePush is OFF and the push path is byte-identical to the ungated
	// build. When wired, a per-repo push (tenantID + repoID both non-empty)
	// reads the push_maturity signals through it and holds LOW pushes for
	// review; a read error fails CLOSED (the gate is a security control, D-10 —
	// unlike the deliberately fail-open audit seam).
	pushVerify PushVerifyStore

	// pushTrustThreshold is the clean-approved-push count required before a
	// repo's maturity can derive HIGH (pushverify.Derive signal 3a). Set by
	// WithPushVerification; meaningless while pushVerify is nil.
	pushTrustThreshold int
}

// PushVerifyStore is the consumer-defined seam between the gateway's push path
// and the push-verification store (Phase 29). It carries exactly the methods
// the gateway uses — the maturity-signal read for the gate, the pending-push
// capture for the LOW hold, and the load/delete/counter calls ForwardHeldPush
// needs. *pushverify.Repo satisfies it structurally; ListPending is
// deliberately absent (it is an api-plane concern, not a gateway one).
//
// Declared at the CONSUMER (gateway), not the producer (pushverify store), per
// the CLAUDE.md interface convention — exactly like AuditRecorder and
// GrantChecker.
type PushVerifyStore interface {
	GetState(ctx context.Context, tenantID, repoID string) (pushverify.State, bool, error)
	InsertPending(ctx context.Context, p pushverify.PendingPush) error
	GetPending(ctx context.Context, tenantID, repoID, pushID string) (pushverify.PendingPush, bool, error)
	DeletePending(ctx context.Context, tenantID, repoID, pushID string) error
	CountPending(ctx context.Context, tenantID, repoID string) (int, error)
	RecordCleanPush(ctx context.Context, tenantID, repoID string, at time.Time) error
}

// tenantPushInfo is the server-side record threading a tenant push from the
// HTTP dispatch (servePushTenant) to the UDS-side orchestration
// (HandlePushEnvelope). The hook subprocess only knows the upstream sha + req_id;
// the (tenantID, repoID, upstream) triple is established server-side at dispatch
// time and recovered by req_id, never trusted from the hook.
//
// repoID (Phase 17) carries the per-repo dimension so the UDS-side reverse pass
// operates on the SAME per-repo bare.git that servePushTenant populated via the
// per-repo cache (RepoDirForRepo). An empty repoID preserves the pre-Phase-17
// tenant-scoped reverse path (RepoDirForTenant) for the no-routing-repoID case.
type tenantPushInfo struct {
	tenantID string
	repoID   string
	upstream string
	// auth is the resolved upstream auth (Phase 15) captured at dispatch time so
	// the UDS-side reverse-push can authenticate to the real upstream. It is
	// secret material (D-04): never logged, never written to disk. The zero value
	// is the public path.
	auth upstreamAuth
}

// Option configures optional ReadHandler behaviour. The variadic Option
// list keeps gateway.New backwards compatible: callers that pass zero
// options get the Phase 3 defaults (X-Forwarded-User identity header,
// push disabled). Plan 04-06 wires the push surface via
// WithRemoteUserHeader + WithPushSocketPath.
type Option func(*ReadHandler)

// WithRemoteUserHeader overrides the default "X-Forwarded-User" client
// identity header (D-13/D-14). Plan 04-06 sets it from
// LETHE_REMOTE_USER_HEADER.
func WithRemoteUserHeader(name string) Option {
	return func(h *ReadHandler) { h.remoteUserHeader = name }
}

// WithPushSocketPath enables the push path by setting the UDS path the
// pre-receive hook subprocess dials. An empty path (the default) leaves
// push disabled — servePush returns 503. Plan 04-06 sets it to
// <cacheDir>/lethe-push.sock.
func WithPushSocketPath(path string) Option {
	return func(h *ReadHandler) { h.pushSocketPath = path }
}

// WithRepoResolver opts the gateway into Phase 10 multi-tenant routing. When
// set, routeRequest treats the first path segment as a tenant slug and the
// remainder as the tenant-relative repo path, resolving the upstream through
// the supplied RepoResolver (DB-backed registry) instead of the in-memory
// repoMap built from repos.yaml. When NOT set, routing is unchanged — the
// single-tenant repoMap path. A nil resolver is ignored (leaves the
// single-tenant path active), so callers can pass a maybe-nil resolver
// uniformly.
func WithRepoResolver(r RepoResolver) Option {
	return func(h *ReadHandler) {
		if r != nil {
			h.resolver = r
		}
	}
}

// WithGrantChecker opts the gateway into Phase 12 RBAC enforcement on resolved
// (multi-tenant) routes. When set, routeTenant authorizes the authenticated
// principal against the resolved repository before dispatching: clone requires
// a read-or-write grant, push requires a write grant, and access is
// fail-closed at every branch. When NOT set — or set to a nil checker —
// authorization is skipped and routing behaves exactly as before. A nil
// checker is ignored so callers can pass a maybe-nil checker uniformly.
func WithGrantChecker(g GrantChecker) Option {
	return func(h *ReadHandler) {
		if g != nil {
			h.grants = g
		}
	}
}

// WithAuditRecorder opts the gateway into Phase 16 git-plane audit recording.
// When set, the clone-path hook (routeTenant) and the push-path hooks (push.go)
// record a git-plane audit_events row to the queryable store best-effort, in
// ADDITION to the unchanged WriteAuditLine stdout dual-write (D-08). The write
// is fail-open (D-06): a Record error is logged and the git op proceeds. When
// NOT set — or set to a nil recorder — recordGitEvent is a no-op and the gateway
// behaves byte-identically to the pre-Phase-16 build. A nil recorder is ignored
// so callers can pass a maybe-nil recorder uniformly (mirroring WithRepoResolver
// / WithGrantChecker).
func WithAuditRecorder(rec AuditRecorder) Option {
	return func(h *ReadHandler) {
		if rec != nil {
			h.audit = rec
		}
	}
}

// WithPushVerification opts the gateway into the Phase 29 maturity-gated
// push-side verification. When set, a per-repo push (tenant + repo routing
// resolved) derives the repo's push-trust level on read: LOW pushes are HELD
// (verdict-reject + pending_push capture) for human review, HIGH pushes flow
// transparently. threshold is the clean-approved-push count required for HIGH
// (pushverify.Derive); a non-positive value falls back to
// pushverify.DefaultCleanPushThreshold. When NOT set — or set to a nil store —
// the gate is off and the push path is byte-identical to the ungated build. A
// nil store is ignored so callers can pass a maybe-nil store uniformly
// (mirroring WithAuditRecorder).
func WithPushVerification(store PushVerifyStore, threshold int) Option {
	return func(h *ReadHandler) {
		if store != nil {
			h.pushVerify = store
			if threshold <= 0 {
				threshold = pushverify.DefaultCleanPushThreshold
			}
			h.pushTrustThreshold = threshold
		}
	}
}

// WithTenantData opts the gateway into the Phase 13A tenant-scoped data-path.
// When set together with a RepoResolver (WithRepoResolver), routeTenant serves
// clones via the tenant-scoped cache path (cache.GetForTenant) and routes
// pushes through the tenant-scoped reverse path (cache.RunReverseForTenant), so
// each tenant's bare repo is anonymized with that tenant's own engine. The cache
// passed to New MUST have been constructed with the matching RunnerProvider
// (cache.NewWithProvider over a provider built from this same registry) —
// otherwise the tenant-scoped cache methods fail closed.
//
// When NOT set — or set to a nil registry — the data-path is unchanged: a
// resolver-only gateway routes tenants through the shared single cache/runner
// exactly as the Phase 10/12 path. A nil registry is ignored so callers can pass
// a maybe-nil registry uniformly.
func WithTenantData(registry *engine.Registry) Option {
	return func(h *ReadHandler) {
		if registry != nil {
			h.tenantRegistry = registry
			h.tenantDataPath = true
		}
	}
}

// WithMetrics injects the observability recorder the gateway reports to. When
// not set — or set to a nil recorder — the gateway keeps its metrics.Nop()
// default, so every instrumentation call is a no-op and behaviour is unchanged.
// main.go passes the real metrics.Prometheus recorder only when
// LETHE_METRICS_ADDR is configured. A nil recorder is ignored so callers can
// pass a maybe-nil recorder uniformly.
func WithMetrics(rec metrics.Recorder) Option {
	return func(h *ReadHandler) {
		if rec != nil {
			h.metrics = rec
		}
	}
}

// WithReadiness wires the GET /readyz readiness probe to check the backing
// store via checker (postgres pool ping / bolt open-check). When not set — or
// set to a nil checker — /readyz is not intercepted and routes normally (the
// existing 404), so behaviour is unchanged for callers that do not opt in.
// Liveness (/healthz) is never affected. A nil checker is ignored so callers can
// pass a maybe-nil checker uniformly.
func WithReadiness(checker ReadinessChecker) Option {
	return func(h *ReadHandler) {
		if checker != nil {
			h.readiness = checker
		}
	}
}

// New constructs the gateway http.Handler with the full middleware chain
// wired, and ALSO returns the underlying *ReadHandler so callers that need
// the push surface (Plan 04-06: main.go wires the UDS push socket to
// readHandler.HandlePushEnvelope) can reach it without unwrapping the
// middleware chain by type-assertion.
//
// Returning two values (http.Handler, *ReadHandler) is the Plan 04-06
// "Option C" decision: the wrapped chain hides the *ReadHandler, so a
// type assertion on the returned http.Handler would fail. Callers that
// only need the http.Handler discard the second value with `_`.
//
// Chain order, from outermost to innermost:
//
//	healthzMux → forceProtocolV1 → requestID → accessLog → routeRequest
//
// healthzMux (D-16) is outermost so GET /healthz returns a static 200
// without touching the rest of the chain — liveness probes never appear
// in the access log.
//
// gitHTTPBackendPath must point at the system git-http-backend binary —
// Plan 03 derives it via `git --exec-path` + filepath.Join at startup
// (Gate D). New does NOT verify the path resolves to an executable;
// startup gates own that.
//
// logger MUST NOT be nil. New panics on nil logger, nil cache, nil cfg,
// or empty gitHTTPBackendPath — fail-fast at construction time, mirroring
// the engine package's "secret must not be empty" discipline.
func New(c *cache.Cache, cfg *config.Config, gitHTTPBackendPath string, logger *log.Logger, opts ...Option) (http.Handler, *ReadHandler) {
	if logger == nil {
		panic("gateway: logger must not be nil")
	}
	if c == nil {
		panic("gateway: cache must not be nil")
	}
	if cfg == nil {
		panic("gateway: cfg must not be nil")
	}
	if gitHTTPBackendPath == "" {
		panic("gateway: gitHTTPBackendPath must not be empty")
	}

	h := &ReadHandler{
		cache:              c,
		repoMap:            buildRepoMap(cfg),
		gitHTTPBackendPath: gitHTTPBackendPath,
		logger:             logger,
		// Default to the no-op recorder; WithMetrics (applied in the opts loop
		// below) swaps in the real Prometheus recorder when metrics are enabled.
		metrics: metrics.Nop(),
	}
	// Default the seam to the real method. Tests override
	// dispatchCGI directly on the *ReadHandler — they don't go
	// through New.
	h.dispatchCGI = h.serveCGI
	// Phase 4 push dispatch seam — same per-instance pattern as dispatchCGI.
	h.dispatchPush = h.servePush
	// Phase 13A tenant-scoped dispatch seams — same per-instance pattern.
	h.dispatchCGITenant = h.serveCGITenant
	h.dispatchPushTenant = h.servePushTenant

	// Phase 4 defaults applied BEFORE opts so an Option can override them.
	// remoteUserHeader defaults to the de-facto reverse-proxy header;
	// pushSocketPath stays empty (push disabled) unless WithPushSocketPath
	// wires it.
	h.remoteUserHeader = "X-Forwarded-User"
	// upstreamSha is the reverse index the pre-receive hook resolves the
	// upstream through (it only knows the sha embedded in GIT_DIR, never
	// the raw URL — keeping the upstream URL off the hook's command line).
	h.upstreamSha = make(map[string]config.RepoEntry, len(cfg.Repos.Repos))
	for _, e := range cfg.Repos.Repos {
		sum := sha256.Sum256([]byte(e.Upstream))
		h.upstreamSha[hex.EncodeToString(sum[:])] = e
	}
	for _, opt := range opts {
		opt(h)
	}

	// Chain order: healthz (D-16 outermost, bypasses access-log noise from
	// k8s liveness probes) → forceProtocolV1 (D-02, GW-05) → requestID →
	// accessLog → routeRequest. Chain is grep-friendly: literal
	// healthzMux(forceProtocolV1(requestID(accessLog(logger, ...)))) —
	// D-02 invariant verified by TestNew_ChainOrder; D-16 bypass verified
	// by TestNew_HealthzBypassesAccessLog.
	// readyzMux sits just inside healthzMux: GET /readyz (when a checker is
	// wired) bypasses forceProtocolV1/requestID/accessLog/routeRequest like
	// liveness does, so readiness probes stay out of the access log and never
	// touch routing. With no checker wired, readyzMux returns its inner handler
	// unchanged and the chain is byte-identical to before.
	chain := healthzMux(readyzMux(h.readiness, forceProtocolV1(requestID(accessLog(logger, h.metrics, http.HandlerFunc(h.routeRequest))))))
	return chain, h
}
