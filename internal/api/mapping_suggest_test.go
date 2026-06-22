package api

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zkarahacane/lethe/internal/engine"
	"github.com/zkarahacane/lethe/internal/inspect"
	"github.com/zkarahacane/lethe/internal/tenancy"
	"github.com/zkarahacane/lethe/internal/types"
)

// ---------------------------------------------------------------------------
// fakeSuggest — an in-memory + real-git-repo SuggestService for the handler tests.
//
// It exercises the REAL inspect pipeline end to end: MaterializeWorkTree builds a
// throwaway git repo on disk (init + a commit containing detectable identifiers)
// and EngineForRepo returns a REAL *engine.Engine over an in-memory store (memStore
// from mapping.go), so handleSuggestMapping/handleFreezeMapping run the genuine
// inspect.Inspect/inspect.Freeze code paths without a database or the gateway cache.
// ---------------------------------------------------------------------------

type fakeSuggest struct {
	// store is the per-tenant bijection inspect.Freeze writes to. A single shared
	// store across tenants is fine for these handler tests (they assert behavior,
	// not cross-tenant store isolation, which loadRepoScoped already guards).
	store engine.Store
	// secret seeds the real engine. A fixed secret keeps the fakes deterministic.
	secret []byte
	// content is the file body committed into the materialized work tree. It holds
	// the identifiers inspect must detect (a namespace + an FQDN by default). When
	// buildFiles is set it takes precedence (multi-file work trees).
	content string
	// buildFiles, when non-nil, returns a map of repo-relative path -> body to
	// commit into the materialized work tree (overrides content). Used to build a
	// many-file repo for the output-cap test.
	buildFiles func() map[string]string
	// notMirrored, when true, makes MaterializeWorkTree return ErrRepoNotMirrored
	// (the 409 path).
	notMirrored bool
	// engineErr, when true, makes EngineForRepo return an error (the 500 path) so a
	// handler's error mapping (sanitized message) can be asserted.
	engineErr bool
	// lastWorkTree records the most recent materialized path (for cleanup asserts).
	lastWorkTree string
	// cleaned reports whether the most recent cleanup closure ran.
	cleaned bool
}

func newFakeSuggest() *fakeSuggest {
	return &fakeSuggest{
		store:  newMemStore(),
		secret: []byte("suggest-handler-test-secret-0001"),
		content: "namespace: payment-service-prod\n" +
			"host: app.prod.acme.internal\n",
	}
}

func (f *fakeSuggest) EngineForRepo(_ context.Context, _, _ string) (*engine.Engine, engine.Store, error) {
	if f.engineErr {
		// A sanitized, value-free server-side failure (the handler maps it to 500
		// via s.fail; the message must not echo any infra value).
		return nil, nil, errWith("", os.ErrPermission)
	}
	eng, err := engine.New(f.secret, f.store)
	if err != nil {
		return nil, nil, err
	}
	return eng, f.store, nil
}

func (f *fakeSuggest) MaterializeWorkTree(ctx context.Context, _, _, _, _ string, _ []byte) (string, func(), error) {
	if f.notMirrored {
		return "", nil, ErrRepoNotMirrored
	}
	dir, err := os.MkdirTemp("", "suggest-wt-")
	if err != nil {
		return "", nil, err
	}
	files := map[string]string{"infra.txt": f.content}
	if f.buildFiles != nil {
		files = f.buildFiles()
	}
	if err := buildGitRepoFiles(ctx, dir, files); err != nil {
		_ = os.RemoveAll(dir)
		return "", nil, err
	}
	f.lastWorkTree = dir
	f.cleaned = false
	cleanup := func() {
		f.cleaned = true
		_ = os.RemoveAll(dir)
	}
	return dir, cleanup, nil
}

// buildGitRepo initializes a throwaway git work tree at dir with a single commit
// containing content in infra.txt, so inspect's `git rev-parse --is-inside-work-tree`
// + `git ls-files` + file read all succeed.
func buildGitRepo(ctx context.Context, dir, content string) error {
	return buildGitRepoFiles(ctx, dir, map[string]string{"infra.txt": content})
}

// buildGitRepoFiles initializes a throwaway git work tree at dir and commits every
// (relPath -> body) entry in files in a single commit. The paths are committed in
// sorted order so the resulting `git ls-files` walk is deterministic.
func buildGitRepoFiles(ctx context.Context, dir string, files map[string]string) error {
	run := func(args ...string) error {
		cmd := exec.CommandContext(ctx, "git", args...)
		cmd.Dir = dir
		// Hermetic identity so commit works without operator git config.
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
	rels := make([]string, 0, len(files))
	for rel := range files {
		rels = append(rels, rel)
	}
	sort.Strings(rels)
	for _, rel := range rels {
		abs := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(abs), 0o700); err != nil {
			return err
		}
		if err := os.WriteFile(abs, []byte(files[rel]), 0o600); err != nil {
			return err
		}
		if err := run("add", rel); err != nil {
			return err
		}
	}
	return run("commit", "--quiet", "-m", "infra")
}

func errWith(out string, err error) error {
	if out == "" {
		return err
	}
	return &gitErr{msg: out, err: err}
}

type gitErr struct {
	msg string
	err error
}

func (e *gitErr) Error() string { return e.msg }
func (e *gitErr) Unwrap() error { return e.err }

// withSuggest injects a fake SuggestService into the test server's Deps.
func withSuggest(s SuggestService) envOption {
	return func(d *Deps) { d.Suggest = s }
}

// newSuggestEnv wires a test env with a fake suggest + audit service, plus a repo
// in tenant A and one in tenant B for the cross-tenant case.
func newSuggestEnv(t *testing.T) (*testEnv, *fakeSuggest, *fakeAudit, string, string) {
	t.Helper()
	fs := newFakeSuggest()
	fa := newFakeAudit()
	env := newTestEnv(t, withSuggest(fs), withAudit(fa))

	ctx := context.Background()
	repoA, err := env.repos.Create(ctx, tenancy.Repo{TenantID: env.tenantA.ID, Path: "team/app", Upstream: "https://git.acme/app.git"})
	require.NoError(t, err)
	repoB, err := env.repos.Create(ctx, tenancy.Repo{TenantID: env.tenantB.ID, Path: "team/app", Upstream: "https://git.globex/app.git"})
	require.NoError(t, err)
	return env, fs, fa, repoA.ID, repoB.ID
}

// ---------------------------------------------------------------------------
// Suggest
// ---------------------------------------------------------------------------

func TestSuggest_RunsInspect_NoRealRootLeak(t *testing.T) {
	env, fs, fa, repoA, _ := newSuggestEnv(t)

	rec := env.do(t, "POST", "/api/v1/repos/"+repoA+"/mapping/suggest", env.adminTok, nil)
	require.Equal(t, 200, rec.Code, rec.Body.String())

	body := rec.Body.String()

	// LEAK GUARD: the wire body must NOT carry the real_root key (Entity.RealRoot is
	// json:"-") nor the temp filesystem path (proposal.Repo is the logical path).
	assert.NotContains(t, body, "real_root", "proposal must not serialize RealRoot")
	assert.NotContains(t, body, "RealRoot", "proposal must not serialize RealRoot")
	assert.NotContains(t, body, fs.lastWorkTree, "proposal must not leak the server work-tree path")

	got := decodeBody[inspect.Proposal](t, rec)
	assert.Equal(t, inspect.ProposalVersion, got.Version)
	// proposal.Repo is the LOGICAL registry path, never the temp dir.
	assert.Equal(t, "team/app", got.Repo, "repo must be the logical path, not the fs path")
	require.GreaterOrEqual(t, len(got.Entities), 1, "at least one entity must be proposed")

	// Defensive: confirm no Entity decoded via a generic map carries a real_root key.
	rawMaps := decodeBody[map[string]any](t, rec)
	ents, _ := rawMaps["entities"].([]any)
	require.NotEmpty(t, ents)
	for _, e := range ents {
		m, _ := e.(map[string]any)
		_, hasRoot := m["real_root"]
		assert.False(t, hasRoot, "no entity may carry a real_root key")
	}

	// The materialized work tree was cleaned up on return.
	assert.True(t, fs.cleaned, "the ephemeral work tree must be cleaned up")
	// The suggest action is audited.
	assert.Contains(t, fa.recordedActions(), "mapping.suggest")
}

func TestSuggest_RBAC_MemberForbidden_CrossTenant404(t *testing.T) {
	env, _, _, repoA, repoB := newSuggestEnv(t)

	t.Run("member is forbidden 403", func(t *testing.T) {
		rec := env.do(t, "POST", "/api/v1/repos/"+repoA+"/mapping/suggest", env.memberTok, nil)
		assert.Equal(t, 403, rec.Code, rec.Body.String())
	})

	t.Run("cross-tenant repo 404", func(t *testing.T) {
		// tenant A admin targets tenant B's repo.
		rec := env.do(t, "POST", "/api/v1/repos/"+repoB+"/mapping/suggest", env.adminTok, nil)
		assert.Equal(t, 404, rec.Code, rec.Body.String())
	})
}

func TestSuggest_NotMirrored_409(t *testing.T) {
	env, fs, _, repoA, _ := newSuggestEnv(t)
	fs.notMirrored = true

	rec := env.do(t, "POST", "/api/v1/repos/"+repoA+"/mapping/suggest", env.adminTok, nil)
	require.Equal(t, 409, rec.Code, rec.Body.String())
	// Sanitized hint, no fs path / value leak, not a 500.
	assert.Contains(t, rec.Body.String(), "not yet mirrored")
}

func TestSuggest_NilService_503(t *testing.T) {
	env := newTestEnv(t) // no withSuggest → Deps.Suggest nil
	ctx := context.Background()
	repoA, err := env.repos.Create(ctx, tenancy.Repo{TenantID: env.tenantA.ID, Path: "p", Upstream: "u"})
	require.NoError(t, err)

	rec := env.do(t, "POST", "/api/v1/repos/"+repoA.ID+"/mapping/suggest", env.adminTok, nil)
	assert.Equal(t, 503, rec.Code, rec.Body.String())
	assert.False(t, strings.Contains(rec.Body.String(), "panic"))
}

// ---------------------------------------------------------------------------
// Freeze
// ---------------------------------------------------------------------------

// suggestThenProposal runs the suggest endpoint and returns the decoded proposal
// (with every entity force-checked so Freeze writes them).
func suggestThenProposal(t *testing.T, env *testEnv, adminTok, repoID string) inspect.Proposal {
	t.Helper()
	rec := env.do(t, "POST", "/api/v1/repos/"+repoID+"/mapping/suggest", adminTok, nil)
	require.Equal(t, 200, rec.Code, rec.Body.String())
	p := decodeBody[inspect.Proposal](t, rec)
	require.GreaterOrEqual(t, len(p.Entities), 1)
	for i := range p.Entities {
		p.Entities[i].Checked = true
	}
	return p
}

func TestFreeze_WritesApprovedFakesToStore(t *testing.T) {
	env, fs, fa, repoA, _ := newSuggestEnv(t)

	p := suggestThenProposal(t, env, env.adminTok, repoA)

	rec := env.do(t, "POST", "/api/v1/repos/"+repoA+"/mapping/freeze", env.adminTok, p)
	require.Equal(t, 200, rec.Code, rec.Body.String())
	resp := decodeBody[freezeResponse](t, rec)
	assert.Equal(t, inspect.ProposalVersion, resp.Version)
	assert.GreaterOrEqual(t, resp.Frozen, 1, "at least one candidate must be frozen")

	// Every checked candidate's Value must now resolve to its suggested Fake in the
	// REAL store — the freeze actually wrote the runtime fakes.
	for _, ent := range p.Entities {
		for _, c := range ent.Candidates {
			got, found, err := fs.store.Get(c.Value)
			require.NoError(t, err)
			require.True(t, found, "value %q must be in the store after freeze", c.Value)
			assert.Equal(t, c.Suggestion.Fake, got, "stored fake must match the suggestion")
		}
	}

	assert.Contains(t, fa.recordedActions(), "mapping.suggest.approved")
}

// TestFreeze_SkippedMathExcludesUncheckedCandidates (quick-260612-hyz FIX 3):
// countCheckedCandidates must mirror the freeze gate's per-candidate Checked
// exclusion so `skipped = checked - frozen - refused` stays exact. Re-freezing
// an identical proposal makes every candidate an idempotent no-op (frozen=0,
// refused=0), so `skipped` equals the checked-candidate count EXACTLY — an
// explicitly-unchecked candidate must not inflate it.
func TestFreeze_SkippedMathExcludesUncheckedCandidates(t *testing.T) {
	env, _, _, repoA, _ := newSuggestEnv(t)

	p := suggestThenProposal(t, env, env.adminTok, repoA)

	// First freeze: write everything.
	rec := env.do(t, "POST", "/api/v1/repos/"+repoA+"/mapping/freeze", env.adminTok, p)
	require.Equal(t, 200, rec.Code, rec.Body.String())

	// Count the candidates across checked entities, then explicitly UNCHECK one.
	total := 0
	for i := range p.Entities {
		total += len(p.Entities[i].Candidates)
	}
	require.GreaterOrEqual(t, total, 2, "fixture must yield at least two candidates")
	f := false
	p.Entities[0].Candidates[0].Checked = &f

	// Second freeze: all remaining candidates are idempotent no-ops.
	rec = env.do(t, "POST", "/api/v1/repos/"+repoA+"/mapping/freeze", env.adminTok, p)
	require.Equal(t, 200, rec.Code, rec.Body.String())
	resp := decodeBody[freezeResponse](t, rec)
	assert.Equal(t, 0, resp.Frozen, "an idempotent re-freeze writes nothing")
	assert.Equal(t, 0, resp.Refused)
	assert.Equal(t, total-1, resp.Skipped,
		"skipped must exclude the explicitly-unchecked candidate (exact math)")
}

func TestFreeze_Conflict_409_NoRawValue(t *testing.T) {
	env, fs, _, repoA, _ := newSuggestEnv(t)

	p := suggestThenProposal(t, env, env.adminTok, repoA)
	// Pre-seed the store with the first candidate's value mapped to a DIFFERENT
	// fake, so Freeze detects a conflict on it.
	require.GreaterOrEqual(t, len(p.Entities), 1)
	require.GreaterOrEqual(t, len(p.Entities[0].Candidates), 1)
	conflictVal := p.Entities[0].Candidates[0].Value
	require.NoError(t, fs.store.Put(conflictVal, "deliberately-different-fake", p.Entities[0].Candidates[0].Category))

	rec := env.do(t, "POST", "/api/v1/repos/"+repoA+"/mapping/freeze", env.adminTok, p)
	require.Equal(t, 409, rec.Code, rec.Body.String())
	// The 409 body must carry NO raw infrastructure value (inspect uses opaque refs).
	body := rec.Body.String()
	assert.NotContains(t, body, conflictVal, "conflict body must not leak the raw value")
	assert.NotContains(t, body, "deliberately-different-fake", "conflict body must not leak the existing fake")
}

func TestFreeze_VersionMismatch_400(t *testing.T) {
	env, _, _, repoA, _ := newSuggestEnv(t)

	bad := inspect.Proposal{
		Version: "inspect.v999",
		Repo:    "team/app",
		Entities: []inspect.Entity{{
			ID:      "x",
			Checked: true,
			Candidates: []inspect.Candidate{{
				Value:      "payment-service-prod",
				Category:   types.CategoryNamespace,
				Suggestion: inspect.Suggestion{Fake: "river-cascade-x"},
			}},
		}},
	}
	rec := env.do(t, "POST", "/api/v1/repos/"+repoA+"/mapping/freeze", env.adminTok, bad)
	assert.Equal(t, 400, rec.Code, rec.Body.String())
}

// ---------------------------------------------------------------------------
// Manual-entry freeze (quick-260612-jxb): a checked candidate whose
// Suggestion.Fake is empty gets a server-minted deterministic fake via the
// NON-PERSISTING engine.Propose BEFORE the unchanged inspect.FreezeWithStats —
// so the ecosystem guard, UTF-8 guard, bijection checks, and the freeze-side
// empty-fake backstop are never bypassed by the mint.
// ---------------------------------------------------------------------------

// manualProposal builds the synthetic inspect.v1 proposal the console's
// AddMappingForm posts: one checked entity id "manual" with a single candidate.
func manualProposal(value string, cat types.Category, fake string) inspect.Proposal {
	return inspect.Proposal{
		Version: inspect.ProposalVersion,
		Repo:    "team/app",
		Entities: []inspect.Entity{{
			ID:         "manual",
			Confidence: inspect.ConfidenceHigh,
			Why:        "manual",
			Checked:    true,
			Candidates: []inspect.Candidate{{
				Value:      value,
				Category:   cat,
				Frequency:  1,
				FileSpread: 1,
				Suggestion: inspect.Suggestion{
					Fake:       fake,
					Confidence: inspect.ConfidenceHigh,
					Why:        "manual",
				},
			}},
		}},
	}
}

// storeEntryCount returns the live-store row count (for before/after no-write
// assertions on the refusal and 400 paths).
func storeEntryCount(t *testing.T, store engine.Store) int {
	t.Helper()
	entries, err := store.List()
	require.NoError(t, err)
	return len(entries)
}

func TestFreeze_ManualEmptyFake_MintedAndIdempotent(t *testing.T) {
	env, fs, _, repoA, _ := newSuggestEnv(t)

	p := manualProposal("orgcorp", types.CategoryTerm, "")

	rec := env.do(t, "POST", "/api/v1/repos/"+repoA+"/mapping/freeze", env.adminTok, p)
	require.Equal(t, 200, rec.Code, rec.Body.String())
	resp := decodeBody[freezeResponse](t, rec)
	assert.Equal(t, 1, resp.Frozen, "the minted manual entry must be frozen")
	assert.Equal(t, 0, resp.Refused)

	fake, found, err := fs.store.Get("orgcorp")
	require.NoError(t, err)
	require.True(t, found, "the minted mapping must be in the store")
	assert.NotEmpty(t, fake, "the server must have minted a non-empty fake")

	// Replaying the SAME request is an idempotent no-op: Propose's Get-first
	// returns the persisted fake, freezeRow sees an identical row → skipped.
	// Idempotency here PROVES the mint is deterministic.
	rec = env.do(t, "POST", "/api/v1/repos/"+repoA+"/mapping/freeze", env.adminTok, p)
	require.Equal(t, 200, rec.Code, rec.Body.String())
	resp = decodeBody[freezeResponse](t, rec)
	assert.Equal(t, 0, resp.Frozen, "an idempotent replay writes nothing")
	assert.Equal(t, 1, resp.Skipped, "the deterministic mint makes the replay an exact no-op")
	assert.Equal(t, 0, resp.Refused)

	fake2, _, err := fs.store.Get("orgcorp")
	require.NoError(t, err)
	assert.Equal(t, fake, fake2, "the replay must leave the same fake in place")
}

func TestFreeze_ManualSuppliedFake_StoredVerbatim(t *testing.T) {
	env, fs, _, repoA, _ := newSuggestEnv(t)

	p := manualProposal("orgcorp-billing", types.CategoryTerm, "skyhaven-billing")

	rec := env.do(t, "POST", "/api/v1/repos/"+repoA+"/mapping/freeze", env.adminTok, p)
	require.Equal(t, 200, rec.Code, rec.Body.String())
	resp := decodeBody[freezeResponse](t, rec)
	assert.Equal(t, 1, resp.Frozen)

	got, found, err := fs.store.Get("orgcorp-billing")
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, "skyhaven-billing", got, "a client-supplied fake must be stored VERBATIM")
}

func TestFreeze_ManualEcosystemValue_RefusedStoreUnchanged(t *testing.T) {
	env, fs, _, repoA, _ := newSuggestEnv(t)
	before := storeEntryCount(t, fs.store)

	// "django" is gazetteer/ecosystem noise: the fill loop mints a fake IN
	// MEMORY, but FreezeWithStats' guard refuses the row — minting must not
	// bypass the guard (T-JXB-01).
	p := manualProposal("django", types.CategoryTerm, "")

	rec := env.do(t, "POST", "/api/v1/repos/"+repoA+"/mapping/freeze", env.adminTok, p)
	require.Equal(t, 200, rec.Code, rec.Body.String())
	resp := decodeBody[freezeResponse](t, rec)
	assert.Equal(t, 0, resp.Frozen)
	assert.Equal(t, 1, resp.Refused, "the ecosystem guard must refuse the row")

	assert.Equal(t, before, storeEntryCount(t, fs.store),
		"a refused row must never reach the store — the mint cannot bypass the guard")
	_, found, err := fs.store.Get("django")
	require.NoError(t, err)
	assert.False(t, found)
}

func TestFreeze_ManualUnknownCategory_400StoreUnchanged(t *testing.T) {
	env, fs, _, repoA, _ := newSuggestEnv(t)
	before := storeEntryCount(t, fs.store)

	// A client-chosen unknown category with an empty fake reaches the mint loop:
	// it must map to a sanitized 400 (T-JXB-06) — never a panicking handler
	// goroutine, never a raw-category echo, never a store write.
	p := manualProposal("whatever-value", types.Category("bogus"), "")

	rec := env.do(t, "POST", "/api/v1/repos/"+repoA+"/mapping/freeze", env.adminTok, p)
	require.Equal(t, 400, rec.Code, rec.Body.String())
	assert.NotContains(t, rec.Body.String(), "bogus",
		"the raw client-chosen category must never be echoed")
	assert.Contains(t, rec.Body.String(), "unknown category")

	assert.Equal(t, before, storeEntryCount(t, fs.store), "a 400 must leave the store unchanged")
}

func TestFreeze_RBAC_MemberForbidden_CrossTenant404(t *testing.T) {
	env, _, _, repoA, repoB := newSuggestEnv(t)

	// A minimal valid proposal body (the gates fire before Freeze, so content is
	// irrelevant for the 403/404 cases).
	p := inspect.Proposal{Version: inspect.ProposalVersion, Repo: "team/app", Entities: []inspect.Entity{}}

	t.Run("member is forbidden 403", func(t *testing.T) {
		rec := env.do(t, "POST", "/api/v1/repos/"+repoA+"/mapping/freeze", env.memberTok, p)
		assert.Equal(t, 403, rec.Code, rec.Body.String())
	})

	t.Run("cross-tenant repo 404", func(t *testing.T) {
		rec := env.do(t, "POST", "/api/v1/repos/"+repoB+"/mapping/freeze", env.adminTok, p)
		assert.Equal(t, 404, rec.Code, rec.Body.String())
	})

	t.Run("suspended org write 403", func(t *testing.T) {
		env.suspendTenantA(t)
		rec := env.do(t, "POST", "/api/v1/repos/"+repoA+"/mapping/freeze", env.adminTok, p)
		assert.Equal(t, 403, rec.Code, rec.Body.String())
	})
}
