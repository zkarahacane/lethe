package api

import (
	"context"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zkarahacane/lethe/internal/engine"
	"github.com/zkarahacane/lethe/internal/inspect"
	"github.com/zkarahacane/lethe/internal/mapcfg"
	"github.com/zkarahacane/lethe/internal/tenancy"
	"github.com/zkarahacane/lethe/internal/types"
)

// fakeMapping is an in-memory MappingService for the handler tests. It backs the
// config rows (keyed by a (tenant,repo|org) string), the per-tenant bijection
// entries the masked list/reveal read, and captures every call so the tests can
// assert the handler's scoping and that the production store is never written on
// the preview path.
type fakeMapping struct {
	mu sync.Mutex
	// configs keyed by configKey(tenant, repoID-or-nil). A present value is a row;
	// absence is found=false (the inheritance indicator).
	configs map[string]mapcfg.Config
	// entries is the per-tenant bijection (keyed by tenant id) the masked list
	// renders and the reveal resolves. Entry.Original is the real value.
	entries map[string][]types.Entry
	// upsertCalls / revealCalls record mutations + reveals for assertions.
	upsertCalls int
	revealCalls int
}

func newFakeMapping() *fakeMapping {
	return &fakeMapping{
		configs: map[string]mapcfg.Config{},
		entries: map[string][]types.Entry{},
	}
}

// configKey builds the map key for a (tenant, repo|org) config row. A nil repoID
// is the org-default row.
func configKey(tenantID string, repoID *string) string {
	if repoID == nil {
		return tenantID + "|<org>"
	}
	return tenantID + "|" + *repoID
}

func (f *fakeMapping) GetConfig(_ context.Context, tenantID string, repoID *string) (*mapcfg.Config, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	cfg, ok := f.configs[configKey(tenantID, repoID)]
	if !ok {
		return nil, false, nil
	}
	out := cfg
	return &out, true, nil
}

func (f *fakeMapping) UpsertConfig(_ context.Context, tenantID string, repoID *string, cfg mapcfg.Config) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.upsertCalls++
	f.configs[configKey(tenantID, repoID)] = cfg
	return nil
}

func (f *fakeMapping) GetStats(_ context.Context, _, _ string) (*mapcfg.Stats, bool, error) {
	return nil, false, nil
}

func (f *fakeMapping) ListEntries(_ context.Context, tenantID, _ string) ([]types.Entry, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	src := f.entries[tenantID]
	out := make([]types.Entry, len(src))
	copy(out, src)
	return out, nil
}

func (f *fakeMapping) RevealEntry(_ context.Context, tenantID, _, fake string) (string, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.revealCalls++
	for _, e := range f.entries[tenantID] {
		if e.Fake == fake {
			return e.Original, true, nil
		}
	}
	return "", false, nil
}

// withMapping injects a fake MappingService into the test server's Deps.
func withMapping(m MappingService) envOption {
	return func(d *Deps) { d.MappingConfig = m }
}

// newMappingEnv wires a test env with the given fake mapping service + a fake
// audit (so reveal-audit can be asserted), plus a repo in tenant A and one in
// tenant B for the cross-tenant cases. It returns the env, the fakes, and the
// two repo ids.
func newMappingEnv(t *testing.T) (*testEnv, *fakeMapping, *fakeAudit, string, string) {
	t.Helper()
	fm := newFakeMapping()
	fa := newFakeAudit()
	env := newTestEnv(t, withMapping(fm), withAudit(fa))

	ctx := context.Background()
	repoA, err := env.repos.Create(ctx, tenancy.Repo{TenantID: env.tenantA.ID, Path: "team/app", Upstream: "https://git.acme/app.git"})
	require.NoError(t, err)
	repoB, err := env.repos.Create(ctx, tenancy.Repo{TenantID: env.tenantB.ID, Path: "team/app", Upstream: "https://git.globex/app.git"})
	require.NoError(t, err)

	// Seed tenant A's bijection with two entries that carry REAL originals so the
	// masking + reveal contract is exercisable.
	fm.entries[env.tenantA.ID] = []types.Entry{
		{Original: "app.prod.acme.internal", Fake: "atlas.north.local", Category: types.CategoryFQDN},
		{Original: "10.42.3.15", Fake: "10.91.7.22", Category: types.CategoryIPv4},
	}
	return env, fm, fa, repoA.ID, repoB.ID
}

// suspend flips tenant A's status to "suspended" in the backing fake so the
// principal resolved per request carries the suspended status (the requireActiveTenant
// gate reads p.Tenant.Status).
func (env *testEnv) suspendTenantA(t *testing.T) {
	t.Helper()
	env.tenants.mu.Lock()
	defer env.tenants.mu.Unlock()
	ta := env.tenants.data[env.tenantA.ID]
	ta.Status = "suspended"
	env.tenants.data[env.tenantA.ID] = ta
}

// ---------------------------------------------------------------------------
// Masked list (D-07/UI-15)
// ---------------------------------------------------------------------------

func TestMapping_List_AdminOnly_Masked_NoOriginal(t *testing.T) {
	env, _, _, repoA, _ := newMappingEnv(t)

	t.Run("member is forbidden 403", func(t *testing.T) {
		rec := env.do(t, http.MethodGet, "/api/v1/repos/"+repoA+"/mappings", env.memberTok, nil)
		assert.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
	})

	t.Run("admin gets masked list with NO original key", func(t *testing.T) {
		rec := env.do(t, http.MethodGet, "/api/v1/repos/"+repoA+"/mappings", env.adminTok, nil)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

		// The raw body must contain NO real original and no "original" key.
		body := rec.Body.String()
		assert.NotContains(t, body, "app.prod.acme.internal", "list must not leak a real original")
		assert.NotContains(t, body, "10.42.3.15", "list must not leak a real original")
		assert.NotContains(t, body, "\"original\"", "list DTO must have no original key")
		assert.Contains(t, body, "••••••••", "list must show the masked placeholder")

		got := decodeBody[[]mappingEntryDTO](t, rec)
		require.Len(t, got, 2)
		for _, e := range got {
			assert.Equal(t, "••••••••", e.Masked)
			assert.NotEmpty(t, e.Fake)
			assert.Equal(t, e.Fake, e.ID, "id is the fake value")
		}
	})

	t.Run("each entry decoded as a generic map has no original field", func(t *testing.T) {
		rec := env.do(t, http.MethodGet, "/api/v1/repos/"+repoA+"/mappings", env.adminTok, nil)
		require.Equal(t, http.StatusOK, rec.Code)
		raw := decodeBody[[]map[string]any](t, rec)
		require.Len(t, raw, 2)
		for _, m := range raw {
			_, hasOriginal := m["original"]
			assert.False(t, hasOriginal, "no entry may carry an original key")
		}
	})

	t.Run("cross-tenant repo 404", func(t *testing.T) {
		rec := env.do(t, http.MethodGet, "/api/v1/repos/"+repoA+"/mappings", env.otherTok, nil)
		assert.Equal(t, http.StatusNotFound, rec.Code, rec.Body.String())
	})
}

// ---------------------------------------------------------------------------
// Reveal (D-08)
// ---------------------------------------------------------------------------

func TestMapping_Reveal_AdminOnly_ReturnsOriginal_AuditsReveal(t *testing.T) {
	env, _, fa, repoA, repoB := newMappingEnv(t)

	t.Run("member is forbidden 403 and never reaches reveal", func(t *testing.T) {
		rec := env.do(t, http.MethodPost, "/api/v1/repos/"+repoA+"/mappings/atlas.north.local/reveal", env.memberTok, nil)
		assert.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
		assert.NotContains(t, fa.recordedActions(), "mapping.reveal", "a denied member must not produce a reveal audit event")
	})

	t.Run("admin reveals the original and records mapping.reveal", func(t *testing.T) {
		rec := env.do(t, http.MethodPost, "/api/v1/repos/"+repoA+"/mappings/atlas.north.local/reveal", env.adminTok, nil)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		got := decodeBody[revealMappingResponse](t, rec)
		assert.Equal(t, "app.prod.acme.internal", got.Original)
		assert.Contains(t, fa.recordedActions(), "mapping.reveal", "a successful reveal must be audited")
	})

	t.Run("unknown fake 404", func(t *testing.T) {
		rec := env.do(t, http.MethodPost, "/api/v1/repos/"+repoA+"/mappings/nope.unknown.local/reveal", env.adminTok, nil)
		assert.Equal(t, http.StatusNotFound, rec.Code, rec.Body.String())
	})

	t.Run("cross-tenant repo 404", func(t *testing.T) {
		// tenant A admin tries to reveal against tenant B's repo.
		rec := env.do(t, http.MethodPost, "/api/v1/repos/"+repoB+"/mappings/atlas.north.local/reveal", env.adminTok, nil)
		assert.Equal(t, http.StatusNotFound, rec.Code, rec.Body.String())
	})
}

// ---------------------------------------------------------------------------
// Per-repo config (D-02 / MAPCFG-02)
// ---------------------------------------------------------------------------

func TestMapping_RepoConfig_GetSet_Inheritance(t *testing.T) {
	env, fm, _, repoA, repoB := newMappingEnv(t)

	t.Run("repo with no override reports inherited true", func(t *testing.T) {
		rec := env.do(t, http.MethodGet, "/api/v1/repos/"+repoA+"/mapping/config", env.adminTok, nil)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		got := decodeBody[mappingConfigDTO](t, rec)
		assert.True(t, got.Inherited, "a repo with no override row must report inherited=true (SC#1)")
	})

	t.Run("member cannot write config 403", func(t *testing.T) {
		rec := env.do(t, http.MethodPut, "/api/v1/repos/"+repoA+"/mapping/config", env.memberTok,
			mappingConfigDTO{DisabledCategories: []string{"ipv4"}})
		assert.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
	})

	t.Run("admin sets override then GET reports inherited false", func(t *testing.T) {
		rec := env.do(t, http.MethodPut, "/api/v1/repos/"+repoA+"/mapping/config", env.adminTok,
			mappingConfigDTO{DisabledCategories: []string{"ipv4"}, Allowlist: []string{"keep.me.internal"}})
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

		rec = env.do(t, http.MethodGet, "/api/v1/repos/"+repoA+"/mapping/config", env.adminTok, nil)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		got := decodeBody[mappingConfigDTO](t, rec)
		assert.False(t, got.Inherited, "after an override write the repo is no longer inherited")
		assert.Contains(t, got.DisabledCategories, "ipv4")
	})

	t.Run("unknown disabled category 400", func(t *testing.T) {
		rec := env.do(t, http.MethodPut, "/api/v1/repos/"+repoA+"/mapping/config", env.adminTok,
			mappingConfigDTO{DisabledCategories: []string{"not-a-category"}})
		assert.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	})

	t.Run("suspended org config write 403", func(t *testing.T) {
		env.suspendTenantA(t)
		before := fm.upsertCalls
		rec := env.do(t, http.MethodPut, "/api/v1/repos/"+repoA+"/mapping/config", env.adminTok,
			mappingConfigDTO{DisabledCategories: []string{"fqdn"}})
		assert.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
		assert.Equal(t, before, fm.upsertCalls, "a suspended-org write must not persist")
	})

	t.Run("cross-tenant config 404", func(t *testing.T) {
		rec := env.do(t, http.MethodGet, "/api/v1/repos/"+repoB+"/mapping/config", env.adminTok, nil)
		assert.Equal(t, http.StatusNotFound, rec.Code, rec.Body.String())
	})
}

// ---------------------------------------------------------------------------
// Org defaults (MAPCFG-01)
// ---------------------------------------------------------------------------

func TestMapping_OrgDefaults_GetSet(t *testing.T) {
	env, _, _, _, _ := newMappingEnv(t)

	t.Run("member cannot write defaults 403", func(t *testing.T) {
		rec := env.do(t, http.MethodPut, "/api/v1/mapping/defaults", env.memberTok,
			mappingConfigDTO{DisabledCategories: []string{"hostname"}})
		assert.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
	})

	t.Run("admin gets defaults (absent row) then sets and reads back", func(t *testing.T) {
		rec := env.do(t, http.MethodGet, "/api/v1/mapping/defaults", env.adminTok, nil)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

		rec = env.do(t, http.MethodPut, "/api/v1/mapping/defaults", env.adminTok,
			mappingConfigDTO{DisabledCategories: []string{"hostname"}, Scope: "internal-tlds-only"})
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		got := decodeBody[mappingConfigDTO](t, rec)
		assert.Contains(t, got.DisabledCategories, "hostname")
		assert.Equal(t, "internal-tlds-only", got.Scope)
	})

	t.Run("suspended org defaults write 403", func(t *testing.T) {
		env.suspendTenantA(t)
		rec := env.do(t, http.MethodPut, "/api/v1/mapping/defaults", env.adminTok,
			mappingConfigDTO{DisabledCategories: []string{"fqdn"}})
		assert.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
	})
}

// ---------------------------------------------------------------------------
// Dry-run preview (D-09 / SC#5)
// ---------------------------------------------------------------------------

func TestMapping_Preview_GateAndStateless(t *testing.T) {
	env, fm, _, repoA, repoB := newMappingEnv(t)

	// Snapshot the production bijection size: the preview must NEVER grow it (no
	// Put on the production store). The api package builds its own throwaway store
	// for the preview, so the production bijection (fm.entries) is unreachable from
	// the preview path by construction — we assert its length is unchanged as the
	// observable proof.
	prodLenBefore := func() int {
		entries, _ := fm.ListEntries(context.Background(), env.tenantA.ID, repoA)
		return len(entries)
	}

	t.Run("member is forbidden 403", func(t *testing.T) {
		rec := env.do(t, http.MethodPost, "/api/v1/repos/"+repoA+"/mapping/preview", env.memberTok,
			mappingPreviewRequest{Snippet: "app.prod.acme.internal"})
		assert.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
	})

	t.Run("over 50 lines 413 BEFORE any work, production store untouched", func(t *testing.T) {
		before := prodLenBefore()
		// 51 lines, each carrying an FQDN that WOULD be substituted if processed.
		var b strings.Builder
		for i := 0; i < 51; i++ {
			b.WriteString("app.prod.acme.internal\n")
		}
		rec := env.do(t, http.MethodPost, "/api/v1/repos/"+repoA+"/mapping/preview", env.adminTok,
			mappingPreviewRequest{Snippet: b.String()})
		require.Equal(t, http.StatusRequestEntityTooLarge, rec.Code, rec.Body.String())
		// Nothing anonymized, nothing persisted.
		assert.NotContains(t, rec.Body.String(), "anonymized")
		assert.Equal(t, before, prodLenBefore(), "413 path must not touch the production store")
	})

	t.Run("<=50 lines 200 with masked originals + anonymized values; no Put", func(t *testing.T) {
		before := prodLenBefore()
		snippet := "host app.prod.acme.internal at 10.42.3.15\nns payment-service-prod\n"
		rec := env.do(t, http.MethodPost, "/api/v1/repos/"+repoA+"/mapping/preview", env.adminTok,
			mappingPreviewRequest{Snippet: snippet})
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

		got := decodeBody[mappingPreviewResponse](t, rec)
		require.NotEmpty(t, got.Matches, "the snippet has detectable identifiers")

		// The real originals must NEVER appear on the preview path — every match is
		// masked, and the anonymized output replaced the originals.
		body := rec.Body.String()
		assert.NotContains(t, body, "app.prod.acme.internal", "preview must not leak a real original")
		assert.NotContains(t, body, "payment-service-prod", "preview must not leak a real original")
		assert.NotContains(t, got.Anonymized, "app.prod.acme.internal", "anonymized output must replace the original")
		for _, m := range got.Matches {
			assert.Equal(t, "••••••••", m.OriginalMasked, "every preview match masks the original")
			assert.NotEmpty(t, m.Anonymized, "a substituted match carries a fake")
			assert.False(t, m.Allowlisted, "a surviving (substituted) match is not allowlisted")
		}

		// SC#5: the preview persisted NOTHING to the production bijection.
		assert.Equal(t, before, prodLenBefore(), "preview must not Put into the production store")
	})

	t.Run("preview run twice is stable and still persists nothing", func(t *testing.T) {
		before := prodLenBefore()
		snippet := "app.prod.acme.internal\n"
		r1 := env.do(t, http.MethodPost, "/api/v1/repos/"+repoA+"/mapping/preview", env.adminTok,
			mappingPreviewRequest{Snippet: snippet})
		r2 := env.do(t, http.MethodPost, "/api/v1/repos/"+repoA+"/mapping/preview", env.adminTok,
			mappingPreviewRequest{Snippet: snippet})
		require.Equal(t, http.StatusOK, r1.Code)
		require.Equal(t, http.StatusOK, r2.Code)
		a1 := decodeBody[mappingPreviewResponse](t, r1)
		a2 := decodeBody[mappingPreviewResponse](t, r2)
		assert.Equal(t, a1.Anonymized, a2.Anonymized, "deterministic output across runs")
		assert.Equal(t, before, prodLenBefore(), "neither run persisted to the production store")
	})

	t.Run("cross-tenant repo 404", func(t *testing.T) {
		rec := env.do(t, http.MethodPost, "/api/v1/repos/"+repoB+"/mapping/preview", env.adminTok,
			mappingPreviewRequest{Snippet: "app.prod.acme.internal"})
		assert.Equal(t, http.StatusNotFound, rec.Code, rec.Body.String())
	})
}

// ---------------------------------------------------------------------------
// Multi-segment preview parity (Phase 27 / D-02 / API-01)
//
// The dry-run preview must be driven by the store sweep over the SAME decomposed
// rows a freeze would write (compound row + gated bare org-root row), so the
// preview the operator approves equals what the next clone actually produces. A
// Detect-span-driven preview would show a single-span fake (Orgcorp.river) while
// the clone produces the multi-segment substitution (skyhaven.ledger) — that is
// an information-disclosure/repudiation risk (T-27-08): the operator approves on
// false information.
// ---------------------------------------------------------------------------

func TestMapping_Preview_MultiSegment(t *testing.T) {
	env, fm, _, repoA, _ := newMappingEnv(t)

	prodLenBefore := func() int {
		entries, _ := fm.ListEntries(context.Background(), env.tenantA.ID, repoA)
		return len(entries)
	}

	t.Run("compound org identifier is pseudonymized in EVERY segment (no residue)", func(t *testing.T) {
		before := prodLenBefore()
		// A DETECTABLE compound org identifier: the namespace "orgcorp-billing-prod"
		// carries the org root "orgcorp" as its head segment plus a second org
		// segment "billing" (and the convention tail "prod"). The org root also
		// appears bare on the next line. After the multi-segment fix the preview
		// must substitute the org root in EVERY segment AND clean the bare mention —
		// no "orgcorp"/"billing" residue (what the next clone produces, not a
		// single-span artifact).
		snippet := "ns orgcorp-billing-prod\nteam: orgcorp\n"
		rec := env.do(t, http.MethodPost, "/api/v1/repos/"+repoA+"/mapping/preview", env.adminTok,
			mappingPreviewRequest{Snippet: snippet})
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

		got := decodeBody[mappingPreviewResponse](t, rec)
		require.NotEmpty(t, got.Matches, "the snippet has detectable identifiers")

		// No org-token residue in the anonymized output (every segment substituted,
		// bare mention cleaned by the gated bare row).
		assert.NotContains(t, got.Anonymized, "orgcorp",
			"the org root must be pseudonymized in the compound AND the bare mention (multi-segment)")
		assert.NotContains(t, got.Anonymized, "billing",
			"the compound's second org segment must be pseudonymized too (API-01 / SC1)")
		// The convention tail survives verbatim (shape-preserving).
		assert.Contains(t, got.Anonymized, "prod", "the convention segment survives verbatim")
		// The raw original must NEVER appear in the response (leak guard preserved).
		assert.NotContains(t, rec.Body.String(), "orgcorp-billing-prod", "preview must not leak a real original")
		for _, m := range got.Matches {
			assert.Equal(t, maskedValue, m.OriginalMasked, "every preview match masks the original")
		}
		// SC#5: the production bijection is untouched.
		assert.Equal(t, before, prodLenBefore(), "preview must not Put into the production store")
	})

	t.Run("preview == next clone: anonymized output equals engine.Anonymize over the freeze-shape rows", func(t *testing.T) {
		// D-02 parity: drive a throwaway engine over the SAME decomposed rows the
		// preview mints (inspect.PreviewRows = the freeze-shape compound + gated
		// bare rows) and assert the resulting Anonymize output equals the preview's
		// anonymized field byte-for-byte. This is the structural proof that the
		// preview shows what the next clone produces, not a Detect-span artifact.
		snippet := "ns orgcorp-billing-prod\nteam: orgcorp\n"
		rec := env.do(t, http.MethodPost, "/api/v1/repos/"+repoA+"/mapping/preview", env.adminTok,
			mappingPreviewRequest{Snippet: snippet})
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		got := decodeBody[mappingPreviewResponse](t, rec)

		// Rebuild the SAME throwaway pipeline the handler uses: fixed preview secret
		// (no MappingPreviewSecret threaded in this env), default pattern set,
		// in-memory store seeded with the freeze-shape decomposed rows.
		secret := []byte("lethe-preview-throwaway-secret")
		throwaway := newMemStore()
		eng, err := engine.New(secret, throwaway)
		require.NoError(t, err)
		content := []byte(snippet)
		occ, err := eng.Detect(content)
		require.NoError(t, err)
		for _, o := range occ {
			rows, rErr := inspect.PreviewRows(eng, o.Value, o.Category)
			require.NoError(t, rErr)
			for original, fake := range rows {
				require.NoError(t, throwaway.Put(original, fake, o.Category))
			}
		}
		want, err := eng.Anonymize(content)
		require.NoError(t, err)

		assert.Equal(t, string(want), got.Anonymized,
			"preview anonymized output must equal engine.Anonymize over the freeze-shape rows (preview == clone, D-02)")
	})

	t.Run("bare-root gate parity: the preview rows match the freeze shape exactly", func(t *testing.T) {
		// The preview must mint the bare-root row ONLY when freeze would
		// (eligibleBareRoot). inspect.PreviewRows is the single source of truth the
		// preview handler delegates to, so asserting its row set for a detected
		// compound documents the gate parity: a long org root yields a bare row; a
		// convention/short segment does not.
		secret := []byte("lethe-preview-throwaway-secret")
		store := newMemStore()
		eng, err := engine.New(secret, store)
		require.NoError(t, err)

		rows, err := inspect.PreviewRows(eng, "orgcorp-billing-prod", engine.CategoryNamespace)
		require.NoError(t, err)

		// Compound row is always present (the value → its multi-segment fake).
		compoundFake, ok := rows["orgcorp-billing-prod"]
		require.True(t, ok, "the compound row must be present")
		assert.NotContains(t, compoundFake, "orgcorp", "every org segment substituted in the compound")
		assert.NotContains(t, compoundFake, "billing", "every org segment substituted in the compound")
		// Eligible (>=4 runes, org-classified) bare rows present.
		assert.Contains(t, rows, "orgcorp", "the eligible org root gets a bare row (freeze parity)")
		assert.Contains(t, rows, "billing", "the eligible second org segment gets a bare row (freeze parity)")
		// The convention tail "prod" is NOT an org segment → never a bare row.
		assert.NotContains(t, rows, "prod", "a convention segment never yields a bare row")
	})
}

// ---------------------------------------------------------------------------
// Nil mapping service degrades to 503, never panics
// ---------------------------------------------------------------------------

func TestMapping_NilService_503(t *testing.T) {
	env := newTestEnv(t) // no withMapping → Deps.MappingConfig nil
	ctx := context.Background()
	repoA, err := env.repos.Create(ctx, tenancy.Repo{TenantID: env.tenantA.ID, Path: "p", Upstream: "u"})
	require.NoError(t, err)

	rec := env.do(t, http.MethodGet, "/api/v1/repos/"+repoA.ID+"/mappings", env.adminTok, nil)
	assert.Equal(t, http.StatusServiceUnavailable, rec.Code, rec.Body.String())
	assert.False(t, strings.Contains(rec.Body.String(), "panic"))
}
