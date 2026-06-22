package api

import (
	"context"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zkarahacane/lethe/internal/inspect"
	"github.com/zkarahacane/lethe/internal/tenancy"
	"github.com/zkarahacane/lethe/internal/types"
)

// ---------------------------------------------------------------------------
// Whole-repo preview — POST /api/v1/repos/{id}/mapping/preview/repo
//
// These tests reuse the fakeSuggest harness (mapping_suggest_test.go): the REAL
// inspect + engine pipeline runs end to end (MaterializeWorkTree builds a throwaway
// git repo on disk, EngineForRepo returns a real *engine.Engine over an in-memory
// store), so the preview handler exercises the genuine seed-then-sweep against the
// materialized real-upstream work tree without a database or the gateway cache.
//
// Synthetic tokens only (orgcorp / acme-style infra placeholders). The preview must
// never serialize a real original — only the masked •••••••• and the fake.
// ---------------------------------------------------------------------------

const repoPreviewPath = "/api/v1/repos/"

func repoPreviewURL(repoID string) string {
	return repoPreviewPath + repoID + "/mapping/preview/repo"
}

func TestRepoMappingPreview_AdminMaskedOutput(t *testing.T) {
	env, fs, fa, repoA, _ := newSuggestEnv(t)

	// Seed the production store with a frozen mapping for the namespace that the
	// default fakeSuggest content carries, so the store-driven sweep changes a line.
	require.NoError(t, fs.store.Put("payment-service-prod", "river-cascade-staging", types.CategoryNamespace))

	rec := env.do(t, "POST", repoPreviewURL(repoA), env.adminTok, nil)
	require.Equal(t, 200, rec.Code, rec.Body.String())

	resp := decodeBody[repoPreviewResponse](t, rec)
	require.GreaterOrEqual(t, len(resp.Files), 1, "at least one changed file must be reported")

	body := rec.Body.String()

	// MASKED discipline: the masked token and the fake appear; the real original NEVER does.
	assert.Contains(t, body, maskedValue, "every occurrence masks the original")
	assert.Contains(t, body, "river-cascade-staging", "the fake is shown")
	assert.NotContains(t, body, "payment-service-prod", "the real original must never appear in the body")

	// The response never carries the full anonymized repo body — only changed-file
	// + masked line ranges. No raw file content key.
	assert.NotContains(t, body, "anonymized\"", "the repo preview must not serialize the full anonymized body")

	// The masked occurrences carry a line number and the fake.
	var sawOccurrence bool
	for _, f := range resp.Files {
		assert.NotEmpty(t, f.Path, "each file carries a logical path")
		assert.NotContains(t, f.Path, fs.lastWorkTree, "no server fs path may leak in the file path")
		assert.Equal(t, len(f.Changes), f.ChangeCount, "ChangeCount must equal the rendered change rows")
		for _, c := range f.Changes {
			assert.Greater(t, c.Line, 0, "each change carries a 1-based line number")
			assert.Equal(t, maskedValue, c.OriginalMasked, "the original is masked")
			assert.NotEmpty(t, c.Fake, "the fake is present")
			sawOccurrence = true
		}
	}
	assert.True(t, sawOccurrence, "at least one masked occurrence must be reported")

	// The ephemeral work tree was cleaned up.
	assert.True(t, fs.cleaned, "the materialized work tree must be cleaned up")
	// The preview is audited.
	assert.Contains(t, fa.recordedActions(), "mapping.preview.repo")
}

func TestRepoMappingPreview_StoreNotMutated(t *testing.T) {
	env, fs, _, repoA, _ := newSuggestEnv(t)
	require.NoError(t, fs.store.Put("payment-service-prod", "river-cascade-staging", types.CategoryNamespace))

	before, err := fs.store.List()
	require.NoError(t, err)

	rec := env.do(t, "POST", repoPreviewURL(repoA), env.adminTok, nil)
	require.Equal(t, 200, rec.Code, rec.Body.String())

	after, err := fs.store.List()
	require.NoError(t, err)
	assert.Equal(t, len(before), len(after), "the production store must NOT be mutated by a preview (no Put)")
}

func TestRepoMappingPreview_NothingChanges_EmptyFiles(t *testing.T) {
	// An EMPTY production store means the store-driven sweep substitutes nothing —
	// the preview returns 200 with zero changed files (the "nothing will be
	// anonymized" state), and the store stays empty.
	env, fs, _, repoA, _ := newSuggestEnv(t)

	rec := env.do(t, "POST", repoPreviewURL(repoA), env.adminTok, nil)
	require.Equal(t, 200, rec.Code, rec.Body.String())

	resp := decodeBody[repoPreviewResponse](t, rec)
	assert.Empty(t, resp.Files, "an empty table changes nothing")
	assert.False(t, resp.CapHit, "no cap hit on an empty result")

	entries, err := fs.store.List()
	require.NoError(t, err)
	assert.Empty(t, entries, "the preview must not seed the production store")
}

func TestRepoMappingPreview_CapHit(t *testing.T) {
	env, fs, _, repoA, _ := newSuggestEnv(t)

	// Build a work tree with MORE than the file cap of changed files, each
	// containing the frozen original so the sweep changes every one of them.
	totalFiles := repoPreviewMaxFiles + 25
	fs.buildFiles = func() map[string]string {
		files := make(map[string]string, totalFiles)
		for i := 0; i < totalFiles; i++ {
			files[fileName(i)] = "namespace: payment-service-prod\n"
		}
		return files
	}

	require.NoError(t, fs.store.Put("payment-service-prod", "river-cascade-staging", types.CategoryNamespace))

	rec := env.do(t, "POST", repoPreviewURL(repoA), env.adminTok, nil)
	require.Equal(t, 200, rec.Code, rec.Body.String())

	resp := decodeBody[repoPreviewResponse](t, rec)
	assert.True(t, resp.CapHit, "the cap-hit flag must be set when more than the file cap change")
	assert.LessOrEqual(t, len(resp.Files), repoPreviewMaxFiles, "at most the file cap entries are serialized")
	assert.GreaterOrEqual(t, resp.TotalChangedFiles, totalFiles, "the TRUE total must be reported (no silent truncation)")
}

func TestRepoMappingPreview_RBAC_MemberForbidden_CrossTenant404(t *testing.T) {
	env, _, _, repoA, repoB := newSuggestEnv(t)

	t.Run("member is forbidden 403", func(t *testing.T) {
		rec := env.do(t, "POST", repoPreviewURL(repoA), env.memberTok, nil)
		assert.Equal(t, 403, rec.Code, rec.Body.String())
	})

	t.Run("cross-tenant repo 404", func(t *testing.T) {
		rec := env.do(t, "POST", repoPreviewURL(repoB), env.adminTok, nil)
		assert.Equal(t, 404, rec.Code, rec.Body.String())
	})
}

func TestRepoMappingPreview_NotMirrored_409(t *testing.T) {
	env, fs, _, repoA, _ := newSuggestEnv(t)
	fs.notMirrored = true

	rec := env.do(t, "POST", repoPreviewURL(repoA), env.adminTok, nil)
	require.Equal(t, 409, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), "not yet mirrored")
}

func TestRepoMappingPreview_NilService_503(t *testing.T) {
	env := newTestEnv(t) // no withSuggest → Deps.Suggest nil
	ctx := context.Background()
	repo, err := env.repos.Create(ctx, tenancy.Repo{TenantID: env.tenantA.ID, Path: "team/app", Upstream: "https://git.acme/app.git"})
	require.NoError(t, err)

	rec := env.do(t, "POST", repoPreviewURL(repo.ID), env.adminTok, nil)
	assert.Equal(t, 503, rec.Code, rec.Body.String())
	assert.False(t, strings.Contains(rec.Body.String(), "panic"))
}

// fileName builds a deterministic repo-relative path for the i-th synthetic file.
func fileName(i int) string {
	return "dir/file_" + itoa(i) + ".txt"
}

func itoa(i int) string {
	return strconv.Itoa(i)
}

func TestRepoMappingPreview_ErrorPath_NoRawValue(t *testing.T) {
	// Force an EngineForRepo failure and assert the body is a sanitized, opaque
	// message (no raw infra value, no internal detail).
	env, fs, _, repoA, _ := newSuggestEnv(t)
	fs.engineErr = true

	rec := env.do(t, "POST", repoPreviewURL(repoA), env.adminTok, nil)
	require.GreaterOrEqual(t, rec.Code, 500, rec.Body.String())
	body := rec.Body.String()
	assert.NotContains(t, body, "payment-service-prod", "no raw original in an error message")
	assert.NotContains(t, body, "app.prod.acme.internal", "no raw infra value in an error message")
}

// ---------------------------------------------------------------------------
// Freeze refused-count surface (Task 2)
// ---------------------------------------------------------------------------

func TestFreeze_SurfacesRefusedCount(t *testing.T) {
	env, fs, _, repoA, _ := newSuggestEnv(t)

	p := suggestThenProposal(t, env, env.adminTok, repoA)

	// Inject an ecosystem/import-derived candidate into the approved set: the
	// freeze-side guard (isEcosystemDerivedCandidate, Plan 01) must REFUSE it
	// (continue, Refused++) while still freezing every legit org token.
	p.Entities = append(p.Entities, inspect.Entity{
		ID:      "eco",
		Checked: true,
		Candidates: []inspect.Candidate{{
			Value:      "microsoft",
			Category:   types.CategoryTerm,
			Suggestion: inspect.Suggestion{Fake: "should-never-be-frozen"},
		}},
	})

	rec := env.do(t, "POST", "/api/v1/repos/"+repoA+"/mapping/freeze", env.adminTok, p)
	require.Equal(t, 200, rec.Code, rec.Body.String())

	resp := decodeBody[freezeResponse](t, rec)
	assert.GreaterOrEqual(t, resp.Refused, 1, "the ecosystem-derived row must be refused and surfaced")

	// The refused ecosystem term was NOT written to the store.
	_, found, err := fs.store.Get("microsoft")
	require.NoError(t, err)
	assert.False(t, found, "a refused ecosystem term must never reach the store")

	// The legit org rows were still frozen.
	assert.GreaterOrEqual(t, resp.Frozen, 1, "legit org rows are still frozen alongside a refused term")
}

func TestFreeze_RefusedZero_WhenNoEcosystemTerm(t *testing.T) {
	env, _, _, repoA, _ := newSuggestEnv(t)

	p := suggestThenProposal(t, env, env.adminTok, repoA)

	rec := env.do(t, "POST", "/api/v1/repos/"+repoA+"/mapping/freeze", env.adminTok, p)
	require.Equal(t, 200, rec.Code, rec.Body.String())

	resp := decodeBody[freezeResponse](t, rec)
	assert.Equal(t, 0, resp.Refused, "Refused is 0 (field always present) when no row is refused")
}
