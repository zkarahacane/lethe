package api

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zkarahacane/lethe/internal/engine"
	"github.com/zkarahacane/lethe/internal/inspect"
	"github.com/zkarahacane/lethe/internal/letheignore"
	"github.com/zkarahacane/lethe/internal/tenancy"
)

// ---------------------------------------------------------------------------
// fakeIgnore — an in-memory IgnoreService for the handler + suggest-plumbing
// tests. It backs the pattern set keyed by (tenant|repo|purpose), enforces
// PUT-replace semantics (ReplacePatterns makes the set exactly the cleaned
// input), returns sorted on List, and captures the args of the most recent
// ListPatterns call so the suggest-plumbing test can assert the handler loaded
// the repo's globs.
// ---------------------------------------------------------------------------

type fakeIgnore struct {
	mu sync.Mutex
	// sets keyed by ignoreKey(tenant, repo, purpose) -> sorted, cleaned patterns.
	sets map[string][]string
	// listArgs records the (tenant, repo, purpose) of every ListPatterns call.
	listArgs []ignoreCall
	// replaceCalls counts ReplacePatterns invocations.
	replaceCalls int
	// listErr / replaceErr, when set, make the respective method return an error.
	listErr    error
	replaceErr error
}

type ignoreCall struct{ tenant, repo, purpose string }

func newFakeIgnore() *fakeIgnore { return &fakeIgnore{sets: map[string][]string{}} }

func ignoreKey(tenantID, repoID, purpose string) string {
	return tenantID + "|" + repoID + "|" + purpose
}

func (f *fakeIgnore) ListPatterns(_ context.Context, tenantID, repoID, purpose string) ([]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.listArgs = append(f.listArgs, ignoreCall{tenantID, repoID, purpose})
	if f.listErr != nil {
		return nil, f.listErr
	}
	src := f.sets[ignoreKey(tenantID, repoID, purpose)]
	out := make([]string, len(src))
	copy(out, src)
	return out, nil
}

// ReplacePatterns mirrors the real store: it cleans (trim + drop-empty + dedupe +
// sort) and makes the set EXACTLY the cleaned input.
func (f *fakeIgnore) ReplacePatterns(_ context.Context, tenantID, repoID, purpose string, patterns []string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.replaceCalls++
	if f.replaceErr != nil {
		return f.replaceErr
	}
	seen := map[string]struct{}{}
	clean := make([]string, 0, len(patterns))
	for _, p := range patterns {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		if _, dup := seen[p]; dup {
			continue
		}
		seen[p] = struct{}{}
		clean = append(clean, p)
	}
	// Sorted to match the store's canonical order.
	for i := 0; i < len(clean); i++ {
		for j := i + 1; j < len(clean); j++ {
			if clean[j] < clean[i] {
				clean[i], clean[j] = clean[j], clean[i]
			}
		}
	}
	f.sets[ignoreKey(tenantID, repoID, purpose)] = clean
	return nil
}

func (f *fakeIgnore) lastListCall() (ignoreCall, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.listArgs) == 0 {
		return ignoreCall{}, false
	}
	return f.listArgs[len(f.listArgs)-1], true
}

// withIgnore injects a fake IgnoreService into the test server's Deps.
func withIgnore(ig IgnoreService) envOption {
	return func(d *Deps) { d.Ignore = ig }
}

// newIgnoreEnv wires a test env with a fake ignore + fake audit service, plus a
// repo in tenant A and one in tenant B for the cross-tenant case.
func newIgnoreEnv(t *testing.T) (*testEnv, *fakeIgnore, *fakeAudit, string, string) {
	t.Helper()
	fi := newFakeIgnore()
	fa := newFakeAudit()
	env := newTestEnv(t, withIgnore(fi), withAudit(fa))

	ctx := context.Background()
	repoA, err := env.repos.Create(ctx, tenancy.Repo{TenantID: env.tenantA.ID, Path: "team/app", Upstream: "https://git.acme/app.git"})
	require.NoError(t, err)
	repoB, err := env.repos.Create(ctx, tenancy.Repo{TenantID: env.tenantB.ID, Path: "team/app", Upstream: "https://git.globex/app.git"})
	require.NoError(t, err)
	return env, fi, fa, repoA.ID, repoB.ID
}

// ---------------------------------------------------------------------------
// GET / PUT contract
// ---------------------------------------------------------------------------

func TestLetheignore_Get_Empty(t *testing.T) {
	env, _, _, repoA, _ := newIgnoreEnv(t)

	rec := env.do(t, "GET", "/api/v1/repos/"+repoA+"/letheignore", env.adminTok, nil)
	require.Equal(t, 200, rec.Code, rec.Body.String())
	got := decodeBody[letheignoreDTO](t, rec)
	// Empty must serialize as [] (non-nil), never null.
	assert.NotNil(t, got.Patterns)
	assert.Empty(t, got.Patterns)
	assert.Contains(t, rec.Body.String(), `"patterns":[]`)
}

func TestLetheignore_PutReplace_GetReturnsSorted(t *testing.T) {
	env, fi, fa, repoA, _ := newIgnoreEnv(t)

	// PUT an unsorted set with a duplicate and a blank — all normalized away.
	rec := env.do(t, "PUT", "/api/v1/repos/"+repoA+"/letheignore", env.adminTok,
		letheignoreDTO{Patterns: []string{"vendor/**", "**/*.lock", "vendor/**", "  ", "Dockerfile*"}})
	require.Equal(t, 200, rec.Code, rec.Body.String())

	// The PUT response echoes the saved, sorted, de-duplicated set.
	put := decodeBody[letheignoreDTO](t, rec)
	assert.Equal(t, []string{"**/*.lock", "Dockerfile*", "vendor/**"}, put.Patterns)

	// GET returns the same sorted set.
	rec = env.do(t, "GET", "/api/v1/repos/"+repoA+"/letheignore", env.adminTok, nil)
	require.Equal(t, 200, rec.Code, rec.Body.String())
	got := decodeBody[letheignoreDTO](t, rec)
	assert.Equal(t, []string{"**/*.lock", "Dockerfile*", "vendor/**"}, got.Patterns)

	// The store wrote purpose='analysis'.
	assert.Equal(t, []string{"**/*.lock", "Dockerfile*", "vendor/**"},
		fi.sets[ignoreKey(env.tenantA.ID, repoA, letheignore.PurposeAnalysis)])
	// The write was audited.
	assert.Contains(t, fa.recordedActions(), "letheignore.updated")
}

func TestLetheignore_Put_Idempotent(t *testing.T) {
	env, _, _, repoA, _ := newIgnoreEnv(t)

	body := letheignoreDTO{Patterns: []string{"vendor/**", "**/*.lock"}}

	rec1 := env.do(t, "PUT", "/api/v1/repos/"+repoA+"/letheignore", env.adminTok, body)
	require.Equal(t, 200, rec1.Code, rec1.Body.String())
	first := decodeBody[letheignoreDTO](t, rec1)

	rec2 := env.do(t, "PUT", "/api/v1/repos/"+repoA+"/letheignore", env.adminTok, body)
	require.Equal(t, 200, rec2.Code, rec2.Body.String())
	second := decodeBody[letheignoreDTO](t, rec2)

	// Same input → same persisted set (no growth, stable order).
	assert.Equal(t, first.Patterns, second.Patterns)
	assert.Equal(t, []string{"**/*.lock", "vendor/**"}, second.Patterns)
}

func TestLetheignore_Put_EmptyClearsSet(t *testing.T) {
	env, _, _, repoA, _ := newIgnoreEnv(t)

	// Seed a set, then PUT an empty set to clear it (PUT-replace semantics).
	_ = env.do(t, "PUT", "/api/v1/repos/"+repoA+"/letheignore", env.adminTok,
		letheignoreDTO{Patterns: []string{"vendor/**"}})

	rec := env.do(t, "PUT", "/api/v1/repos/"+repoA+"/letheignore", env.adminTok,
		letheignoreDTO{Patterns: []string{}})
	require.Equal(t, 200, rec.Code, rec.Body.String())
	got := decodeBody[letheignoreDTO](t, rec)
	assert.Empty(t, got.Patterns)
	assert.NotNil(t, got.Patterns)
}

// ---------------------------------------------------------------------------
// RBAC + scoping
// ---------------------------------------------------------------------------

func TestLetheignore_RBAC_MemberForbidden_CrossTenant404(t *testing.T) {
	env, _, _, repoA, repoB := newIgnoreEnv(t)

	t.Run("member GET forbidden 403", func(t *testing.T) {
		rec := env.do(t, "GET", "/api/v1/repos/"+repoA+"/letheignore", env.memberTok, nil)
		assert.Equal(t, 403, rec.Code, rec.Body.String())
	})

	t.Run("member PUT forbidden 403", func(t *testing.T) {
		rec := env.do(t, "PUT", "/api/v1/repos/"+repoA+"/letheignore", env.memberTok,
			letheignoreDTO{Patterns: []string{"vendor/**"}})
		assert.Equal(t, 403, rec.Code, rec.Body.String())
	})

	t.Run("cross-tenant GET 404", func(t *testing.T) {
		rec := env.do(t, "GET", "/api/v1/repos/"+repoB+"/letheignore", env.adminTok, nil)
		assert.Equal(t, 404, rec.Code, rec.Body.String())
	})

	t.Run("cross-tenant PUT 404", func(t *testing.T) {
		rec := env.do(t, "PUT", "/api/v1/repos/"+repoB+"/letheignore", env.adminTok,
			letheignoreDTO{Patterns: []string{"vendor/**"}})
		assert.Equal(t, 404, rec.Code, rec.Body.String())
	})

	t.Run("suspended org PUT 403", func(t *testing.T) {
		env.suspendTenantA(t)
		rec := env.do(t, "PUT", "/api/v1/repos/"+repoA+"/letheignore", env.adminTok,
			letheignoreDTO{Patterns: []string{"vendor/**"}})
		assert.Equal(t, 403, rec.Code, rec.Body.String())
	})
}

func TestLetheignore_NilService_503(t *testing.T) {
	env := newTestEnv(t) // no withIgnore → Deps.Ignore nil
	ctx := context.Background()
	repoA, err := env.repos.Create(ctx, tenancy.Repo{TenantID: env.tenantA.ID, Path: "p", Upstream: "u"})
	require.NoError(t, err)

	rec := env.do(t, "GET", "/api/v1/repos/"+repoA.ID+"/letheignore", env.adminTok, nil)
	assert.Equal(t, 503, rec.Code, rec.Body.String())
	assert.False(t, strings.Contains(rec.Body.String(), "panic"))
}

// ---------------------------------------------------------------------------
// Input validation
// ---------------------------------------------------------------------------

func TestLetheignore_Put_Validation(t *testing.T) {
	env, _, _, repoA, _ := newIgnoreEnv(t)

	t.Run("too many patterns 400", func(t *testing.T) {
		big := make([]string, letheignore.MaxPatterns+1)
		for i := range big {
			big[i] = "p" + strings.Repeat("x", 3) + string(rune('a'+i%26))
		}
		rec := env.do(t, "PUT", "/api/v1/repos/"+repoA+"/letheignore", env.adminTok,
			letheignoreDTO{Patterns: big})
		assert.Equal(t, 400, rec.Code, rec.Body.String())
	})

	t.Run("oversized single pattern 400", func(t *testing.T) {
		rec := env.do(t, "PUT", "/api/v1/repos/"+repoA+"/letheignore", env.adminTok,
			letheignoreDTO{Patterns: []string{strings.Repeat("a", letheignore.MaxPatternLen+1)}})
		assert.Equal(t, 400, rec.Code, rec.Body.String())
	})

	t.Run("control char 400", func(t *testing.T) {
		rec := env.do(t, "PUT", "/api/v1/repos/"+repoA+"/letheignore", env.adminTok,
			letheignoreDTO{Patterns: []string{"vendor/\x00evil"}})
		assert.Equal(t, 400, rec.Code, rec.Body.String())
	})
}

// ---------------------------------------------------------------------------
// Suggest plumbing — the ignore globs reach inspect.Options.IgnoreGlobs and a
// file matching an ignore glob is skipped end-to-end.
// ---------------------------------------------------------------------------

// twoFileSuggest is a SuggestService that materializes a git work tree with TWO
// committed files: a root file (always scanned) and a vendored file under
// vendor/ (skipped when "vendor/**" is configured). Each file carries a DISTINCT
// detectable namespace so the test can assert the vendored one's candidate
// disappears once the glob is applied.
type twoFileSuggest struct {
	secret      []byte
	rootContent string
	vendContent string
	store       engine.Store
}

func newTwoFileSuggest() *twoFileSuggest {
	return &twoFileSuggest{
		secret:      []byte("letheignore-suggest-test-secret-1"),
		rootContent: "namespace: payment-service-prod\n",
		vendContent: "namespace: vendored-thing-staging\n",
		store:       newMemStore(),
	}
}

func (f *twoFileSuggest) EngineForRepo(_ context.Context, _, _ string) (*engine.Engine, engine.Store, error) {
	eng, err := engine.New(f.secret, f.store)
	if err != nil {
		return nil, nil, err
	}
	return eng, f.store, nil
}

func (f *twoFileSuggest) MaterializeWorkTree(ctx context.Context, _, _, _, _ string, _ []byte) (string, func(), error) {
	dir, err := os.MkdirTemp("", "letheignore-wt-")
	if err != nil {
		return "", nil, err
	}
	if err := buildTwoFileRepo(ctx, dir, f.rootContent, f.vendContent); err != nil {
		_ = os.RemoveAll(dir)
		return "", nil, err
	}
	return dir, func() { _ = os.RemoveAll(dir) }, nil
}

// buildTwoFileRepo inits a git work tree with root.txt and vendor/lib.txt, each
// committed so inspect's `git ls-files` enumerates both.
func buildTwoFileRepo(ctx context.Context, dir, rootContent, vendContent string) error {
	run := func(args ...string) error {
		cmd := exec.CommandContext(ctx, "git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t",
			"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			return errWith(string(out), err)
		}
		return nil
	}
	if err := run("init", "--quiet"); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dir, "root.txt"), []byte(rootContent), 0o600); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Join(dir, "vendor"), 0o700); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dir, "vendor", "lib.txt"), []byte(vendContent), 0o600); err != nil {
		return err
	}
	if err := run("add", "-A"); err != nil {
		return err
	}
	return run("commit", "--quiet", "-m", "two files")
}

// proposalContainsValue reports whether any candidate in the proposal has Value v.
func proposalContainsValue(p inspect.Proposal, v string) bool {
	for _, ent := range p.Entities {
		for _, c := range ent.Candidates {
			if c.Value == v {
				return true
			}
		}
	}
	return false
}

func TestSuggest_FeedsIgnoreGlobs_SkipsMatchingFile(t *testing.T) {
	fs := newTwoFileSuggest()
	fi := newFakeIgnore()
	env := newTestEnv(t, withSuggest(fs), withIgnore(fi), withAudit(newFakeAudit()))

	ctx := context.Background()
	repo, err := env.repos.Create(ctx, tenancy.Repo{TenantID: env.tenantA.ID, Path: "team/app", Upstream: "u"})
	require.NoError(t, err)

	// Baseline: with NO ignore globs, the vendored namespace IS proposed.
	rec := env.do(t, "POST", "/api/v1/repos/"+repo.ID+"/mapping/suggest", env.adminTok, nil)
	require.Equal(t, 200, rec.Code, rec.Body.String())
	base := decodeBody[inspect.Proposal](t, rec)
	assert.True(t, proposalContainsValue(base, "payment-service-prod"), "root namespace must be proposed")
	assert.True(t, proposalContainsValue(base, "vendored-thing-staging"), "vendored namespace proposed without ignore")

	// The suggest handler loaded the repo's analysis-purpose globs (the plumbing).
	last, ok := fi.lastListCall()
	require.True(t, ok, "suggest must consult the letheignore store")
	assert.Equal(t, ignoreCall{env.tenantA.ID, repo.ID, letheignore.PurposeAnalysis}, last)

	// Now configure "vendor/**" and re-run: the vendored namespace must vanish, the
	// root one must remain — proving the globs reached inspect.Options.IgnoreGlobs.
	require.NoError(t, fi.ReplacePatterns(ctx, env.tenantA.ID, repo.ID, letheignore.PurposeAnalysis, []string{"vendor/**"}))

	rec = env.do(t, "POST", "/api/v1/repos/"+repo.ID+"/mapping/suggest", env.adminTok, nil)
	require.Equal(t, 200, rec.Code, rec.Body.String())
	filtered := decodeBody[inspect.Proposal](t, rec)
	assert.True(t, proposalContainsValue(filtered, "payment-service-prod"), "root namespace still proposed")
	assert.False(t, proposalContainsValue(filtered, "vendored-thing-staging"),
		"vendored namespace must be skipped when vendor/** is ignored")
}

// TestSuggest_NilIgnore_StillRuns proves the ignore seam is fail-open on suggest:
// with Deps.Ignore nil, suggest still runs (no globs, full scan).
func TestSuggest_NilIgnore_StillRuns(t *testing.T) {
	fs := newTwoFileSuggest()
	env := newTestEnv(t, withSuggest(fs), withAudit(newFakeAudit())) // no withIgnore

	ctx := context.Background()
	repo, err := env.repos.Create(ctx, tenancy.Repo{TenantID: env.tenantA.ID, Path: "team/app", Upstream: "u"})
	require.NoError(t, err)

	rec := env.do(t, "POST", "/api/v1/repos/"+repo.ID+"/mapping/suggest", env.adminTok, nil)
	require.Equal(t, 200, rec.Code, rec.Body.String())
	p := decodeBody[inspect.Proposal](t, rec)
	// Full scan: both namespaces present.
	assert.True(t, proposalContainsValue(p, "payment-service-prod"))
	assert.True(t, proposalContainsValue(p, "vendored-thing-staging"))
}
