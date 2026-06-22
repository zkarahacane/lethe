package gateway

// Tests for the Phase 16 git-plane audit seam (audit_recorder.go) and the
// resolver's suspended-tenant sentinel (resolver.go). No DB: the recorder is a
// fast in-memory capture fake and the resolver runs over the existing
// fakeTenantBySlug / fakeRepoByPath consumer seams (resolver_test.go).

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/zkarahacane/lethe/internal/audit"
	"github.com/zkarahacane/lethe/internal/tenancy"
)

// captureRecorder is an in-memory AuditRecorder: it records every Event passed
// to Record and can be forced to return an error so the fail-open path is
// exercised. It satisfies the consumer-defined AuditRecorder interface exactly
// as *audit.AuditRepo does in production.
type captureRecorder struct {
	events []audit.Event
	err    error
}

func (c *captureRecorder) Record(_ context.Context, e audit.Event) error {
	c.events = append(c.events, e)
	return c.err
}

// TestRecordGitEvent_NilRecorderNoop proves recordGitEvent is a no-op when no
// recorder is wired: the single-tenant path and any build without an audit store
// must not panic and must record nothing.
func TestRecordGitEvent_NilRecorderNoop(t *testing.T) {
	h := &ReadHandler{} // h.audit is nil
	// Must not panic; nothing to assert beyond "did not blow up".
	h.recordGitEvent(context.Background(), "tid-1", "alice@test", "git.clone", "abc12345", audit.ResultOK)
}

// TestRecordGitEvent_RecordsEvent proves the happy path: a wired recorder
// receives a PlaneGit Event carrying the tenant/actor/action/resource/result.
func TestRecordGitEvent_RecordsEvent(t *testing.T) {
	rec := &captureRecorder{}
	h := &ReadHandler{audit: rec}

	h.recordGitEvent(context.Background(), "tid-1", "alice@test", "git.clone", "abc12345", audit.ResultOK)

	if len(rec.events) != 1 {
		t.Fatalf("expected exactly 1 recorded event, got %d", len(rec.events))
	}
	ev := rec.events[0]
	if ev.Plane != audit.PlaneGit {
		t.Errorf("plane = %q, want %q (git-plane)", ev.Plane, audit.PlaneGit)
	}
	if ev.TenantID != "tid-1" {
		t.Errorf("tenant = %q, want tid-1", ev.TenantID)
	}
	if ev.Actor != "alice@test" {
		t.Errorf("actor = %q, want alice@test", ev.Actor)
	}
	if ev.Action != "git.clone" {
		t.Errorf("action = %q, want git.clone", ev.Action)
	}
	if ev.Resource != "abc12345" {
		t.Errorf("resource = %q, want abc12345", ev.Resource)
	}
	if ev.Result != audit.ResultOK {
		t.Errorf("result = %q, want ok", ev.Result)
	}
}

// TestRecordGitEvent_SanitizesActor proves T-16-13: a hostile actor carrying a
// newline (a forged second audit line / row attempt) is collapsed by
// sanitizeAuditField BEFORE Record, so the recorded actor contains no newline.
func TestRecordGitEvent_SanitizesActor(t *testing.T) {
	rec := &captureRecorder{}
	h := &ReadHandler{audit: rec}

	hostile := "victim\nforged: git.push verdict=accepted"
	h.recordGitEvent(context.Background(), "tid-1", hostile, "git.clone", "abc12345", audit.ResultOK)

	if len(rec.events) != 1 {
		t.Fatalf("expected 1 event, got %d", len(rec.events))
	}
	got := rec.events[0].Actor
	if strings.Contains(got, "\n") {
		t.Errorf("recorded actor must contain no newline (forgery blocked), got %q", got)
	}
	// The newline is collapsed to a space, not dropped — the content survives.
	if !strings.Contains(got, "victim") || !strings.Contains(got, "forged: git.push") {
		t.Errorf("sanitized actor lost content, got %q", got)
	}
}

// TestRecordGitEvent_SanitizesResource proves the resource field is sanitized
// too (defense-in-depth; in production it is a shortHash but the scrub must run
// unconditionally on free text).
func TestRecordGitEvent_SanitizesResource(t *testing.T) {
	rec := &captureRecorder{}
	h := &ReadHandler{audit: rec}

	h.recordGitEvent(context.Background(), "tid-1", "alice", "git.clone", "res\nource\x00", audit.ResultOK)

	if len(rec.events) != 1 {
		t.Fatalf("expected 1 event, got %d", len(rec.events))
	}
	got := rec.events[0].Resource
	if strings.ContainsAny(got, "\n\x00") {
		t.Errorf("recorded resource must be control-byte free, got %q", got)
	}
}

// TestRecordGitEvent_FailOpenOnError proves D-06/D-08: a Record error does NOT
// panic and does NOT propagate — recordGitEvent swallows it (logged elsewhere)
// so the calling git op proceeds. The event was still passed to the recorder.
func TestRecordGitEvent_FailOpenOnError(t *testing.T) {
	rec := &captureRecorder{err: errors.New("postgres down")}
	h := &ReadHandler{audit: rec}

	// Must not panic; must return normally even though Record errored.
	h.recordGitEvent(context.Background(), "tid-1", "alice", "git.push", "abc12345", audit.ResultDenied)

	if len(rec.events) != 1 {
		t.Fatalf("recorder should still have been called once, got %d", len(rec.events))
	}
}

// TestWithAuditRecorder_NilIgnored proves the option is nil-ignored (mirrors
// WithGrantChecker / WithRepoResolver): WithAuditRecorder(nil) leaves h.audit
// nil so callers can pass a maybe-nil recorder uniformly.
func TestWithAuditRecorder_NilIgnored(t *testing.T) {
	h := &ReadHandler{}
	WithAuditRecorder(nil)(h)
	if h.audit != nil {
		t.Fatal("WithAuditRecorder(nil) must leave h.audit nil")
	}
	rec := &captureRecorder{}
	WithAuditRecorder(rec)(h)
	if h.audit == nil {
		t.Fatal("WithAuditRecorder(rec) must set h.audit")
	}
}

// ---- resolver suspension sentinel (D-11 / SC#4) ----

// TestResolveDB_SuspendedTenant_403Sentinel proves a known-but-suspended tenant
// returns ErrTenantSuspended (found=false), which routeTenant maps to 403 —
// DISTINCT from the unknown-tenant (false, nil) path that maps to 404.
func TestResolveDB_SuspendedTenant_403Sentinel(t *testing.T) {
	key := mustCredKey(t)
	r := &dbRepoResolver{
		tenants: fakeTenantBySlug{
			tenant: tenancy.Tenant{ID: "tid-1", Status: "suspended"},
			found:  true,
		},
		// repos must never be consulted: suspension is decided right after
		// GetBySlug, before repo resolution.
		repos: fakeRepoByPath{repo: tenancy.Repo{
			ID:               "rid-1",
			Upstream:         "https://example.com/acme/web.git",
			UpstreamAuthType: string(tenancy.UpstreamAuthPublic),
		}, found: true},
		credKey: key,
	}

	got, found, err := r.Resolve(context.Background(), "acme", "web")
	if !errors.Is(err, ErrTenantSuspended) {
		t.Fatalf("suspended tenant must return ErrTenantSuspended, got err=%v", err)
	}
	if found {
		t.Error("suspended tenant must report found=false")
	}
	if got.Upstream != "" || got.RepoID != "" {
		t.Error("suspended result must be the zero ResolvedRepo")
	}
}

// TestResolveDB_ActiveTenant_ResolvesNormally proves the distinction's positive
// side: an explicitly-active tenant resolves normally (no suspension sentinel).
func TestResolveDB_ActiveTenant_ResolvesNormally(t *testing.T) {
	key := mustCredKey(t)
	r := &dbRepoResolver{
		tenants: fakeTenantBySlug{
			tenant: tenancy.Tenant{ID: "tid-1", Status: "active"},
			found:  true,
		},
		repos: fakeRepoByPath{repo: tenancy.Repo{
			ID:               "rid-1",
			Upstream:         "https://example.com/acme/web.git",
			UpstreamAuthType: string(tenancy.UpstreamAuthPublic),
		}, found: true},
		credKey: key,
	}

	got, found, err := r.Resolve(context.Background(), "acme", "web")
	if err != nil {
		t.Fatalf("active tenant must resolve without error, got %v", err)
	}
	if !found {
		t.Fatal("active tenant with a known repo must resolve found=true")
	}
	if got.Upstream != "https://example.com/acme/web.git" {
		t.Errorf("upstream = %q, want the clean URL", got.Upstream)
	}
}

// TestResolveDB_UnknownTenant_NotSuspendedSentinel proves the OTHER side of the
// distinction: an unknown tenant returns (false, nil) — NOT ErrTenantSuspended —
// so routeTenant maps it to 404, never the suspension 403.
func TestResolveDB_UnknownTenant_NotSuspendedSentinel(t *testing.T) {
	key := mustCredKey(t)
	r := &dbRepoResolver{
		tenants: fakeTenantBySlug{found: false},
		repos:   fakeRepoByPath{found: false},
		credKey: key,
	}

	_, found, err := r.Resolve(context.Background(), "ghost", "web")
	if err != nil {
		t.Fatalf("unknown tenant must return a nil error (404 path), got %v", err)
	}
	if errors.Is(err, ErrTenantSuspended) {
		t.Fatal("unknown tenant must NOT return the suspended sentinel (must be 404, not 403)")
	}
	if found {
		t.Fatal("unknown tenant must report found=false")
	}
}
