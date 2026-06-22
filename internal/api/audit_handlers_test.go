package api

import (
	"context"
	"encoding/json"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zkarahacane/lethe/internal/audit"
)

// fakeAudit is an in-memory AuditService for the handler tests. It records every
// Record() call and serves List() from a per-tenant seed map, capturing the
// tenantID List was invoked with so a test can assert the handler always scopes
// to the caller's tenant (cross-tenant isolation).
type fakeAudit struct {
	mu sync.Mutex
	// seed is the canned event set keyed by tenant id; List returns a copy of the
	// matching tenant's slice (no real filtering needed for these handler tests).
	seed map[string][]audit.Event
	// recorded captures every Record() call (mutation-site audit hooks).
	recorded []audit.Event
	// listTenants captures every tenant id List was called with — the cross-tenant
	// assertion checks the handler never passed a tenant other than the caller's.
	listTenants []string
	// recordErr, when set, makes Record return an error (fail-open test).
	recordErr error
}

func newFakeAudit() *fakeAudit {
	return &fakeAudit{seed: map[string][]audit.Event{}}
}

func (f *fakeAudit) Record(_ context.Context, e audit.Event) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.recordErr != nil {
		return f.recordErr
	}
	f.recorded = append(f.recorded, e)
	return nil
}

func (f *fakeAudit) List(_ context.Context, tenantID string, _ audit.Filter) ([]audit.Event, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.listTenants = append(f.listTenants, tenantID)
	out := make([]audit.Event, len(f.seed[tenantID]))
	copy(out, f.seed[tenantID])
	return out, nil
}

func (f *fakeAudit) recordedActions() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]string, 0, len(f.recorded))
	for _, e := range f.recorded {
		out = append(out, e.Action)
	}
	return out
}

// withAudit injects a fake AuditService into the test server's Deps.
func withAudit(a AuditService) envOption {
	return func(d *Deps) { d.Audit = a }
}

// newAuditEnv wires a test env with the given fake audit service and returns both.
func newAuditEnv(t *testing.T, fa *fakeAudit) *testEnv {
	t.Helper()
	return newTestEnv(t, withAudit(fa))
}

func TestAudit_List_AdminOnlyTenantScoped(t *testing.T) {
	fa := newFakeAudit()
	env := newAuditEnv(t, fa)
	now := time.Now().UTC()
	// Seed events for tenant A (visible to admin@acme) and tenant B (must never leak).
	fa.seed[env.tenantA.ID] = []audit.Event{
		{ID: "a1", TenantID: env.tenantA.ID, Plane: audit.PlaneMgmt, Actor: "admin@acme", Action: "user.created", Resource: "u1", Result: audit.ResultOK, CreatedAt: now},
	}
	fa.seed[env.tenantB.ID] = []audit.Event{
		{ID: "b1", TenantID: env.tenantB.ID, Plane: audit.PlaneMgmt, Actor: "admin@globex", Action: "repo.created", Resource: "r1", Result: audit.ResultOK, CreatedAt: now},
	}

	t.Run("admin gets own tenant events 200", func(t *testing.T) {
		rec := env.do(t, http.MethodGet, "/api/v1/audit", env.adminTok, nil)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		got := decodeBody[[]auditEventDTO](t, rec)
		require.Len(t, got, 1)
		assert.Equal(t, "a1", got[0].ID)
		assert.Equal(t, "user.created", got[0].Action)
	})

	t.Run("member is forbidden 403", func(t *testing.T) {
		rec := env.do(t, http.MethodGet, "/api/v1/audit", env.memberTok, nil)
		assert.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
	})

	t.Run("list is always scoped to the caller tenant", func(t *testing.T) {
		// admin@acme called above; the handler must only ever ask for tenant A.
		fa.mu.Lock()
		seen := append([]string(nil), fa.listTenants...)
		fa.mu.Unlock()
		require.NotEmpty(t, seen)
		for _, id := range seen {
			assert.Equal(t, env.tenantA.ID, id, "List must be scoped to the caller's tenant only")
			assert.NotEqual(t, env.tenantB.ID, id)
		}
	})

	t.Run("nil audit service yields empty page 200", func(t *testing.T) {
		envNil := newTestEnv(t) // no Audit wired
		rec := envNil.do(t, http.MethodGet, "/api/v1/audit", envNil.adminTok, nil)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		got := decodeBody[[]auditEventDTO](t, rec)
		assert.Empty(t, got)
	})

	t.Run("bad before time 400", func(t *testing.T) {
		rec := env.do(t, http.MethodGet, "/api/v1/audit?before=not-a-time", env.adminTok, nil)
		assert.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	})
}

func TestAudit_DTO_NoSecret(t *testing.T) {
	fa := newFakeAudit()
	env := newAuditEnv(t, fa)
	fa.seed[env.tenantA.ID] = []audit.Event{
		{ID: "a1", TenantID: env.tenantA.ID, Plane: audit.PlaneMgmt, Actor: "admin@acme", Action: "token.created", Resource: "tok1", Result: audit.ResultOK, CreatedAt: time.Now()},
	}
	rec := env.do(t, http.MethodGet, "/api/v1/audit", env.adminTok, nil)
	require.Equal(t, http.StatusOK, rec.Code)
	body := rec.Body.String()
	assert.NotContains(t, body, "token_hash")
	// A list element must not carry any secret-bearing field.
	list := decodeBody[[]map[string]any](t, rec)
	require.Len(t, list, 1)
	for _, banned := range []string{"token", "hash", "credential", "secret"} {
		_, has := list[0][banned]
		assert.False(t, has, "audit DTO must not carry %q", banned)
	}
}

func TestAudit_Export_CSVFormulaInjection(t *testing.T) {
	fa := newFakeAudit()
	env := newAuditEnv(t, fa)
	now := time.Now().UTC()
	// One event per formula-trigger prefix (SC#3 fixed set: = + - @ \t \r). Each
	// must be NEUTRALIZED so a spreadsheet never evaluates the cell as a formula.
	prefixes := []string{"=cmd", "+danger", "-minus", "@at", "\ttab", "\rcarriage"}
	evs := make([]audit.Event, 0, len(prefixes))
	for i, p := range prefixes {
		evs = append(evs, audit.Event{
			ID: "e" + string(rune('0'+i)), TenantID: env.tenantA.ID, Plane: audit.PlaneMgmt,
			Actor: p, Action: "x.y", Resource: "res", Result: audit.ResultOK, CreatedAt: now,
		})
	}
	fa.seed[env.tenantA.ID] = evs

	rec := env.do(t, http.MethodGet, "/api/v1/audit/export?format=csv", env.adminTok, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Header().Get("Content-Type"), "text/csv")
	assert.Contains(t, rec.Header().Get("Content-Disposition"), "attachment")
	body := rec.Body.String()

	// The printable formula triggers (= + - @) are single-quote-prefixed so a
	// spreadsheet treats the cell as text, not a formula.
	assert.Contains(t, body, "'=cmd")
	assert.Contains(t, body, "'+danger")
	assert.Contains(t, body, "'-minus")
	assert.Contains(t, body, "'@at")

	// The control-byte triggers (\t, \r) are handled by sanitizeAuditText FIRST
	// (D-04): a leading \t/\r is collapsed to a leading SPACE, which on its own
	// disables formula evaluation in every major spreadsheet. The export must
	// therefore contain NEITHER a raw leading \t/\r (the body must not start with
	// the control byte) NOR an evaluated formula. Assert the control byte is gone
	// and the (space-prefixed) text survives.
	assert.NotContains(t, body, "\ttab", "leading tab must be scrubbed (no raw control byte in the CSV)")
	assert.NotContains(t, body, "\rcarriage", "leading carriage return must be scrubbed")
	assert.Contains(t, body, "tab")
	assert.Contains(t, body, "carriage")

	// Belt-and-suspenders: sanitizeCSVField itself prefixes EVERY trigger in the
	// locked set when it is the first byte (the unit-level guarantee SC#3 names).
	for _, trig := range []byte{'=', '+', '-', '@', '\t', '\r'} {
		in := string(trig) + "payload"
		assert.Equal(t, "'"+in, sanitizeCSVField(in), "sanitizeCSVField must quote a leading %q", trig)
	}
}

func TestAudit_Export_Member403(t *testing.T) {
	fa := newFakeAudit()
	env := newAuditEnv(t, fa)
	rec := env.do(t, http.MethodGet, "/api/v1/audit/export?format=csv", env.memberTok, nil)
	assert.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
}

func TestAudit_Export_JSONValid(t *testing.T) {
	fa := newFakeAudit()
	env := newAuditEnv(t, fa)
	fa.seed[env.tenantA.ID] = []audit.Event{
		{ID: "a1", TenantID: env.tenantA.ID, Plane: audit.PlaneMgmt, Actor: "admin@acme", Action: "user.created", Resource: "u1", Result: audit.ResultOK, CreatedAt: time.Now()},
	}
	rec := env.do(t, http.MethodGet, "/api/v1/audit/export?format=json", env.adminTok, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var out []map[string]any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &out), "JSON export must be valid parseable JSON")
	require.Len(t, out, 1)
	assert.Equal(t, "a1", out[0]["id"])
}

func TestAudit_Export_BadFormat400(t *testing.T) {
	fa := newFakeAudit()
	env := newAuditEnv(t, fa)
	rec := env.do(t, http.MethodGet, "/api/v1/audit/export?format=xml", env.adminTok, nil)
	assert.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
}
