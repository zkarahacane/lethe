// lethe-gateway is the entry point for the Lethe anonymizing Git proxy.
//
// Phase 3 scope: wire the (config, store, engine, pipeline.Runner,
// cache.Cache, gateway.Handler) graph together at startup, plus a real
// HTTP listener with optional TLS and graceful shutdown bound to the
// existing signal context.
//
// Startup sequence (each step is a fail-fast gate):
//
//  1. LETHE_SECRET must be set (engine refuses empty secret).
//  2. git binary must be >= 2.35.0 (a general baseline for the fast-export
//     pipeline). NOTE: --signed-commits=strip actually needs git >= 2.50.0, but
//     that flag is applied CONDITIONALLY at the pipeline layer (see
//     internal/pipeline.signedCommitsSupported), so the startup floor stays at
//     2.35.0 to keep the shipped alpine 3.21 runtime (git 2.47.3) supported.
//  3. Path resolution + TTL knobs from env.
//     A. LETHE_LISTEN_ADDR must parse as a TCP address (default :8080).
//     B. LETHE_TLS_CERT + LETHE_TLS_KEY are both-or-neither; if set, files
//     must be readable.
//  4. Cache root must be writable (mode 0700).
//  5. mapping.New opens the selected backend (postgres by default per
//     Phase 02.1 CONTEXT D-02, bolt via LETHE_MAPPING_BACKEND=bolt).
//  6. global.yaml + repos.yaml + per-repo overlays must parse cleanly
//     (D-04 ambiguous foo vs foo.git rejection lives here).
//     6.5. mergePatterns(cfg) collects Global + Overlays[*] patterns,
//     sorted+deduplicated for determinism (D-05).
//  7. engine.NewWithPatterns(secret, store, merged) — DET-05 closure (D-06).
//     7.5. computePatternsFP(secret, merged) — D-07 fingerprint.
//  8. pipeline.NewRunner(eng) — satisfies cache.Runner.
//  9. cache.New(cacheDir, ttl, runner, fingerprint) — 4-arg signature
//     persists fingerprint to <MarksDir>/patterns.fp after each refresh.
//  10. Stale pipeline.lock files (>5min) reaped (crash recovery).
//     D. resolveGitHTTPBackend(ctx) — `git --exec-path` + stat git-http-backend.
//  11. gateway.New(c, cfg, gitHTTPBackendPath, logger) + http.Server with
//     WriteTimeout=0 (Pitfall 3 — large packfiles must not truncate).
//     ListenAndServeTLS when cert+key set, else ListenAndServe.
//
// Gateway blocks on the context until SIGINT/SIGTERM, then calls
// http.Server.Shutdown with a 30-second grace period (D-03).
//
// Multi-tenant / console env vars (read in main.go; internal/auth + internal/api
// stay env-free — values are passed in):
//
//   - LETHE_MULTI_TENANT — truthy enables the Postgres management plane.
//   - LETHE_AUTH_PROVIDER — the console IdentityProvider (Phase 19). "" or
//     "local-password" (default) → argon2id local-password; "oidc"/"ldap" are
//     RECOGNIZED enterprise names that FAIL STARTUP ("not built in this edition");
//     any other value is an unknown-provider startup error.
//   - LETHE_DEV_INSECURE_COOKIES — DEV-ONLY truthy opt-in that drops the Secure
//     flag from the session/CSRF cookies for local plain-HTTP development.
//     Defaults off (Secure stays on). NEVER set behind TLS.
package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/zkarahacane/lethe/internal/api"
	"github.com/zkarahacane/lethe/internal/audit"
	"github.com/zkarahacane/lethe/internal/auth"
	"github.com/zkarahacane/lethe/internal/cache"
	"github.com/zkarahacane/lethe/internal/config"
	"github.com/zkarahacane/lethe/internal/crypto"
	"github.com/zkarahacane/lethe/internal/engine"
	"github.com/zkarahacane/lethe/internal/gateway"
	"github.com/zkarahacane/lethe/internal/letheignore"
	"github.com/zkarahacane/lethe/internal/mapcfg"
	"github.com/zkarahacane/lethe/internal/mapping"
	"github.com/zkarahacane/lethe/internal/metrics"
	"github.com/zkarahacane/lethe/internal/pipeline"
	"github.com/zkarahacane/lethe/internal/pushverify"
	"github.com/zkarahacane/lethe/internal/tenancy"
)

// requireGitVersion is the git-version gate, package-level for test injection.
// Production code uses config.RequireGitVersion; tests substitute a stub.
var requireGitVersion = config.RequireGitVersion

// storeReadiness is the gateway.ReadinessChecker implementation for /readyz.
// In postgres mode pingPool is the pool's Ping (a degraded DB → error → 503); in
// bolt mode pingPool is nil and Ready always succeeds (the store is open once
// mapping.New returns). The check honors the caller's bounded context so a
// wedged DB turns the probe into a prompt 503 rather than a hung request.
type storeReadiness struct {
	pingPool func(ctx context.Context) error
}

// Ready pings the backing store. nil pingPool (bolt) → always ready.
func (s storeReadiness) Ready(ctx context.Context) error {
	if s.pingPool == nil {
		return nil
	}
	return s.pingPool(ctx)
}

// newStoreReadiness builds the readiness checker from the opened store: a
// PostgresStore pings its shared pool; any other backend (bolt) is ready as long
// as it is open. This is additive — the store handle is reused, no new
// connection or pool is created.
func newStoreReadiness(store mapping.Store) gateway.ReadinessChecker {
	if pg, ok := store.(*mapping.PostgresStore); ok {
		pool := pg.Pool()
		return storeReadiness{pingPool: pool.Ping}
	}
	return storeReadiness{pingPool: nil}
}

// gitExecPath is the `git --exec-path` resolution seam, package-level for
// test injection. Production code runs the system git binary; tests
// reassign this to a fake that returns a known directory so Gate D's
// failure path can be exercised without uninstalling git.
//
// Default contract: returns the absolute directory git would install
// supporting binaries to (e.g. /usr/libexec/git-core on Linux).
// Resolution mirrors `git-http-backend(1)`'s installation discipline.
var gitExecPath = func(ctx context.Context) (string, error) {
	out, err := exec.CommandContext(ctx, "git", "--exec-path").Output()
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

// resolveGitHTTPBackend derives the absolute path to the git-http-backend
// binary by joining the gitExecPath seam's output with the binary name
// and stat-checking the result. Gate D in run(ctx). Errors are wrapped
// at the caller with the `gateway: git-http-backend:` prefix so log
// greps stay consistent with the rest of the startup gates.
func resolveGitHTTPBackend(ctx context.Context) (string, error) {
	dir, err := gitExecPath(ctx)
	if err != nil {
		return "", fmt.Errorf("git --exec-path: %w", err)
	}
	if dir == "" {
		return "", fmt.Errorf("git --exec-path returned empty path")
	}
	p := filepath.Join(dir, "git-http-backend")
	if _, err := os.Stat(p); err != nil {
		return "", fmt.Errorf("git-http-backend not found at %s: %w", p, err)
	}
	return p, nil
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := dispatch(ctx, os.Args); err != nil {
		fmt.Fprintf(os.Stderr, "lethe-gateway: %v\n", err)
		os.Exit(1)
	}
}

// dispatch is the argv-level router extracted from main() so it is testable
// without spawning a subprocess or calling os.Exit. It recognises the
// Phase 4 push-hook subcommand (D-03 Mechanism A) BEFORE entering the full
// startup chain.
//
// Phase 4 wiring (Plan 04-06):
//   - push-hook subcommand (D-03 Mechanism A) — recognised here, before run(),
//     when args[1] == "push-hook". The bare.git/hooks/pre-receive installed by
//     Plan 04-02 execs `/proc/self/exe push-hook --socket=<sock>` which lands
//     here and forwards to gateway.RunPushHook (Plan 04-05). A non-nil return
//     becomes a non-zero process exit, which git interprets as a rejected push
//     (D-04 native pre-receive gate).
//   - all other argv → the run(ctx) startup orchestrator (the HTTP gateway).
func dispatch(ctx context.Context, args []string) error {
	if len(args) > 1 && args[1] == "push-hook" {
		if err := gateway.RunPushHook(ctx, args[2:]); err != nil {
			return fmt.Errorf("push-hook: %w", err)
		}
		return nil
	}
	return run(ctx)
}

// parsePushLockReapAge parses LETHE_PUSH_LOCK_REAP_MINUTES (D-07) into a
// staleness threshold for push.lock files. It is lenient by design — an
// empty value, a non-integer typo, or a non-positive value all fall back to
// the 5-minute default. This mirrors the existing LETHE_LOCK_REAP_MINUTES
// parse: an operator typo must NEVER trigger an unintended aggressive reap
// (threat T-04-23). Plan 04-01 owns the reaper this duration feeds.
func parsePushLockReapAge(envValue string) time.Duration {
	const def = 5 * time.Minute
	if envValue == "" {
		return def
	}
	n, err := strconv.Atoi(envValue)
	if err != nil || n <= 0 {
		return def
	}
	return time.Duration(n) * time.Minute
}

// parseRemoteUserHeader parses LETHE_REMOTE_USER_HEADER (D-13) into the
// request header name the reverse proxy injects to carry the authenticated
// client identity. An empty value falls back to the de-facto default
// "X-Forwarded-User" (lenient). Plan 04-05's requireIdentityHeader consumes
// the result via gateway.WithRemoteUserHeader.
func parseRemoteUserHeader(envValue string) string {
	if envValue == "" {
		return "X-Forwarded-User"
	}
	// Explicit opt-out sentinels disable the reverse-proxy identity-header
	// requirement (returns "") for topologies where Lethe itself authenticates the
	// client (PAT-direct, no trusted proxy injecting X-Forwarded-User) — e.g. the
	// `make demo` stack. When disabled, servePush derives the audit client identity
	// from the authenticated PAT principal instead of the header.
	switch strings.ToLower(strings.TrimSpace(envValue)) {
	case "-", "none", "off", "disabled":
		return ""
	}
	return envValue
}

// firstUpstream returns the upstream URL of the first configured repo entry,
// or "" when no repos are configured. It is the representative repo the
// custom-term guardrail pre-flight (Step 6.6) clones and scans — the
// configured term set is global, so any one real repo from the routing table
// is a sufficient sample for the F3/F5 path/package/selector checks. The
// FIRST entry is chosen for determinism (cfg.Repos.Repos is an ordered slice,
// not a map).
func firstUpstream(cfg *config.Config) string {
	if cfg == nil {
		return ""
	}
	for _, e := range cfg.Repos.Repos {
		if e.Upstream != "" {
			return e.Upstream
		}
	}
	return ""
}

// guardrailPreflightTimeout bounds the boot-time guardrail pre-flight (HI-01).
// The clone+scan is an ADVISORY check, NOT a serving gate: it must never delay
// or prevent the gateway from binding HTTP. A slow / throttled / unreachable
// upstream (the boot context is signal-only — it has no deadline of its own)
// would otherwise wedge startup indefinitely. 30s is a generous cap for a
// shallow single-branch clone of a reachable upstream; on timeout the pre-flight
// is skipped and the gateway boots with the UNFILTERED custom terms.
const guardrailPreflightTimeout = 30 * time.Second

// shortHash returns 8 hex chars of sha256(upstream) for log/error messages.
// Mirrors internal/gateway/middleware.go:shortHash and internal/cache so the
// same log discipline applies wherever an upstream URL crosses a log boundary:
// the raw upstream URL (which may embed credentials or reveal internal
// topology) MUST NOT appear in shipped logs.
func shortHash(upstream string) string {
	sum := sha256.Sum256([]byte(upstream))
	return hex.EncodeToString(sum[:4])
}

// cloneRepresentativeBare makes a read-only `git clone --bare` of upstream into
// a fresh temp dir using the same explicit-argv / no-shell discipline the
// guardrail scan uses (guardrails.go gitOutput). It returns the bare-repo dir,
// a cleanup closure that removes the temp tree, and any error. The cleanup is
// always safe to call (it is a no-op on the error path because the temp dir is
// removed before returning). A bare clone is sufficient for the guardrail
// scan, which only reads the tree + blobs via `git ls-tree` / `git show` — no
// working tree is needed.
//
// SECURITY: upstream is the operator-configured upstream URL from repos.yaml,
// passed as a single positional argv element (no shell interpolation). The
// clone is read-only; the temp bare repo is discarded after the scan.
func cloneRepresentativeBare(ctx context.Context, upstream string) (dir string, cleanup func(), err error) {
	tmp, err := os.MkdirTemp("", "lethe-guardrail-")
	if err != nil {
		return "", func() {}, fmt.Errorf("mkdir temp: %w", err)
	}
	noop := func() { _ = os.RemoveAll(tmp) }

	bare := filepath.Join(tmp, "repr.git")
	// Explicit argv, no shell. --bare gives us exactly the bare-repo shape the
	// scan walks; the upstream URL is a single positional argument.
	//
	// HI-01: --depth=1 --single-branch caps the clone to the HEAD snapshot of a
	// single branch. The guardrail scan only walks the tip tree + a handful of
	// *.go / go.mod blobs at ONE ref (F3/F4/F5 are content checks on the current
	// tree), so full history is dead weight — an unbounded `git clone --bare` of
	// the multi-GB kubernetes/kubernetes target would gate boot on a complete
	// history clone. The shallow single-branch clone gives the scan everything it
	// needs while keeping the boot pre-flight cheap.
	cmd := exec.CommandContext(ctx, "git", "clone", "--bare", "--quiet", "--depth=1", "--single-branch", upstream, bare)
	if out, cerr := cmd.CombinedOutput(); cerr != nil {
		noop()
		// Do not surface the raw git stdout/stderr (may echo the upstream URL);
		// keep the wrap opaque per the gateway log discipline.
		return "", func() {}, fmt.Errorf("git clone --bare: %w (%d bytes of output suppressed)", cerr, len(out))
	}
	return bare, noop, nil
}

// applyGuardrails runs the F3/F4/F5 custom-term pre-flight over the
// already-cloned bare repo at bareRepoDir and returns set with its CustomTerms
// replaced by the guardrail-surviving `kept` slice. This is the SINGLE seam
// both the production startup path (run, Step 6.6) and the wiring-assertion
// test (main_test.go) drive, so the test observes the exact PatternSet the
// engine is constructed from — proving the product CONSUMES the filter and the
// scan can never silently re-orphan (CR-03 / VERIFICATION truth 19).
//
// Each refusal is logged with its opaque collision signal (import path / dir /
// module — never raw blob content; T-06.1-09-03). repoModulePath is passed ""
// so the scan reads the repo's own go.mod text-level (F5). An error from the
// scan is returned verbatim for the caller to decide the fail posture.
func applyGuardrails(ctx context.Context, logger *log.Logger, bareRepoDir string, set engine.PatternSet) (engine.PatternSet, error) {
	kept, refusals, err := scanCustomTermGuardrails(ctx, logger, bareRepoDir, set.CustomTerms, "")
	if err != nil {
		return set, err
	}
	for _, r := range refusals {
		// r.Signal is opaque (import path / dir segment / external module).
		logger.Printf("gateway: guardrail %s dropped custom term %q (%s)", r.Reason, r.Term, r.Signal)
	}
	set.CustomTerms = kept
	return set, nil
}

// preflightGuardrails runs the bounded, FAIL-OPEN boot-time custom-term
// pre-flight (HI-01). It clones a shallow representative bare repo of upstream
// under a hard guardrailPreflightTimeout, scans it via applyGuardrails, and
// returns the filtered PatternSet with ok=true on success.
//
// It NEVER returns an error and NEVER blocks past the timeout: a clone failure,
// a scan failure, OR a timeout (ctx deadline) logs a single opaque WARNING
// (upstream via shortHash — never the raw URL) and returns (set, false). The
// caller treats ok=false as "proceed with the UNFILTERED terms" — the gateway
// MUST still boot and serve. This is the advisory contract: a skipped best-effort
// guardrail is strictly less harmful than a gateway that will not start.
//
// The derived timeout context is the reason boot can never hang here: the boot
// ctx is signal-only (main.go signal.NotifyContext), so context.WithTimeout is
// what guarantees cloneRepresentativeBare's exec.CommandContext is killed and
// this function returns promptly even against a wedged upstream.
func preflightGuardrails(ctx context.Context, logger *log.Logger, upstream string, set engine.PatternSet) (engine.PatternSet, bool) {
	pctx, cancel := context.WithTimeout(ctx, guardrailPreflightTimeout)
	defer cancel()

	bareDir, cleanup, cerr := cloneRepresentativeBare(pctx, upstream)
	if cerr != nil {
		// Clone failed or timed out — fail open. cloneRepresentativeBare keeps
		// its own wrap opaque (no raw git output); we add the opaque upstream.
		logger.Printf("gateway: custom-term guardrails: representative clone failed for upstream %s — proceeding with the UNFILTERED term set (guardrails skipped): %v", shortHash(upstream), cerr)
		return set, false
	}
	defer cleanup()

	filtered, gerr := applyGuardrails(pctx, logger, bareDir, set)
	if gerr != nil {
		// Scan failed or the context deadline fired mid-scan — fail open.
		logger.Printf("gateway: custom-term guardrails: scan failed for upstream %s — proceeding with the UNFILTERED term set (guardrails skipped): %v", shortHash(upstream), gerr)
		return set, false
	}
	return filtered, true
}

// multiTenant bundles the management-plane components wired only when
// LETHE_MULTI_TENANT is enabled (Milestone 2). All fields share the single
// pgx pool the mapping store already opened; none of them owns the pool.
type multiTenant struct {
	registry   *engine.Registry     // per-tenant cached anonymization engines
	provider   cache.RunnerProvider // tenant-scoped runner provider for the cache
	resolver   gateway.RepoResolver // DB-backed /<tenant>/<repo> routing
	grants     gateway.GrantChecker // RBAC grant checker (clone=read, push=write)
	tokenRepo  *tenancy.TokenRepo   // PAT auth (gateway auth.Middleware + API)
	tenantRepo *tenancy.TenantRepo  // management API + reconciler
	userRepo   *tenancy.UserRepo    // management API
	repoRepo   *tenancy.RepoRepo    // management API + routing + reconciler
	grantRepo  *tenancy.GrantRepo   // management API + RBAC
	// membershipRepo is the user_tenants membership DAL (Phase 20/21). It backs the
	// /me memberships list + the membership-checked in-app tenant switch endpoint
	// (api.Deps.Memberships, AUTH-18/AUTH-19), and is also consumed by the session
	// active-tenant + Principal resolvers below. The git proxy NEVER reads it
	// (AUTH-20: the data plane is PAT-only, pinned to the token tenant).
	membershipRepo *tenancy.MembershipRepo
	auditRepo      *audit.AuditRepo // queryable audit store (git + mgmt planes), shared pool
	// mappingSvc is the Phase-17 MappingService adapter (per-repo mapping config +
	// stats persistence via mapcfg.MapcfgRepo, plus the per-tenant bijection
	// list/reveal over the shared store view). It is injected into api.Deps.
	// MappingConfig so the seven mapping endpoints (Plan 03) serve over the real
	// store; nil-tolerant on Deps (a nil yields 503, never a panic).
	mappingSvc api.MappingService
	// suggestSvc is the intelligent mapping-suggestion adapter: it materializes an
	// ephemeral HEAD work tree from a repo's REAL upstream and exposes the tenant's
	// REAL engine + store so the management API can run inspect.Inspect server-side
	// and freeze approved suggestions into the live bijection. Injected into
	// api.Deps.Suggest; nil-tolerant on Deps (a nil yields 503, never a panic).
	suggestSvc api.SuggestService
	// ignoreStore is the per-repo "letheignore" store (repo_ignore_rules over the
	// SAME shared pool). It backs the GET/PUT /repos/{id}/letheignore endpoints AND
	// is loaded by handleSuggestMapping to feed inspect.Options.IgnoreGlobs.
	// Injected into api.Deps.Ignore; nil-tolerant on Deps (a nil yields 503 on the
	// CRUD endpoints and no globs on suggest, never a panic).
	ignoreStore api.IgnoreService
	// credKey is the derived upstream-credential key (crypto.DeriveCredentialKey
	// of LETHE_SECRET). The resolver decrypts a token repo's stored credential
	// with it at clone/push time; the management API encrypts a freshly-submitted
	// credential with the SAME key on repo create/edit. The raw master never
	// leaves main.go — only this derived key is threaded into the api Deps and the
	// resolver (D-03/T-15-28). It is secret material and is never logged.
	credKey []byte

	// --- Console session auth (Phase 19, Plan 04) ---
	//
	// sessionSvc, identityProvider, and principalResolver are the human-session
	// plane threaded into api.Deps so newServer builds auth.DualMiddleware (session
	// cookie OR PAT bearer) on the MANAGEMENT API ONLY. The git smart-HTTP proxy
	// is NOT touched — it keeps auth.Middleware(tokenRepo) (PAT/basic only), so a
	// session cookie is structurally never honored on a git endpoint.
	//
	//   - identityProvider is selected by LETHE_AUTH_PROVIDER (default
	//     local-password) over the shared *tenancy.UserRepo; enterprise names
	//     (oidc/ldap) fail startup with a precise not-built error.
	//   - sessionSvc is the SessionService over a tenancy.SessionRepo on the SAME
	//     shared pool.
	//   - principalResolver resolves a validated session's user id into (user,
	//     tenant) for the DualMiddleware session branch.
	//   - cookieCfg carries the cookie policy (Secure-on by default; the dev-only
	//     LETHE_DEV_INSECURE_COOKIES opt-in flips Secure off for local plain HTTP).
	//   - passwordLoginEnabled mirrors identityProvider.SupportsPasswordLogin() for
	//     the /settings DTO.
	//   - passwordHasher is the SAME local-password provider exposed as the
	//     api.PasswordHasher seam (Plan 05) so the invite→set-password redemption
	//     can hash an invitee's chosen password. It is non-nil only when the selected
	//     provider can hash (the local-password provider); an SSO build leaves it nil
	//     and a supplied password is rejected cleanly.
	sessionSvc           *auth.SessionService
	identityProvider     auth.IdentityProvider
	principalResolver    auth.PrincipalResolver
	cookieCfg            auth.CookieConfig
	passwordLoginEnabled bool
	passwordHasher       api.PasswordHasher
	// inviteRepo is the atomic invite-redeem seam (WR-01): set hash + activate +
	// burn token in one transaction over the SAME shared pool.
	inviteRepo *tenancy.InviteRepo

	// --- Push verification (Phase 29: PUSH-01/02/03 + API-01) ---
	//
	// pushVerifyRepo is the push-verification store (push_maturity signals +
	// pending_push held captures, migration 0010) over the SAME shared pool. It
	// is threaded to BOTH the gateway maturity gate (WithPushVerification) and
	// the api PushVerificationService adapter.
	pushVerifyRepo *pushverify.Repo
	// pushTrustThreshold is the clean-approved-push count HIGH requires
	// (pushverify.Derive signal 3a), parsed ONCE at boot and threaded to BOTH
	// the gateway option and the api adapter — one source of truth.
	pushTrustThreshold int
}

// sessionPrincipalResolver adapts the management-plane *tenancy.UserRepo +
// *tenancy.TenantRepo + *tenancy.MembershipRepo into auth.PrincipalResolver: it
// resolves a validated session's user id + ACTIVE tenant into the
// (user, active tenant, per-membership role) the DualMiddleware session branch
// builds a Principal from (AUTH-17). Keeping it here (in main.go, the wiring
// owner) means internal/auth never imports tenancy concretely for the lookup —
// it depends only on the PrincipalResolver seam.
type sessionPrincipalResolver struct {
	users       *tenancy.UserRepo
	tenants     *tenancy.TenantRepo
	memberships *tenancy.MembershipRepo
}

// ResolveActiveTenant resolves the active-tenant Principal, FAIL-CLOSED
// (T-21-04-ORPHAN). It loads the user, verifies the membership for the requested
// active tenant via GetRole; if that membership is gone (revoked mid-session) it
// falls back to the user's default tenant and re-checks GetRole there. When no
// live membership remains it returns found == false so the middleware emits the
// uniform 401 — never a 500. A genuine backend error is returned as-is (the
// middleware maps it to the SAME uniform 401, no oracle).
func (r sessionPrincipalResolver) ResolveActiveTenant(ctx context.Context, userID, activeTenantID string) (*tenancy.User, *tenancy.Tenant, string, bool, error) {
	u, found, err := r.users.GetByID(ctx, userID)
	if err != nil {
		return nil, nil, "", false, err
	}
	if !found {
		return nil, nil, "", false, nil
	}

	// resolve returns (tenant, role, ok) for a tenant the user is STILL a member of.
	resolve := func(tenantID string) (*tenancy.Tenant, string, bool, error) {
		if tenantID == "" {
			return nil, "", false, nil
		}
		role, member, gerr := r.memberships.GetRole(ctx, userID, tenantID)
		if gerr != nil {
			return nil, "", false, gerr
		}
		if !member {
			return nil, "", false, nil
		}
		t, tfound, terr := r.tenants.GetByID(ctx, tenantID)
		if terr != nil {
			return nil, "", false, terr
		}
		if !tfound {
			return nil, "", false, nil
		}
		return t, role, true, nil
	}

	// Prefer the session's active tenant.
	if t, role, ok, rerr := resolve(activeTenantID); rerr != nil {
		return nil, nil, "", false, rerr
	} else if ok {
		return u, t, role, true, nil
	}

	// Orphaned active tenant: fall back to the user's default tenant when still a
	// member there. Skip if the default IS the active tenant we just rejected.
	if u.DefaultTenantID != "" && u.DefaultTenantID != activeTenantID {
		if t, role, ok, rerr := resolve(u.DefaultTenantID); rerr != nil {
			return nil, nil, "", false, rerr
		} else if ok {
			return u, t, role, true, nil
		}
	}

	// No live membership for either the active or the default tenant: fail closed.
	return nil, nil, "", false, nil
}

// sessionActiveTenantResolver adapts the management-plane repos into the
// auth.ActiveTenantResolver seam the SessionService uses at ISSUE time (AUTH-17):
// DefaultTenant reads User.DefaultTenantID, ListTenantsForUser delegates to the
// MembershipRepo. Issue uses these to pick the session's active tenant
// (default -> sole membership -> ErrNoMembership).
type sessionActiveTenantResolver struct {
	users       *tenancy.UserRepo
	memberships *tenancy.MembershipRepo
}

func (r sessionActiveTenantResolver) DefaultTenant(ctx context.Context, userID string) (string, error) {
	u, found, err := r.users.GetByID(ctx, userID)
	if err != nil {
		return "", err
	}
	if !found {
		return "", nil
	}
	return u.DefaultTenantID, nil
}

func (r sessionActiveTenantResolver) ListTenantsForUser(ctx context.Context, userID string) ([]tenancy.TenantMembership, error) {
	return r.memberships.ListTenantsForUser(ctx, userID)
}

// passwordHasherFromProvider exposes the selected IdentityProvider as the
// api.PasswordHasher seam IFF it can hash a password — i.e. it is the
// local-password provider (which has Hash(string) (string, error)). The invite→
// set-password redemption (Plan 05) uses this to hash an invitee's chosen
// password with the SAME provider the gateway authenticates with. A future SSO
// provider does not satisfy the Hash method, so this returns nil and the
// invite-accept handler rejects a supplied password cleanly. There is NO
// self-serve password-reset path — reset is admin-only (CLI / re-invite).
func passwordHasherFromProvider(p auth.IdentityProvider) api.PasswordHasher {
	if h, ok := p.(api.PasswordHasher); ok {
		return h
	}
	return nil
}

// buildMultiTenant assembles the Milestone 2 management plane when
// LETHE_MULTI_TENANT is set to a truthy value; otherwise it returns (nil, nil)
// and the gateway runs the unchanged single-tenant path.
//
// Multi-tenant mode REQUIRES the Postgres mapping backend: it is the only store
// that exposes the shared pool the management repos build on and the per-tenant
// store views (PostgresStore.ForTenant) the engine Registry needs. We fail fast
// with a clear message if multi-tenant is requested over the bolt escape hatch.
//
// Wiring (all over ONE shared pool):
//   - tenancy.New*Repo(pool) — management-plane data access.
//   - engine.NewRegistry(master, patterns, tid -> pgStore.ForTenant(tid)) —
//     per-tenant engines bound to per-tenant HKDF secrets + tenant-scoped stores.
//   - gateway.NewRegistryRunnerProvider(registry, fingerprintFor) — the cache
//     runner provider; fingerprintFor derives the tenant secret and reuses the
//     existing computePatternsFP so a tenant's cache invalidates on secret/
//     pattern change.
//   - gateway.NewDBRepoResolver(tenantRepo, repoRepo) — /<tenant>/<repo> routing.
//   - optional GitOps reconcile of tenants.yaml -> DB at boot (LETHE_TENANTS_FILE).
func buildMultiTenant(ctx context.Context, store mapping.Store, master []byte, patterns engine.PatternSet, cacheDir string, logger *log.Logger) (*multiTenant, error) {
	if !multiTenantEnabled(os.Getenv("LETHE_MULTI_TENANT")) {
		return nil, nil
	}

	pgStore, ok := store.(*mapping.PostgresStore)
	if !ok {
		return nil, fmt.Errorf("LETHE_MULTI_TENANT requires the postgres mapping backend (LETHE_MAPPING_BACKEND=postgres); the bolt backend is single-tenant only")
	}
	pool := pgStore.Pool()

	// Per-tenant engine registry: newStore returns a tenant-scoped view over the
	// shared pool. ForTenant never returns nil for a non-empty tenant id; guard
	// anyway so a future empty-tenant bug fails closed rather than binding to "".
	registry, err := engine.NewRegistry(master, patterns, func(tenantID string) (engine.Store, error) {
		view := pgStore.ForTenant(tenantID)
		if view == nil {
			return nil, fmt.Errorf("empty tenant id")
		}
		return view, nil
	})
	if err != nil {
		return nil, fmt.Errorf("engine registry: %w", err)
	}

	// storeFor is the per-tenant store factory the fingerprint closures use to fold
	// the store-content tag into the cache fingerprint (Phase 26 Plan 02, Task 1).
	// It is the SAME tenant-scoped view the suggest adapter and the runner provider
	// read (pgStore.ForTenant) — so the tag the fingerprint hashes is computed over
	// the EXACT table a clone applies and a freeze writes to (FRONT 1). The store
	// stays server-side; the tag is a one-way hash, so nothing about WHERE the
	// mapping lives changes.
	storeFor := func(tenantID string) engine.Store { return pgStore.ForTenant(tenantID) }

	// storeTagFor reads the per-tenant store and computes its deterministic,
	// order-independent content tag. A List error fails CLOSED (returns the wrapped
	// error) so the fingerprint closure below also fails closed — the cache Get must
	// never serve a stale anonymized mirror when it cannot verify the table tag
	// (T-26.2-05). An empty/absent table yields the fixed emptyStoreTag (backward
	// compat: today's fingerprint byte-for-byte).
	storeTagFor := func(tenantID string) (string, error) {
		st := storeFor(tenantID)
		if st == nil {
			return "", fmt.Errorf("empty tenant id")
		}
		entries, lerr := st.List()
		if lerr != nil {
			return "", fmt.Errorf("store tag for tenant: %w", lerr)
		}
		return computeStoreTag(entries), nil
	}

	// Per-tenant fingerprint: derive the tenant secret, read the tenant store
	// content tag, and fold BOTH into the same pattern fingerprint the single-tenant
	// path uses, so a tenant's bare-repo cache invalidates when its derived secret,
	// the merged pattern set, OR the frozen mapping table changes (a freeze rotates
	// the store tag → rotates the fingerprint → the next clone rebuilds, FRONT 1).
	fingerprintFor := func(tenantID string) (string, error) {
		sec, derr := engine.DeriveTenantSecret(master, tenantID)
		if derr != nil {
			return "", derr
		}
		tag, terr := storeTagFor(tenantID)
		if terr != nil {
			return "", terr
		}
		return computeFingerprint(sec, patterns, tag), nil
	}

	// Phase 17 (D-03/D-06): the per-repo mapping-config store + resolver over the
	// SAME shared pool. mapcfgRepo persists per-repo / org-default config + the
	// per-repo substitution stats; resolveRepoPatternSet resolves a repo's EFFECTIVE
	// PatternSet (repo override → org default → engine defaults → the global merged
	// `patterns` the gateway already folds) so the per-repo engine and the per-repo
	// fingerprint agree on a single conversion point (ResolvedConfig.PatternSet()).
	mapcfgRepo := mapcfg.NewMapcfgRepo(pool)

	// resolveRepoPatternSet computes a repo's effective engine.PatternSet by folding
	// the resolved per-repo/org-default config (DisabledCategories + the additive
	// allowlist/TLD/namespace extensions) ON TOP of the gateway's global merged
	// `patterns`. A repo with no override row resolves to a config whose only
	// effect is the global `patterns` — i.e. the SAME PatternSet the tenant default
	// uses (Alt B byte-identical / same fingerprint). The DB reads are bounded by
	// mapcfg's own opTimeout; ctx is a fresh background ctx since the closures the
	// provider calls carry none.
	resolveRepoPatternSet := func(tenantID, repoID string) (engine.PatternSet, error) {
		ctx := context.Background()
		repoRow, _, rerr := mapcfgRepo.GetConfig(ctx, tenantID, &repoID)
		if rerr != nil {
			return engine.PatternSet{}, fmt.Errorf("resolve repo config: %w", rerr)
		}
		orgRow, _, oerr := mapcfgRepo.GetConfig(ctx, tenantID, nil)
		if oerr != nil {
			return engine.PatternSet{}, fmt.Errorf("resolve org-default config: %w", oerr)
		}
		resolved := mapcfg.Resolve(repoRow, orgRow).PatternSet()
		// Fold the gateway's global merged patterns under the per-repo additions so
		// the per-repo engine keeps every operator-configured global extension AND a
		// no-override repo is byte-identical to the tenant default. DisabledCategories
		// and the per-repo additive lists come from the resolved config; the global
		// lists come from `patterns`.
		return mergeRepoPatternSet(patterns, resolved), nil
	}

	// patternsForRepo + fingerprintForRepo are the two per-repo closures the
	// provider injects (D-04): the engine PatternSet and the config-folded
	// fingerprint, both derived from the SAME resolveRepoPatternSet so they never
	// diverge. A toggle change rotates the fingerprint (computePatternsFP folds
	// DisabledCategories), so the existing sentinel-mismatch invalidation
	// re-anonymizes on the next clone (SC#2).
	patternsForRepo := func(tenantID, repoID string) (engine.PatternSet, error) {
		return resolveRepoPatternSet(tenantID, repoID)
	}
	fingerprintForRepo := func(tenantID, repoID string) (string, error) {
		set, perr := resolveRepoPatternSet(tenantID, repoID)
		if perr != nil {
			return "", perr
		}
		sec, derr := engine.DeriveTenantSecret(master, tenantID)
		if derr != nil {
			return "", derr
		}
		// Fold the per-tenant store-content tag (Phase 26 Plan 02, Task 1). The
		// bijection store is per-TENANT (no repo dimension, D-06), so every repo in a
		// tenant folds the SAME tag — which is exactly right: a freeze writes into the
		// tenant store, so EVERY repo's fingerprint rotates and every repo's next clone
		// rebuilds from the new table (FRONT 1). A List error fails the fingerprint
		// closed (T-26.2-05) so the cache Get never serves a stale mirror.
		tag, terr := storeTagFor(tenantID)
		if terr != nil {
			return "", terr
		}
		return computeFingerprint(sec, set, tag), nil
	}

	// statsSinkForRepo yields the per-(tenant,repo) stats sink the per-repo counting
	// runner reports its once-per-op substitution delta to (D-06). It upserts
	// mapping_stats transactionally via MapcfgRepo.UpsertStats; the returned error is
	// swallowed by the runner (fail-open) so a stats-write failure never aborts the
	// git op (T-17-04). The bijection store is NEVER COUNT(*)'d — this counting
	// wrapper is the sole stats source.
	statsSinkForRepo := func(tenantID, repoID string) pipeline.StatsSink {
		return func(total int64, counts map[string]int64) error {
			return mapcfgRepo.UpsertStats(context.Background(), tenantID, repoID, mapcfg.Stats{
				Total:  total,
				Counts: counts,
			})
		}
	}

	provider, err := gateway.NewRegistryRunnerProviderWithStats(
		registry, fingerprintFor, patternsForRepo, fingerprintForRepo, statsSinkForRepo,
	)
	if err != nil {
		_ = registry.Close()
		return nil, fmt.Errorf("runner provider: %w", err)
	}

	// The MappingService adapter the management API (Plan 03) consumes: config/stats
	// over mapcfgRepo + the per-tenant bijection list/reveal over the shared store
	// view (pgStore.ForTenant). Injected into api.Deps.MappingConfig below.
	mappingSvc := newMappingServiceAdapter(mapcfgRepo, pgStore)

	tenantRepo := tenancy.NewTenantRepo(pool)
	userRepo := tenancy.NewUserRepo(pool)
	tokenRepo := tenancy.NewTokenRepo(pool)
	repoRepo := tenancy.NewRepoRepo(pool)
	grantRepo := tenancy.NewGrantRepo(pool)
	// Phase 20/21: the membership repo over the SAME shared pool (migration 0009
	// created user_tenants). The session active-tenant resolver (issue side) and
	// the active-tenant Principal resolver (middleware side) both read it.
	membershipRepo := tenancy.NewMembershipRepo(pool)
	// Phase 16: the queryable audit store over the SAME shared pool — no new
	// connection. Both the gateway (git-plane hooks via WithAuditRecorder) and the
	// management API (mgmt-plane hooks via api.Deps.Audit) record through this one
	// store; migration 0005 created audit_events (run by db.Migrate against pool).
	auditRepo := audit.NewAuditRepo(pool)

	// Phase 18: the per-repo letheignore store over the SAME shared pool — no new
	// connection. It backs the GET/PUT /repos/{id}/letheignore endpoints and is
	// loaded by the suggest handler to feed inspect.Options.IgnoreGlobs; migration
	// 0007 created repo_ignore_rules (run by db.Migrate against pool).
	ignoreStore := letheignore.NewStore(pool)

	// Phase 29: the push-verification store over the SAME shared pool — no new
	// connection. It persists the push_maturity signals + the pending_push held
	// captures (migration 0010, run by db.Migrate against pool) and is consumed
	// by BOTH the gateway maturity gate (WithPushVerification) and the api
	// PushVerificationService adapter below.
	pushVerifyRepo := pushverify.NewRepo(pool)
	// Read the clean-push threshold ONCE — LETHE_PUSH_TRUST_THRESHOLD (the
	// pushverify.ThresholdEnvVar name; the env read lives here in main.go, the
	// package is env-free). This single parsed value is threaded to BOTH the
	// gateway option and the api adapter so Derive runs with one source of
	// truth. Unset/invalid falls back to pushverify.DefaultCleanPushThreshold —
	// logged, never fatal.
	pushTrustThreshold := pushTrustThresholdFromEnv(os.Getenv(pushverify.ThresholdEnvVar), logger)

	// Derive the gateway's upstream-credential key from the SAME master secret
	// (D-03: HKDF, no new operator env var). The resolver decrypts a token
	// repo's stored credential with this key at clone/push time; the key is
	// secret material and is never logged.
	credKey, err := crypto.DeriveCredentialKey(master)
	if err != nil {
		_ = registry.Close()
		return nil, fmt.Errorf("gateway: derive upstream-credential key: %w", err)
	}

	// Phase 19 (Plan 04): the console human-session plane, threaded into the
	// MANAGEMENT api.Deps ONLY (the git proxy is left PAT/basic — see the wiring
	// comment at the auth.Middleware(tokenRepo) site).
	//
	// Select the IdentityProvider from LETHE_AUTH_PROVIDER (default "" ->
	// local-password) over the shared userRepo. A recognized-but-unbuilt enterprise
	// name (oidc/ldap) FAILS STARTUP with a precise wrapped error — a fatal boot
	// gate, mirroring the LETHE_SECRET / LETHE_LISTEN_ADDR gates — rather than
	// silently falling back to local-password (a security surprise).
	// AUTH-16: authentication is now a GLOBAL identity lookup by email. The
	// local-password provider's CredentialVerifier resolves an email to a single
	// users row via UserRepo.GetByEmailGlobal (safe per the phase-20 0009 collision
	// guard), so we wrap the tenant-scoped userRepo in the global adapter. The
	// tenant-scoped UserRepo.GetByEmail stays for the PAT/legacy/member paths.
	identityProvider, err := auth.ProviderFromConfig(os.Getenv("LETHE_AUTH_PROVIDER"), auth.NewGlobalCredentialVerifier(userRepo), auth.DefaultArgon2Params())
	if err != nil {
		_ = registry.Close()
		return nil, fmt.Errorf("gateway: auth provider: %w", err)
	}

	// The SessionService over a tenancy.SessionRepo on the SAME shared pool
	// (migration 0008 created the sessions table). Default TTLs (30m idle / 12h
	// absolute). The cookie policy is Secure-on by default; the DEV-ONLY
	// LETHE_DEV_INSECURE_COOKIES opt-in flips Secure off so cookies work over plain
	// HTTP on localhost — NEVER set it behind TLS. The env read stays here in
	// main.go; internal/auth is env-free (the flag is passed in, like credKey).
	sessionRepo := tenancy.NewSessionRepo(pool)
	// AUTH-17: the SessionService resolves the session's ACTIVE tenant at issuance
	// from the user's default tenant + memberships (default -> sole membership ->
	// ErrNoMembership). Wiring the resolver makes Issue ignore its tenant arg and
	// fail closed for a user with no membership.
	sessionSvc := auth.NewSessionService(sessionRepo,
		auth.WithActiveTenantResolver(sessionActiveTenantResolver{users: userRepo, memberships: membershipRepo}))
	cookieCfg := auth.CookieConfig{InsecureCookies: devInsecureCookiesEnabled(os.Getenv("LETHE_DEV_INSECURE_COOKIES"))}
	// AUTH-17: the active-tenant Principal resolver — resolves (userID, activeTenant)
	// to (user, tenant, per-membership role) and fails closed on an orphaned active
	// tenant (fall back to default, else reject). p.User.Role becomes the membership
	// role so requireAdmin + the ~30 p.Tenant.ID handlers stay unchanged.
	principalResolver := sessionPrincipalResolver{users: userRepo, tenants: tenantRepo, memberships: membershipRepo}
	// WR-01: the atomic invite-redeem repo over the SAME shared pool (set hash +
	// activate + burn token in one transaction).
	inviteRepo := tenancy.NewInviteRepo(pool)

	// The intelligent mapping-suggestion adapter the management API consumes: it
	// materializes an ephemeral HEAD work tree from a repo's REAL upstream (a private
	// bare mirror under the cache tmp root) and exposes the tenant's REAL engine +
	// store (via the SAME registry + per-tenant store view the runtime gateway uses),
	// so inspect.Inspect mints gateway-identical fakes and inspect.Freeze writes to
	// the live bijection. resolveRepoPatternSet + the pgStore.ForTenant view are the
	// SAME resolution/store the runner provider and mapping adapter already use.
	suggestSvc, err := newSuggestServiceAdapter(
		registry,
		resolveRepoPatternSet,
		func(tenantID string) engine.Store { return pgStore.ForTenant(tenantID) },
		credKey,
		cacheDir,
	)
	if err != nil {
		_ = registry.Close()
		return nil, fmt.Errorf("gateway: suggest adapter: %w", err)
	}

	mt := &multiTenant{
		registry:       registry,
		provider:       provider,
		resolver:       gateway.NewDBRepoResolver(tenantRepo, repoRepo, credKey),
		grants:         grantRepo,
		tokenRepo:      tokenRepo,
		tenantRepo:     tenantRepo,
		userRepo:       userRepo,
		repoRepo:       repoRepo,
		grantRepo:      grantRepo,
		membershipRepo: membershipRepo,
		auditRepo:      auditRepo,
		mappingSvc:     mappingSvc,
		suggestSvc:     suggestSvc,
		ignoreStore:    ignoreStore,
		credKey:        credKey,
		// Phase 19 (Plan 04): the human-session plane (management API only).
		sessionSvc:           sessionSvc,
		identityProvider:     identityProvider,
		principalResolver:    principalResolver,
		cookieCfg:            cookieCfg,
		passwordLoginEnabled: identityProvider.SupportsPasswordLogin(),
		// Phase 19 (Plan 05): expose the provider as the api.PasswordHasher seam for
		// the invite→set-password redemption, but ONLY when the selected provider can
		// hash (the local-password provider). A future SSO provider does not satisfy
		// the Hash method, so passwordHasher stays nil and a supplied password is
		// rejected cleanly by the invite-accept handler.
		passwordHasher: passwordHasherFromProvider(identityProvider),
		// Phase 19 (WR-01): atomic invite redeem over the shared pool.
		inviteRepo: inviteRepo,
		// Phase 29: push-verification store + the single parsed threshold.
		pushVerifyRepo:     pushVerifyRepo,
		pushTrustThreshold: pushTrustThreshold,
	}

	// Optional GitOps reconcile at boot: if LETHE_TENANTS_FILE points at a
	// tenants.yaml, declaratively drive the DB registry toward it (idempotent).
	// LETHE_TENANTS_PRUNE=1 opts into deleting declared-tenant repos absent from
	// the document. A reconcile failure is fatal (the declared routing table is a
	// startup contract) — fail fast rather than serve a stale/partial registry.
	if tf := os.Getenv("LETHE_TENANTS_FILE"); tf != "" {
		declared, lerr := config.LoadTenantsConfig(tf)
		if lerr != nil {
			_ = registry.Close()
			return nil, fmt.Errorf("load tenants file: %w", lerr)
		}
		res, rerr := config.Reconcile(ctx, pool, tenantRepo, repoRepo, declared,
			config.ReconcileOptions{Prune: os.Getenv("LETHE_TENANTS_PRUNE") == "1"})
		if rerr != nil {
			_ = registry.Close()
			return nil, fmt.Errorf("reconcile tenants: %w", rerr)
		}
		logger.Printf("gateway: GitOps reconcile: tenants(+%d =%d) repos(+%d ~%d =%d -%d)",
			res.TenantsCreated, res.TenantsUnchanged,
			res.ReposCreated, res.ReposUpdated, res.ReposUnchanged, res.ReposPruned)
	}

	logger.Printf("gateway: multi-tenant mode enabled (postgres management plane)")
	return mt, nil
}

// multiTenantEnabled parses LETHE_MULTI_TENANT. Truthy values (1/true/yes/on,
// case-insensitive) enable the management plane; everything else (incl. empty)
// leaves the single-tenant path active.
func multiTenantEnabled(v string) bool {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "1", "true", "yes", "on":
		return true
	default:
		return false
	}
}

// multiTenantSelfProvisionEnabled parses LETHE_ALLOW_SELF_PROVISION. Truthy
// values (1/true/yes/on, case-insensitive) allow the tenant lifecycle endpoints
// (POST/DELETE /api/v1/tenants) for tenant-admins; everything else (incl. empty)
// keeps tenant lifecycle off the API, steering operators to the lethe-admin CLI
// or the GitOps reconciler. Defaults off (fail-closed). Same truthy grammar as
// multiTenantEnabled.
func multiTenantSelfProvisionEnabled(v string) bool {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "1", "true", "yes", "on":
		return true
	default:
		return false
	}
}

// pushTrustThresholdFromEnv parses the clean-push threshold override (the
// pushverify.ThresholdEnvVar variable, read once in buildMultiTenant). An
// unset, non-integer, or non-positive value falls back to
// pushverify.DefaultCleanPushThreshold — logged, never fatal: a misconfigured
// threshold must not take the gateway down, and the default is the
// conservative shipped value.
func pushTrustThresholdFromEnv(raw string, logger *log.Logger) int {
	if strings.TrimSpace(raw) == "" {
		return pushverify.DefaultCleanPushThreshold
	}
	n, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil || n <= 0 {
		logger.Printf("gateway: invalid %s=%q — falling back to the default clean-push threshold %d",
			pushverify.ThresholdEnvVar, raw, pushverify.DefaultCleanPushThreshold)
		return pushverify.DefaultCleanPushThreshold
	}
	return n
}

// pushVerificationAdapter satisfies api.PushVerificationService (Phase 29:
// PUSH-01/02/03 + API-01) — the concrete seam between the management REST
// surface and the gateway's held-push plumbing, mirroring
// newMappingInvalidatorAdapter. It composes:
//
//   - the pushverify store (signals + pending rows over the shared pool),
//   - the gateway ReadHandler (ForwardHeldPush / RejectHeldPush replay seam),
//   - the per-tenant engine registry (the mapping count Derive needs),
//   - the repoRepo + credKey pair (FRESH upstream+auth resolution at call
//     time — the NewDBRepoResolver decryption path),
//   - the SINGLE parsed clean-push threshold the gateway gate also uses.
//
// D-04 ownership: the per-repo push lock and the decrypted upstream
// credential live gateway/main-side — the api package never imports gateway
// and never sees a credential; it only calls this interface.
type pushVerificationAdapter struct {
	store       *pushverify.Repo
	readHandler *gateway.ReadHandler
	registry    *engine.Registry
	repoRepo    *tenancy.RepoRepo
	credKey     []byte
	threshold   int
}

func newPushVerificationAdapter(
	store *pushverify.Repo,
	readHandler *gateway.ReadHandler,
	registry *engine.Registry,
	repoRepo *tenancy.RepoRepo,
	credKey []byte,
	threshold int,
) *pushVerificationAdapter {
	return &pushVerificationAdapter{
		store:       store,
		readHandler: readHandler,
		registry:    registry,
		repoRepo:    repoRepo,
		credKey:     credKey,
		threshold:   threshold,
	}
}

// Maturity derives the repo's CURRENT LOW/HIGH level: persisted signals (a
// miss is the zero State → LOW) + the live per-tenant mapping count + the SAME
// threshold the gateway's push gate runs Derive with (one source of truth).
func (a *pushVerificationAdapter) Maturity(ctx context.Context, tenantID, repoID string) (pushverify.Level, error) {
	state, _, err := a.store.GetState(ctx, tenantID, repoID)
	if err != nil {
		return "", fmt.Errorf("push verification adapter: state: %w", err)
	}
	st, err := a.registry.StoreFor(tenantID)
	if err != nil {
		return "", fmt.Errorf("push verification adapter: tenant store: %w", err)
	}
	entries, err := st.List()
	if err != nil {
		return "", fmt.Errorf("push verification adapter: mapping count: %w", err)
	}
	return pushverify.Derive(state, len(entries), a.threshold), nil
}

// ListPending delegates to the store (oldest-first review-queue order).
func (a *pushVerificationAdapter) ListPending(ctx context.Context, tenantID, repoID string) ([]pushverify.PendingPush, error) {
	return a.store.ListPending(ctx, tenantID, repoID)
}

// Approve resolves the upstream + auth FRESH (rotation-safe — pending_push
// stores neither) and replays the held push out-of-band through the gateway.
// pushverify sentinels pass through errors.Is-matchable (the api layer maps
// them to 404/409/502/503).
func (a *pushVerificationAdapter) Approve(ctx context.Context, tenantID, repoID, pushID string) error {
	upstream, authType, credential, err := a.resolveUpstreamAuth(ctx, tenantID, repoID)
	if err != nil {
		return err
	}
	_, err = a.readHandler.ForwardHeldPush(ctx, tenantID, repoID, upstream, authType, credential, pushID)
	return err
}

// Reject discards the held push (unpin + delete row, NO upstream contact by
// construction inside RejectHeldPush — the upstream is only the cache-key
// coordinate of the shadow tree).
func (a *pushVerificationAdapter) Reject(ctx context.Context, tenantID, repoID, pushID string) error {
	upstream, _, _, err := a.resolveUpstreamAuth(ctx, tenantID, repoID)
	if err != nil {
		return err
	}
	return a.readHandler.RejectHeldPush(ctx, tenantID, repoID, upstream, pushID)
}

// RecordFreeze stamps last_freeze_at (D-01 signal 1) at the api freeze
// chokepoint.
func (a *pushVerificationAdapter) RecordFreeze(ctx context.Context, tenantID, repoID string) error {
	return a.store.RecordFreeze(ctx, tenantID, repoID, time.Now().UTC())
}

// MarkRoundtripVerified stamps roundtrip_verified_at (D-01 signal 2) after the
// api-side freeze-time byte-identity proof.
func (a *pushVerificationAdapter) MarkRoundtripVerified(ctx context.Context, tenantID, repoID string) error {
	return a.store.MarkRoundtripVerified(ctx, tenantID, repoID, time.Now().UTC())
}

// resolveUpstreamAuth resolves (tenantID, repoID) to the repo's upstream URL +
// auth FRESH at call time — the SAME repoRepo lookup + credKey decryption path
// NewDBRepoResolver uses (D-04: never persisted, rotation between hold and
// approval is harmless). The tenant guard re-asserts repo ownership
// (defense-in-depth, the mappingInvalidatorAdapter precedent): a missing or
// cross-tenant repo maps to pushverify.ErrNotFound so the api answers the same
// indistinguishable 404 it uses for a missing pending row. The decrypted
// credential is secret material: never logged, never persisted — it travels
// only into ForwardHeldPush's transient push invocation.
func (a *pushVerificationAdapter) resolveUpstreamAuth(ctx context.Context, tenantID, repoID string) (upstream, authType string, credential []byte, err error) {
	repo, ok, err := a.repoRepo.GetByID(ctx, repoID)
	if err != nil {
		return "", "", nil, fmt.Errorf("push verification adapter: resolve repo: %w", err)
	}
	if !ok || repo.TenantID != tenantID {
		return "", "", nil, fmt.Errorf("push verification adapter: repo %q not in tenant: %w", repoID, pushverify.ErrNotFound)
	}
	if repo.UpstreamAuthType == string(tenancy.UpstreamAuthToken) && len(repo.UpstreamCredential) > 0 {
		plain, derr := crypto.Decrypt(a.credKey, repo.UpstreamCredential)
		if derr != nil {
			// The error names only the repo identity — never the credential bytes
			// or the key (D-04).
			return "", "", nil, fmt.Errorf("push verification adapter: decrypt credential for repo %q: %w", repoID, derr)
		}
		return repo.Upstream, repo.UpstreamAuthType, plain, nil
	}
	return repo.Upstream, repo.UpstreamAuthType, nil, nil
}

// devInsecureCookiesEnabled parses LETHE_DEV_INSECURE_COOKIES (Phase 19, Plan
// 04). Truthy values (1/true/yes/on, case-insensitive) DROP the Secure flag from
// the session/CSRF cookies so they work over plain HTTP on localhost during
// development; everything else (incl. empty) keeps Secure ON — the shipped,
// fail-closed default. This must NEVER be enabled behind TLS: it re-opens the
// session cookie to network interception. Same truthy grammar as
// multiTenantEnabled.
func devInsecureCookiesEnabled(v string) bool {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "1", "true", "yes", "on":
		return true
	default:
		return false
	}
}

// trustProxyHeadersEnabled parses LETHE_TRUST_PROXY_HEADERS (Phase 19, WR-05).
// Truthy values (1/true/yes/on, case-insensitive) make the login path honor
// X-Forwarded-For when recording a session's client_ip — set this ONLY when the
// gateway sits behind a trusted ingress/proxy that rewrites XFF. Everything else
// (incl. empty) keeps it OFF (the fail-closed default), so the recorded
// provenance falls back to the non-spoofable immediate peer (RemoteAddr) and a
// client cannot forge its logged client_ip. Same truthy grammar as
// multiTenantEnabled.
func trustProxyHeadersEnabled(v string) bool {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "1", "true", "yes", "on":
		return true
	default:
		return false
	}
}

// run is the startup orchestrator. It wires all Phase 3 components together
// through a series of fail-fast gates and then runs the HTTP server until a
// signal triggers shutdown.
//
// Returning an error (rather than calling os.Exit) makes run testable without
// spawning a subprocess.
func run(ctx context.Context) error {
	// Step 1 — Secret gate: must be the very first check before any filesystem I/O.
	secret := os.Getenv("LETHE_SECRET")
	if secret == "" {
		return fmt.Errorf("gateway: LETHE_SECRET must be set")
	}

	// Structured logging (log/slog). slogLogger is the gateway's app logger
	// (JSON by default, text via LETHE_LOG_FORMAT=text); it is set as the process
	// default so any library slog call lands on the same handler. bridgeLogger is
	// the *log.Logger derived from slogLogger's handler that every existing
	// logger.Printf seam (gateway.New, WriteAuditLine, cgi stderr via
	// logger.Writer(), auth.WithLogger, api.NewServer) flows through unchanged —
	// so all gateway output is structured without churning a single downstream
	// signature. LETHE_SECRET is NEVER logged: only the new startup records below
	// carry attributes, and they are non-secret (addresses, modes, counts).
	slogLogger := newSlogLogger(os.Stderr, os.Getenv("LETHE_LOG_FORMAT"))
	slog.SetDefault(slogLogger)
	bridgeLogger := newBridgeLogger(slogLogger)
	slogLogger.Info("gateway: starting", slog.String("event", "boot"))

	// Step 2 — Git version gate: fail fast before any disk I/O.
	if err := requireGitVersion(ctx, "2.35.0"); err != nil {
		return fmt.Errorf("gateway: git version check: %w", err)
	}

	// Step 3 — Path resolution with defaults.
	cacheDir := os.Getenv("LETHE_CACHE_DIR")
	if cacheDir == "" {
		cacheDir = "/var/lib/lethe"
	}
	configDir := os.Getenv("LETHE_CONFIG_DIR")
	if configDir == "" {
		configDir = "/etc/lethe"
	}

	ttl := 30 * time.Second
	if v := os.Getenv("LETHE_TTL_SECONDS"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			ttl = time.Duration(n) * time.Second
		}
	}

	// Phase 16 (D-03): audit-store retention window, read ONCE here (all env reads
	// live in main.go — no runtime re-read). The purge sweep deletes audit_events
	// older than this window. Default 90 days; a non-positive or unparseable value
	// is clamped to the default rather than disabling retention (an unbounded store
	// is the failure mode we are preventing — T-16-04).
	auditRetentionDays := 90
	if v := os.Getenv("LETHE_AUDIT_RETENTION_DAYS"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			auditRetentionDays = n
		}
	}

	lockReapAge := 5 * time.Minute
	if v := os.Getenv("LETHE_LOCK_REAP_MINUTES"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			lockReapAge = time.Duration(n) * time.Minute
		}
	}

	// Phase 4 wiring (Plan 04-06):
	//   - LETHE_PUSH_LOCK_REAP_MINUTES (D-07) — push.lock staleness threshold,
	//     consumed by the Step 10b reaper (Plan 04-01 ReapStalePushLockfiles).
	//   - LETHE_REMOTE_USER_HEADER (D-13) — reverse-proxy injected client
	//     identity header, threaded into gateway.New via WithRemoteUserHeader.
	// Both parses are lenient (typos/empties fall back to defaults) and are
	// factored into helpers so main_test.go can exercise them in isolation.
	pushLockReapAge := parsePushLockReapAge(os.Getenv("LETHE_PUSH_LOCK_REAP_MINUTES"))
	remoteUserHeader := parseRemoteUserHeader(os.Getenv("LETHE_REMOTE_USER_HEADER"))

	// Gate A — LETHE_LISTEN_ADDR syntactic check (D-03).
	// Empty → default :8080. Non-empty must parse via net.ResolveTCPAddr
	// so typos surface during pod startup, not on first request. The
	// resolved value is NOT bound here — bind happens in Step 11.
	listenAddr := os.Getenv("LETHE_LISTEN_ADDR")
	if listenAddr == "" {
		listenAddr = ":8080"
	}
	if _, err := net.ResolveTCPAddr("tcp", listenAddr); err != nil {
		return fmt.Errorf("gateway: LETHE_LISTEN_ADDR %q invalid: %w", listenAddr, err)
	}

	// Gate B — TLS env pair completeness (D-03).
	// Both-or-neither (xor check), then stat-check both files. Empty
	// strings → plain HTTP path (Step 11). A typo in one var would
	// otherwise produce a hard-to-debug "cleartext serving when TLS
	// intended" failure mode; we reject at startup instead.
	certFile := os.Getenv("LETHE_TLS_CERT")
	keyFile := os.Getenv("LETHE_TLS_KEY")
	if (certFile == "") != (keyFile == "") {
		return fmt.Errorf("gateway: LETHE_TLS_CERT and LETHE_TLS_KEY must both be set or both unset")
	}
	if certFile != "" {
		if _, err := os.Stat(certFile); err != nil {
			return fmt.Errorf("gateway: LETHE_TLS_CERT: %w", err)
		}
		if _, err := os.Stat(keyFile); err != nil {
			return fmt.Errorf("gateway: LETHE_TLS_KEY: %w", err)
		}
	}

	// Observability — Prometheus recorder. LETHE_METRICS_ADDR controls the
	// SEPARATE ops listener (e.g. ":9090"). When UNSET, metrics are DISABLED: no
	// listener is bound, the gateway holds the no-op recorder, and behaviour is
	// byte-identical to a build without instrumentation. When set, a private
	// Prometheus registry is built here so the engine mapping-store can be wrapped
	// (Step 7) and the ops /metrics server can be started (Step 11) against the
	// same registry. The ops listener is bound in Step 11 (after the data-plane is
	// wired) so an ops bind failure cannot block startup.
	metricsAddr := os.Getenv("LETHE_METRICS_ADDR")
	var (
		recorder metrics.Recorder = metrics.Nop()
		promRec  *metrics.Prometheus
	)
	if metricsAddr != "" {
		promRec = metrics.New()
		recorder = promRec
	}

	// Step 4 — Cache root mkdir: mode 0700 (T-02-06 file-permissions mitigation).
	if err := os.MkdirAll(cacheDir, 0700); err != nil {
		return fmt.Errorf("gateway: mkdir cache: %w", err)
	}

	// Step 5 — Mapping store open: backend selected by LETHE_MAPPING_BACKEND
	// (Phase 02.1 CONTEXT D-01, D-02 — defaults to postgres; bolt is the
	// explicit escape hatch). mapping.New runs its own fail-fast env-var
	// gates (LETHE_MAPPING_BACKEND validation + PG* completeness) before
	// any I/O — see internal/mapping/factory.go.
	store, err := mapping.New(ctx, cacheDir)
	if err != nil {
		return fmt.Errorf("gateway: open mapping store: %w", err)
	}
	// Idempotent close per Phase 1 WR-09 — safe alongside an explicit close.
	defer func() { _ = store.Close() }()

	// Step 6 — Config load + override injection: this is where bijection
	// violations, missing repos.yaml, and the D-04 foo vs foo.git
	// ambiguity all fail fast. Loaded BEFORE engine construction so the
	// merged pattern set (Step 6.5) can be passed to engine.NewWithPatterns.
	cfg, err := config.LoadAndInject(configDir, store)
	if err != nil {
		return fmt.Errorf("gateway: load config: %w", err)
	}

	// logger backs the access-log middleware and cgi stderr capture (Step 11)
	// AND the guardrail refusal lines (Step 6.6). It is the slog bridge logger
	// (see Step 1): every Printf call site that consumes this *log.Logger now
	// emits a structured slog record (JSON in production) carrying the original
	// operator-greppable line in the msg field. The prefix/flags are gone because
	// slog stamps time + level itself.
	logger := bridgeLogger

	// Step 6.5 — Pattern merge (D-05 DET-05 closure). Collects Global +
	// every overlay's patterns and sorts+dedupes each field so the
	// resulting PatternSet — and therefore the fingerprint — is
	// deterministic across runs.
	mergedPatterns := mergePatterns(cfg)

	// Step 6.6 — Custom-term guardrail pre-flight (CR-03 / D-07 / SC-4).
	//
	// scanCustomTermGuardrails (the F3/F4/F5 deliverable of plan 06.1-06) MUST
	// run here, between the merge and engine construction, or it is dead code:
	// an operator custom_term that collides with a directory / package / module
	// segment (F3) or an external-dependency selector (F5) would otherwise reach
	// the engine's mask set and produce an anonymized clone that silently fails
	// to build — the exact failure the guardrail exists to prevent. The
	// VERIFICATION gap (truth 19, D-07/SC-4) is precisely this missing call site.
	//
	// Representative-repo rationale: the guardrails are TEXT scans over real repo
	// content (tree paths + *.go / go.mod blobs), but at boot NO bare repo exists
	// yet (the cache clones lazily on first request, Step 9 onward). So when terms
	// are configured we clone a representative bare repo — the FIRST configured
	// upstream — into a temp dir, scan it, and discard it. This keeps the wiring
	// localized to main.go and avoids reordering the engine/cache/runner graph
	// (cache.New depends on the engine, which we have not built yet — a
	// chicken-and-egg the dedicated read-only clone sidesteps).
	//
	// Fail posture (behavior contract, HI-01): the guardrail pre-flight is
	// ADVISORY — it must NEVER gate or delay HTTP startup. Refusing to boot (or
	// hanging on a slow/unreachable upstream) is a WORSE availability failure for
	// an in-path security gateway than skipping a best-effort check. So every
	// failure mode here is FAIL-OPEN: a clone error, a scan error, OR a pre-flight
	// timeout logs a clear WARNING (opaque — upstream via shortHash, never raw
	// creds/URL) and proceeds with the UNFILTERED custom terms. The absence of a
	// representative repo (no configured upstreams) is the same graceful skip. An
	// empty term set no-ops entirely (the block is not entered) — startup is
	// byte-for-byte unchanged for the no-custom-terms case.
	//
	// Bounded boot path (HI-01): the clone+scan runs under a derived
	// context.WithTimeout(guardrailPreflightTimeout). The boot ctx is signal-only
	// (no deadline of its own), so without this bound a hung upstream would wedge
	// startup until an operator SIGTERM. The clone itself is shallow
	// (--depth=1 --single-branch, see cloneRepresentativeBare) so the cap is
	// generous for a reachable upstream.
	//
	// DEFERRED OPTIMIZATION (HI-01 / IN-01): the cleaner long-term design runs the
	// scan LAZILY at the first proxy-clone of EACH upstream (reusing the cache's
	// own bare repo) rather than a throwaway representative boot clone of only the
	// FIRST upstream. That moves the work fully off the boot path AND closes the
	// one-repo-samples-all approximation (custom_terms is global; collisions are
	// per-repo). Not implemented now — see 06.1-10-SUMMARY.md.
	//
	// repoModulePath="" → the scan reads the repo's own go.mod text-level (F5).
	if len(mergedPatterns.CustomTerms) > 0 {
		upstream := firstUpstream(cfg)
		if upstream == "" {
			logger.Printf("gateway: custom-term guardrails: no configured upstream to scan — proceeding with the unfiltered term set (guardrails skipped)")
		} else if filtered, ok := preflightGuardrails(ctx, logger, upstream, mergedPatterns); ok {
			mergedPatterns = filtered
		}
		// ok == false → the pre-flight already logged a WARNING and we keep
		// mergedPatterns unfiltered (fail-open). Boot continues either way.
	}

	// Step 7 — Engine construction with merged patterns (D-06). The
	// engine package retains engine.New as a thin wrapper around
	// NewWithPatterns(secret, store, PatternSet{}); the gateway always
	// uses the explicit constructor so the operator-supplied extensions
	// take effect.
	//
	// Observability: when metrics are enabled, wrap the store handed to the engine
	// in the additive metrics decorator so lethe_mapping_store_ops_total counts
	// the engine's get/getreverse/put calls. The decorator changes NO behaviour
	// (every call forwards verbatim) and only the op name + ok/error verdict
	// become labels — never the original/fake values. The single-tenant engine
	// store is wrapped here; the multi-tenant per-tenant store VIEWS
	// (pgStore.ForTenant in buildMultiTenant) are NOT wrapped — keeping the
	// management-plane wiring untouched — so this counter reflects the
	// single-tenant data path's mapping ops. When metrics are disabled the store
	// is passed through unwrapped (no decorator allocation).
	engineStore := engine.Store(store)
	if promRec != nil {
		engineStore = metrics.WrapStore(store, recorder)
	}
	eng, err := engine.NewWithPatterns([]byte(secret), engineStore, mergedPatterns)
	if err != nil {
		return fmt.Errorf("gateway: init engine: %w", err)
	}

	// Step 7.5 — patterns.fp fingerprint (D-07). Opaque hex-encoded
	// SHA-256 over HMAC(secret, tag) + sorted pattern lists. Secret
	// rotation and pattern changes both invalidate the cache. The raw
	// secret never appears in the hash input (T-03-03-05 mitigation).
	fingerprint := computePatternsFP([]byte(secret), mergedPatterns)

	// Step 8 — Pipeline runner: satisfies cache.Runner interface.
	runner := pipeline.NewRunner(eng)

	// Step 8.5 — Multi-tenant prerequisites (Milestone 2, opt-in via
	// LETHE_MULTI_TENANT). When enabled, build the management-plane data-access
	// layer, the per-tenant engine Registry, and the tenant-scoped cache runner
	// provider. All of this is constructed BEFORE the cache (Step 9) because the
	// cache must be wired WITH the provider when the tenant data-path is active.
	//
	// Hard requirement: multi-tenant mode needs the Postgres mapping backend —
	// it is the only store that exposes the shared pool the management plane and
	// the per-tenant store views (PostgresStore.ForTenant) build on. The bolt
	// escape hatch is single-tenant only. We fail fast with a clear message if
	// LETHE_MULTI_TENANT is set but the store is not Postgres-backed.
	mt, err := buildMultiTenant(ctx, store, []byte(secret), mergedPatterns, cacheDir, logger)
	if err != nil {
		return fmt.Errorf("gateway: multi-tenant setup: %w", err)
	}
	if mt != nil {
		defer func() { _ = mt.registry.Close() }()
	}

	// Step 9 — Cache: wires the runner into the on-disk bare-repo cache.
	// The fingerprint flows in here and is persisted to
	// <MarksDir>/patterns.fp after each successful pipeline.Runner.Run.
	//
	// In multi-tenant mode the cache also carries the tenant runner provider so
	// per-(tenant,upstream) clones serve from a tenant-scoped entry anonymized
	// with that tenant's own engine (cache.GetForTenant). The single-tenant
	// runner+fingerprint are still passed so the single-tenant path is unchanged.
	var c *cache.Cache
	if mt != nil {
		c, err = cache.NewWithProvider(cacheDir, ttl, runner, fingerprint, mt.provider)
	} else {
		c, err = cache.New(cacheDir, ttl, runner, fingerprint)
	}
	if err != nil {
		return fmt.Errorf("gateway: init cache: %w", err)
	}

	// Step 10 — Reap stale lockfiles: crash recovery from prior interrupted run
	// (T-02-04 + T-02-06 cleanup discipline).
	if err := c.ReapStaleLockfiles(lockReapAge); err != nil {
		return fmt.Errorf("gateway: reap stale lockfiles: %w", err)
	}

	// Step 10b — Reap stale push.lock files (D-06/D-07). The push-direction
	// twin of Step 10, consuming Plan 04-01's ReapStalePushLockfiles. A
	// prior interrupted push leaves a push.lock that would otherwise reject
	// every future push to that upstream until the gateway restarts; reaping
	// it here is the only cleanup path (HandlePushEnvelope's O_CREATE|O_EXCL
	// lock deliberately rejects rather than removes a pre-existing lock).
	if err := c.ReapStalePushLockfiles(pushLockReapAge); err != nil {
		return fmt.Errorf("gateway: reap stale push lockfiles: %w", err)
	}

	// Gate D — Resolve git-http-backend via `git --exec-path` (Pitfall 5).
	// gitExecPath is a test-injectable seam; tests can return /nonexistent
	// to exercise the failure path without uninstalling git.
	gitHTTPBackendPath, err := resolveGitHTTPBackend(ctx)
	if err != nil {
		return fmt.Errorf("gateway: git-http-backend: %w", err)
	}

	// Step 11 — HTTP server bootstrap (D-03).
	// gateway.New consumes the locked Plan 02 contract; the logger backs
	// both the access log middleware and the cgi.Handler stderr capture.
	// Plan 04-06 threads the two Phase 4 Options (WithRemoteUserHeader from
	// D-13, WithPushSocketPath from the UDS path derived below) and consumes
	// the second return value (the underlying *ReadHandler) so the UDS push
	// server can dispatch to readHandler.HandlePushEnvelope without
	// unwrapping the middleware chain. logger is declared at Step 6.6 (so the
	// guardrail pre-flight can log refusals) and reused here unchanged.

	// Step 11a — UDS push socket path (D-03 Mechanism A wiring). Sibling to
	// the bare.git cache root, inside the mode-0700 cache dir (T-04-25); the
	// socket file itself is chmod 0600 by Plan 04-05's StartPushSocket.
	pushSocketPath := filepath.Join(cacheDir, "lethe-push.sock")

	// Gateway options. The single-tenant set is always present; multi-tenant
	// mode appends the DB-backed repo resolver (/<tenant>/<repo> routing), the
	// RBAC grant checker (clone=read, push=write, fail-closed), and the
	// tenant-scoped data-path registry (per-tenant engine/cache). When mt is nil
	// these are absent and the gateway behaves byte-identically to single-tenant.
	gwOpts := []gateway.Option{
		gateway.WithRemoteUserHeader(remoteUserHeader),
		gateway.WithPushSocketPath(pushSocketPath),
		// Observability: WithMetrics is a no-op when recorder is metrics.Nop()
		// (LETHE_METRICS_ADDR unset) — the gateway keeps its Nop() default and
		// the instrumentation calls remain cheap no-ops.
		gateway.WithMetrics(recorder),
		// Readiness: /readyz pings the backing store (postgres pool Ping → 503
		// when degraded; bolt → always ready while open). Liveness (/healthz)
		// stays the static 200.
		gateway.WithReadiness(newStoreReadiness(store)),
	}
	if mt != nil {
		gwOpts = append(gwOpts,
			gateway.WithRepoResolver(mt.resolver),
			gateway.WithGrantChecker(mt.grants),
			gateway.WithTenantData(mt.registry),
			// Phase 16: git-plane audit recording over the shared store (D-09). The
			// option is nil-ignored, so single-tenant mode (mt == nil, this block
			// skipped) records nothing and is byte-identical.
			gateway.WithAuditRecorder(mt.auditRepo),
			// Phase 29 (PUSH-01/02): the maturity-gated push hold. LOW pushes are
			// held for review (pending_push capture + held verdict); HIGH pushes
			// flow transparently. The threshold is the SAME single parsed value
			// the api adapter below derives with. Single-tenant mode (mt == nil,
			// this block skipped) leaves the seam nil — the push path stays
			// byte-identical to the ungated build (D-07 503 posture api-side).
			gateway.WithPushVerification(mt.pushVerifyRepo, mt.pushTrustThreshold),
		)
	}

	handler, readHandler := gateway.New(c, cfg, gitHTTPBackendPath, logger, gwOpts...)

	// In multi-tenant mode every git request must be authenticated by a PAT
	// before routing/RBAC runs (authorize reads auth.FromContext). Wrap the
	// gateway handler in auth.Middleware, but EXEMPT the GET /healthz liveness
	// and GET /readyz readiness probes so neither needs a credential (the
	// gateway's own healthzMux/readyzMux are inside the wrapped handler, so the
	// exemption must live here, outside the auth layer). Both are static/store-
	// ping endpoints that disclose no tenant data.
	if mt != nil {
		// INVARIANT (Phase 19, T-19-04-GIT): the GIT smart-HTTP proxy is
		// authenticated by PAT/basic ONLY — auth.Middleware(tokenRepo). It is a
		// SEPARATE handler from the management api.NewServer; the human-session
		// dual middleware (auth.DualMiddleware) is applied ONLY inside
		// api.NewServer, NEVER here. A session cookie is therefore structurally
		// never evaluated on a git endpoint, so a console session can never be
		// promoted into git clone/push authority. Do NOT wrap this handler in
		// DualMiddleware.
		//
		// INVARIANT (AUTH-20 / ROADMAP SC#5): the git data-plane is PAT-ONLY and is
		// NEVER given the membership-role resolver. It deliberately omits
		// auth.WithMembershipRoles, so a git PAT request resolves NO membership and
		// stays pinned to its token tenant with its legacy token-tenant role — the
		// management DualMiddleware (inside api.NewServer, wired with
		// api.Deps.Memberships) is the ONLY place the per-membership PAT role is
		// stamped. Do NOT add WithMembershipRoles here.
		authMW := auth.Middleware(mt.tokenRepo, auth.WithLogger(logger))
		gitHandler := handler
		wrapped := authMW(gitHandler)
		handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodGet && (r.URL.Path == "/healthz" || r.URL.Path == "/readyz") {
				gitHandler.ServeHTTP(w, r)
				return
			}
			wrapped.ServeHTTP(w, r)
		})
	}

	// Step 11b — UDS push socket server (D-03). The pre-receive hook
	// installed in bare.git/hooks/ execs `lethe-gateway push-hook
	// --socket=<pushSocketPath>` (dispatched in main()/dispatch above),
	// which connects to this listener. StartPushSocket (Plan 04-05) binds
	// the socket (mode 0600), serves in its own goroutine, and returns a
	// cleanup closure that removes the socket file; the closure is invoked
	// when ctx.Done() fires, alongside the http.Server graceful shutdown.
	pushSocketCleanup, err := gateway.StartPushSocket(ctx, pushSocketPath, readHandler.HandlePushEnvelope)
	if err != nil {
		return fmt.Errorf("gateway: start push socket: %w", err)
	}
	defer pushSocketCleanup()

	// Step 11c — Management REST API listener (Milestone 2, multi-tenant only).
	// The imperative management plane (tenants/users/tokens/repos/grants CRUD)
	// runs on its OWN listener (LETHE_API_ADDR, default :8081), separate from the
	// git smart-HTTP proxy port, so management traffic and git traffic have
	// independent lifecycles and network policy. The API authenticates every
	// request with the same PAT scheme as the gateway (shared *tenancy.TokenRepo).
	// Bound only when multi-tenant mode is active; a bind/serve error here is
	// logged and the gateway keeps serving git (management-plane failure must not
	// take down the data-plane).
	if mt != nil {
		apiAddr := os.Getenv("LETHE_API_ADDR")
		if apiAddr == "" {
			apiAddr = ":8081"
		}
		// Capture the gateway's effective config facts ONCE, here at boot, and pass
		// them into api.Deps so GET /api/v1/settings can report them without ever
		// re-reading the environment at request time (D-07, success criterion #1).
		// All env reads stay in main.go; the api package is env-free.
		//
		// tlsMode is the locked UI copy "TLS terminated at ingress" when a cert +
		// key are configured (TLS is the gateway's own listener); otherwise it is a
		// plain-HTTP description. The token-policy strings are honest, static facts:
		// no backend token-expiry policy field exists yet, so they describe the
		// actual behavior (no automatic expiry; expiry only when set at creation;
		// manual rotation) rather than inventing a value (D-07 Claude's-discretion).
		tlsMode := "plain HTTP (no gateway TLS; terminate TLS at your ingress)"
		if certFile != "" {
			tlsMode = "TLS terminated at ingress"
		}
		apiHandler := api.NewServer(api.Deps{
			Tenants: mt.tenantRepo,
			Users:   mt.userRepo,
			Tokens:  mt.tokenRepo,
			Repos:   mt.repoRepo,
			Grants:  mt.grantRepo,
			// Phase 20/21 (AUTH-18/AUTH-19): the membership plane backs the /me
			// memberships list (tenants[]{id,slug,name,role}) and the membership-checked
			// in-app tenant switch (POST /api/v1/me/active-tenant). Optional on Deps (a
			// nil yields an empty /me tenants list + a 503 on switch), but always set in
			// multi-tenant mode. *tenancy.MembershipRepo satisfies api.MembershipService.
			Memberships: mt.membershipRepo,
			// Phase 16: the management API records mgmt-plane events through the SAME
			// audit store the gateway uses for git-plane events (D-07). Optional on
			// Deps — a nil here would make the audit hooks no-ops — but it is always
			// set in multi-tenant mode.
			Audit: mt.auditRepo,
			// Phase 17 (Plan 02→03 seam): the concrete MappingService adapter over
			// mapcfg.MapcfgRepo + the per-tenant bijection store view powers the seven
			// mapping endpoints. MappingPreviewSecret is the master (LETHE_SECRET bytes)
			// so the dry-run preview derives the per-tenant secret for gateway-consistent
			// illustrative fakes; it is secret material and is never logged.
			MappingConfig:        mt.mappingSvc,
			MappingPreviewSecret: []byte(secret),
			// Intelligent mapping-suggestion plane: materializes a repo's HEAD work
			// tree server-side and runs inspect.Inspect with the tenant's REAL engine,
			// then freezes approved suggestions into the live per-tenant store.
			Suggest: mt.suggestSvc,
			// Phase 26 Plan 02 (Task 2; FRONT 1 / API-01): the freeze→cache-invalidation
			// wire. After a successful REST freeze writes the new table, the freeze
			// handler calls this to clear the repo's per-(tenant,repo) cache so the next
			// clone rebuilds from the frozen table. It captures the bare-repo cache `c`
			// (built just above) + the repo registry (for the upstream lookup); the
			// store-content-tag fingerprint rotation (Task 1) already guarantees a
			// rebuild on the next slow-path Get, so this is the TTL-window optimization.
			// Strictly (tenant,repo)-scoped — never cross-tenant. NOT wired into the
			// suggest adapter (which does not hold the cache).
			MappingInvalidator: newMappingInvalidatorAdapter(c, mt.repoRepo),
			// Phase 29 (PUSH-01/02/03 + API-01): the held-push review plane — the
			// four push routes (maturity/pending/approve/reject) and the freeze-side
			// maturity signals run through this adapter. D-04 ownership: the per-repo
			// push lock and the decrypted upstream credential live gateway/main-side
			// (the adapter resolves upstream+auth FRESH via repoRepo+credKey at
			// approve/reject time); the api package never imports gateway and never
			// sees a credential. The threshold is the SAME single parsed value the
			// WithPushVerification gate uses (one source of truth for Derive).
			PushVerification: newPushVerificationAdapter(
				mt.pushVerifyRepo, readHandler, mt.registry, mt.repoRepo, mt.credKey, mt.pushTrustThreshold),
			// Per-repo letheignore plane: the GET/PUT skip-list endpoints and the
			// suggest-phase IgnoreGlobs load both read through this store.
			Ignore:             mt.ignoreStore,
			Resolver:           mt.tokenRepo,
			AllowSelfProvision: multiTenantSelfProvisionEnabled(os.Getenv("LETHE_ALLOW_SELF_PROVISION")),
			// Boot-captured /settings facts (D-07). Listeners come from the already-
			// resolved boot addresses; PublicURL is the operator-set base URL.
			PublicURL:             os.Getenv("LETHE_PUBLIC_URL"),
			GitListener:           listenAddr,
			ManagementListener:    apiAddr,
			TLSMode:               tlsMode,
			TokenDefaultExpiry:    "no automatic expiry; tokens expire only when an expiry is set at creation",
			TokenRotationReminder: "manual rotation; revoke and re-issue from the Tokens screen",
			// Derived credential key (NOT the raw master): the management API
			// encrypts a submitted upstream credential with the same key the gateway
			// resolver decrypts with (D-03/T-15-28).
			CredentialKey: mt.credKey,
			// Phase 19 (Plan 04): the human-session plane. When all three are set,
			// newServer builds auth.DualMiddleware (session cookie OR PAT bearer) on
			// /api/v1/* — ADDITIVE over the PAT path (Resolver above stays set, so the
			// PAT branch is byte-unchanged). This DualMiddleware is wired into the
			// MANAGEMENT api handler ONLY; the git smart-HTTP proxy keeps
			// auth.Middleware(tokenRepo) (PAT/basic), so a session cookie is never
			// honored on a git endpoint. CookieCfg is Secure-on unless the dev-only
			// LETHE_DEV_INSECURE_COOKIES opt-in was set at boot.
			Sessions:             mt.sessionSvc,
			Identity:             mt.identityProvider,
			PrincipalResolver:    mt.principalResolver,
			CookieCfg:            mt.cookieCfg,
			PasswordLoginEnabled: mt.passwordLoginEnabled,
			// Phase 19 (Plan 05): the invite→set-password hasher (the SAME
			// local-password provider, exposed via the api.PasswordHasher seam). nil
			// under an SSO build, so a supplied password is rejected cleanly.
			PasswordHasher: mt.passwordHasher,
			// Phase 19 (WR-05): honor X-Forwarded-For for session client_ip provenance
			// ONLY when the operator asserts a trusted proxy fronts the gateway. Default
			// OFF makes the recorded client_ip non-spoofable (falls back to RemoteAddr).
			TrustProxyHeaders: trustProxyHeadersEnabled(os.Getenv("LETHE_TRUST_PROXY_HEADERS")),
			// Phase 19 (WR-01): the atomic invite-redeem (set hash + activate + burn
			// token in one tx over the SAME shared pool), so a partial failure cannot
			// break the invite token's single-use property.
			InviteRedeem: mt.inviteRepo,
			Logger:       logger,
		})
		apiSrv := &http.Server{
			Addr:              apiAddr,
			Handler:           apiHandler,
			ReadHeaderTimeout: 10 * time.Second,
			IdleTimeout:       120 * time.Second,
		}
		go func() {
			<-ctx.Done()
			shutCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			_ = apiSrv.Shutdown(shutCtx)
		}()
		go func() {
			logger.Printf("gateway: management API listening on %s", apiAddr)
			if serveErr := apiSrv.ListenAndServe(); serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
				logger.Printf("gateway: management API server error: %v", serveErr)
			}
		}()
	}

	// Step 11c-bis — audit retention purge sweep (Phase 16, D-03 / AUDIT-04).
	// Bound only in multi-tenant mode (mt != nil — the only mode with an audit
	// store). A time-based bounded DELETE keeps audit_events from growing without
	// limit (T-16-04): every tick (daily) it removes rows older than the
	// boot-captured retention window. The cutoff is computed from
	// auditRetentionDays read ONCE at boot (no runtime env re-read — D-03). It runs
	// one purge at startup (so a long-suspended deployment trims immediately) then
	// on each tick; a Purge error is logged and the loop continues (best-effort,
	// never fatal). The goroutine exits on ctx.Done() — same lifecycle as the API
	// shutdown goroutine above.
	if mt != nil {
		retention := time.Duration(auditRetentionDays) * 24 * time.Hour
		logger.Printf("gateway: audit retention purge enabled (window=%d days)", auditRetentionDays)
		go func() {
			purge := func() {
				removed, err := mt.auditRepo.Purge(ctx, time.Now().Add(-retention))
				if err != nil {
					logger.Printf("gateway: audit purge failed (skipping): %v", err)
					return
				}
				if removed > 0 {
					logger.Printf("gateway: audit purge removed %d event(s) older than %d days", removed, auditRetentionDays)
				}
			}
			// One sweep at startup, then daily.
			purge()
			ticker := time.NewTicker(24 * time.Hour)
			defer ticker.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
					purge()
				}
			}
		}()
	}

	// Step 11d — Prometheus /metrics ops listener (observability). Bound on a
	// SEPARATE listener (LETHE_METRICS_ADDR) only when metrics are enabled — never
	// on the git proxy (:8080) or the management API (:8081), so scrape traffic
	// stays off the data-plane and never passes through the PAT auth wrapper.
	// In postgres mode the pgxpool stats collector is registered so
	// lethe_pg_pool_* gauges reflect pool saturation. A bind/serve error is logged
	// and the gateway keeps serving git (ops-listener failure must not take down
	// the data-plane). The shutdown closure is bound to ctx via StartOpsServer.
	if promRec != nil {
		if pg, ok := store.(*mapping.PostgresStore); ok {
			promRec.Registry().MustRegister(metrics.NewPGPoolCollector(pg.Pool().Stat))
		}
		opsCleanup := metrics.StartOpsServer(ctx, metricsAddr, promRec.Registry(), func(err error) {
			logger.Printf("gateway: metrics server error: %v", err)
		})
		defer opsCleanup()
		logger.Printf("gateway: metrics listening on %s", metricsAddr)
	}

	// Structured startup record (slog). Attributes are non-secret operational
	// facts only — listen address, TLS on/off, multi-tenant on/off, metrics
	// on/off. NO LETHE_SECRET, PGPASSWORD, upstream URLs, or tokens.
	slogLogger.Info("gateway: listening",
		slog.String("event", "serve"),
		slog.String("listen_addr", listenAddr),
		slog.Bool("tls", certFile != ""),
		slog.Bool("multi_tenant", mt != nil),
		slog.Bool("metrics", promRec != nil),
	)

	srv := &http.Server{
		Addr:              listenAddr,
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
		// WriteTimeout intentionally 0 (disabled). Smart HTTP responses
		// can be multi-GB packfiles (first-clone of kubernetes/kubernetes
		// is the canonical worst case); a non-zero WriteTimeout would
		// truncate the client's working tree mid-stream. This posture is
		// INTENTIONAL for BOTH directions: upload-pack (large clone) and
		// receive-pack (large push) handle multi-GB packs symmetrically
		// (Phase 3 Pitfall 3 / T-03-03-03; reaffirmed for the Phase 4 push
		// path). Revisit after Phase 6 if operator feedback shows DoS
		// exposure.
		WriteTimeout: 0,
	}

	// Graceful shutdown — bound to the inherited signal context. On
	// ctx.Done(), call srv.Shutdown with a 30-second grace period
	// (T-03-03-07). The shutdownDone channel synchronises the main
	// goroutine's exit with the Shutdown completion so resources close
	// in deterministic order under -race.
	shutdownDone := make(chan struct{})
	go func() {
		<-ctx.Done()
		shutCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutCtx)
		close(shutdownDone)
	}()

	var serveErr error
	if certFile != "" {
		serveErr = srv.ListenAndServeTLS(certFile, keyFile)
	} else {
		serveErr = srv.ListenAndServe()
	}
	// http.ErrServerClosed is the canonical post-shutdown signal — any
	// other error is a real failure (bind conflict, TLS handshake setup
	// error, etc.) and must propagate.
	if !errors.Is(serveErr, http.ErrServerClosed) {
		return fmt.Errorf("gateway: http server: %w", serveErr)
	}
	<-shutdownDone
	return nil
}
