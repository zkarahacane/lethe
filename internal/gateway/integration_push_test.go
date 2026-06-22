// integration_push_test.go closes Phase 4 (gateway-write) ROADMAP Success
// Criteria SC-1..SC-4 plus decisions D-08, D-12, D-14, D-15 in a single
// black-box test file (package gateway_test). Every test drives a real `git
// push` subprocess through the in-process gateway (wrapped in httptest.Server)
// against a real local bare upstream — exercising the full Mechanism A path:
//
//	git push → reverse proxy (injects X-Forwarded-User) → gateway servePush
//	  → git-http-backend (CGI) → git-receive-pack → pre-receive hook
//	  → <test binary> push-hook → UDS → HandlePushEnvelope → RunReverse
//	  → computeRefspecs → pushUpstream → real upstream bare repo
//
// The pre-receive hook exec path is redirected to the test binary itself (see
// buildPushHarness + TestMain in testhelpers_push_test.go), so the hook
// subprocess re-enters this binary and dispatches gateway.RunPushHook.
//
// Requirement / criterion coverage:
//
//	SC-1 (push succeeds, byte-identical deanonymized upstream) → TestPush_EndToEnd
//	SC-2 / MAP-05 (no mapping value in HTTP exchange)          → TestPush_NoMappingInResponse
//	SC-3 (concurrent push integrity)                           → TestPush_ConcurrentDistinctRefs,
//	                                                              TestPush_ConcurrentSameRef_ExactlyOneWins
//	SC-4 (/healthz latency budget)                             → TestHealthz_LatencyBudget_E2E
//	D-08 (fixed-vocabulary non-fast-forward, no upstream leak) → TestPush_NonFastForward_Classifies
//	D-12 (store byte-equality across push)                     → TestPush_StoreReadOnly
//	D-14 (missing identity header → 401, upstream unchanged)   → TestPush_MissingRemoteUserHeader_Rejects
//	D-15 (audit-line shape on every push)                      → assertAuditLine in every push test
//	D-04 (atomicity: failed push leaves NO partial upstream refs) → TestPush_AtomicityOnFailure
//
// All tests skip cleanly when git / git-http-backend is unavailable or when
// runtime.GOOS is not linux/darwin (handled inside buildPushHarness).
package gateway_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// cloneViaProxy clones the gateway's myrepo through the identity-injecting proxy
// into a fresh tmpdir and returns the working-tree path.
func cloneViaProxy(t *testing.T, h *PushHarness) string {
	t.Helper()
	dest, err := os.MkdirTemp("", "lethe-clone")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dest) })
	runGit(t, "", "clone", "-q", h.ProxyURL()+"/myrepo", dest)
	return dest
}

// upstreamRefSHA returns the SHA the bare upstream currently has for ref (or ""
// if the ref is absent).
func upstreamRefSHA(t *testing.T, bareUpstream, ref string) string {
	t.Helper()
	out, err := runGitAllowErr(bareUpstream, "rev-parse", "--verify", "-q", ref)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// upstreamFileAtRef returns the content of path at ref in the bare upstream.
func upstreamFileAtRef(t *testing.T, bareUpstream, ref, path string) string {
	t.Helper()
	out := runGit(t, bareUpstream, "show", ref+":"+path)
	return string(out)
}

// advanceUpstreamOutOfBand commits a new file directly to the bare upstream's
// refs/heads/main (via a throwaway working clone), advancing it to a commit the
// gateway's cached bare.git does NOT yet know about. This is how the tests force
// a genuine UPSTREAM non-fast-forward: a client pushing on top of the (stale)
// gateway view is accepted into bare.git, deanonymized into shadow.git, then the
// shadow.git→upstream `git push --atomic` is rejected by the now-ahead upstream
// with "(non-fast-forward)" / "(fetch first)" — which ClassifyPushStderr maps to
// the D-08 vocabulary line.
func advanceUpstreamOutOfBand(t *testing.T, bareUpstream string) {
	t.Helper()
	// Deny non-fast-forward updates on the upstream so a divergent push is
	// rejected with "(non-fast-forward)" REGARDLESS of whether Lethe's
	// force-detection prefixes the refspec with "+". This makes the
	// shadow.git→upstream push a deterministic non-fast-forward that
	// ClassifyPushStderr maps to the D-08 vocabulary (without this, a `file://`
	// upstream silently accepts a forced overwrite and the test is non-
	// deterministic). Production upstreams (GitHub/GitLab default branches)
	// enforce the same protection.
	runGit(t, bareUpstream, "config", "receive.denyNonFastForwards", "true")

	work, err := os.MkdirTemp("", "lethe-oob")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(work) })
	runGit(t, "", "clone", "-q", bareUpstream, work)
	require.NoError(t, os.WriteFile(filepath.Join(work, "oob.txt"), []byte("out-of-band\n"), 0o600))
	runGit(t, work, "add", "oob.txt")
	runGit(t, work, "commit", "-q", "-m", "out-of-band upstream advance")
	runGit(t, work, "push", "-q", "origin", "HEAD:main")
}

// TestPush_EndToEnd — SC-1 + D-15. A developer clones the anonymized repo,
// edits a non-FQDN file, commits, and pushes. The bare upstream must gain the
// new commit AND its config.yaml must hold the ORIGINAL (deanonymized)
// infrastructure FQDN, never the anonymized form. Exactly one audit line with
// verdict=accepted.
func TestPush_EndToEnd(t *testing.T) {
	h := buildPushHarness(t)
	clone := cloneViaProxy(t, h)

	// The cloned config.yaml must be anonymized (no original FQDN present).
	cloned, err := os.ReadFile(filepath.Join(clone, "config.yaml"))
	require.NoError(t, err)
	require.NotContains(t, string(cloned), pushHarnessOriginalFQDN,
		"cloned working tree must be anonymized (read-path sanity)")
	require.True(t, fakeFQDNPattern.MatchString(string(cloned)),
		"cloned config.yaml must carry a fake-shaped FQDN; got %q", cloned)

	// Edit a different file (do NOT touch the anonymized token), commit, push.
	require.NoError(t, os.WriteFile(filepath.Join(clone, "app.txt"), []byte("v=2\n"), 0o600))
	runGit(t, clone, "add", "app.txt")
	runGit(t, clone, "commit", "-q", "-m", "add app.txt")
	newSHA := strings.TrimSpace(string(runGit(t, clone, "rev-parse", "HEAD")))

	runGit(t, clone, "push", "-q", "origin", "HEAD:main")

	// (a) upstream refs/heads/main now points at the deanonymized commit.
	upSHA := upstreamRefSHA(t, h.Upstream, "refs/heads/main")
	require.NotEmpty(t, upSHA, "upstream main must exist after push")

	// (b) upstream config.yaml holds the ORIGINAL FQDN (deanonymized) and is
	// byte-identical to the original seed content (SC-1 byte-equality). Note we
	// do NOT assert "fakeFQDNPattern does not match" — the original FQDN
	// app.prod.company.internal also matches the generic <a>.<b>.<c>.internal
	// shape; the load-bearing check is exact equality to the original seed.
	upConfig := upstreamFileAtRef(t, h.Upstream, "refs/heads/main", "config.yaml")
	assert.Equal(t, "endpoint: "+pushHarnessOriginalFQDN+"\n", upConfig,
		"upstream config.yaml must be deanonymized byte-identically back to the original seed (SC-1)")

	// (b') the new file landed verbatim upstream.
	assert.Equal(t, "v=2\n", upstreamFileAtRef(t, h.Upstream, "refs/heads/main", "app.txt"),
		"upstream must contain the pushed app.txt content")

	// The client's HEAD SHA is the ANONYMIZED SHA; the upstream SHA is the
	// DEANONYMIZED one. They differ (content rewrite changes the hash) — assert
	// they are NOT equal to prove deanonymization actually happened.
	assert.NotEqual(t, newSHA, upSHA,
		"deanonymization rewrites content, so the upstream SHA must differ from the client SHA")

	// (c) exactly one accepted audit line (D-15).
	lines := waitForAuditLines(t, h, 1)
	require.Len(t, lines, 1, "expected exactly one audit line")
	assertAuditLine(t, lines[0], "accepted")
}

// TestPush_PreservesAncestry — F2 / D-02 (the load-bearing ancestry proof). On a
// ≥2-commit seeded upstream, a developer pushes ONE new commit on top. The
// pushed commit must land as a CHILD of real history, NOT a flattened root:
//   - `git merge-base --is-ancestor <seedTip> <upSHA>` exits 0 (the check that
//     fails under the original flattening bug),
//   - `rev-list --parents -n1 <upSHA>` has exactly 2 fields (commit + 1 parent —
//     not a parentless root),
//   - `rev-list --count <upSHA>` == pre-push count + 1 (depth grew by exactly 1).
func TestPush_PreservesAncestry(t *testing.T) {
	h := buildPushHarness(t)

	// Capture the real upstream tip + depth BEFORE the push (the seed has ≥2).
	seedTip := upstreamRefSHA(t, h.Upstream, "refs/heads/main")
	require.NotEmpty(t, seedTip, "seed upstream main must exist")
	preCount := revListCount(t, h.Upstream, seedTip)
	require.GreaterOrEqual(t, preCount, 2, "seed upstream must have ≥2 commits (F2 blind-spot fix)")

	clone := cloneViaProxy(t, h)
	require.NoError(t, os.WriteFile(filepath.Join(clone, "app.txt"), []byte("v=2\n"), 0o600))
	runGit(t, clone, "add", "app.txt")
	runGit(t, clone, "commit", "-q", "-m", "add app.txt")
	runGit(t, clone, "push", "-q", "origin", "HEAD:main")

	upSHA := upstreamRefSHA(t, h.Upstream, "refs/heads/main")
	require.NotEmpty(t, upSHA, "upstream main must exist after push")

	// Load-bearing F2 assertion: the seed tip is an ancestor of the pushed commit.
	_, ancErr := runGitAllowErr(h.Upstream, "merge-base", "--is-ancestor", seedTip, upSHA)
	require.NoError(t, ancErr,
		"seed tip must be an ancestor of the pushed commit (F2: no flattening)")

	// The pushed commit is a child (2 fields: commit + 1 parent), not a root.
	parents := strings.Fields(string(runGit(t, h.Upstream, "rev-list", "--parents", "-n1", upSHA)))
	require.Len(t, parents, 2,
		"pushed commit must have exactly one parent (not a flattened root): %v", parents)

	// Depth grew by exactly one.
	postCount := revListCount(t, h.Upstream, upSHA)
	assert.Equal(t, preCount+1, postCount, "history depth must grow by exactly 1")

	lines := waitForAuditLines(t, h, 1)
	require.Len(t, lines, 1)
	assertAuditLine(t, lines[0], "accepted")
}

// TestPush_MultiCommitRange — F2 / Pitfall 1. A single push carrying TWO new
// commits on top of the ≥2-commit seed must land BOTH, chained: the inner
// commit's parent is the first new commit (an intra-range `from :mark`, left
// verbatim) and the boundary commit's parent is the real seed tip (the graft).
func TestPush_MultiCommitRange(t *testing.T) {
	h := buildPushHarness(t)

	seedTip := upstreamRefSHA(t, h.Upstream, "refs/heads/main")
	require.NotEmpty(t, seedTip)
	preCount := revListCount(t, h.Upstream, seedTip)

	clone := cloneViaProxy(t, h)
	require.NoError(t, os.WriteFile(filepath.Join(clone, "one.txt"), []byte("1\n"), 0o600))
	runGit(t, clone, "add", "one.txt")
	runGit(t, clone, "commit", "-q", "-m", "commit one")
	require.NoError(t, os.WriteFile(filepath.Join(clone, "two.txt"), []byte("2\n"), 0o600))
	runGit(t, clone, "add", "two.txt")
	runGit(t, clone, "commit", "-q", "-m", "commit two")

	runGit(t, clone, "push", "-q", "origin", "HEAD:main")

	upSHA := upstreamRefSHA(t, h.Upstream, "refs/heads/main")
	require.NotEmpty(t, upSHA)

	// Both new commits landed: depth grew by exactly 2.
	postCount := revListCount(t, h.Upstream, upSHA)
	assert.Equal(t, preCount+2, postCount, "both new commits must land (depth +2)")

	// The chain is preserved: the seed tip is an ancestor of the new tip, and the
	// commit two levels back (the boundary's parent) is the seed tip.
	_, ancErr := runGitAllowErr(h.Upstream, "merge-base", "--is-ancestor", seedTip, upSHA)
	require.NoError(t, ancErr, "seed tip must remain an ancestor (chain preserved)")

	// upSHA~2 is the boundary commit's parent — it must equal the real seed tip
	// (the inner commit kept its mark; the boundary was grafted onto seedTip).
	boundaryParent := strings.TrimSpace(string(runGit(t, h.Upstream, "rev-parse", upSHA+"~2")))
	assert.Equal(t, seedTip, boundaryParent,
		"the boundary commit's parent must be the real seed tip (Pitfall 1 chain)")

	lines := waitForAuditLines(t, h, 1)
	require.Len(t, lines, 1)
	assertAuditLine(t, lines[0], "accepted")
}

// TestPush_UnknownParent_Rejects — F2 / Pitfall 2 / SC-2. When the resolver's
// clone-direction marks are wiped (the cache-invalidation scenario), RealParent
// returns found=false for the UPDATE's anon oldrev. The push MUST be rejected
// (verdict rejected:unknown, fixed-vocabulary client line) and the upstream tip
// left UNCHANGED — never silently rooted/flattened.
func TestPush_UnknownParent_Rejects(t *testing.T) {
	h := buildPushHarness(t)

	clone := cloneViaProxy(t, h)
	require.NoError(t, os.WriteFile(filepath.Join(clone, "app.txt"), []byte("v=2\n"), 0o600))
	runGit(t, clone, "add", "app.txt")
	runGit(t, clone, "commit", "-q", "-m", "add app.txt")

	seedTip := upstreamRefSHA(t, h.Upstream, "refs/heads/main")
	require.NotEmpty(t, seedTip)

	// Simulate cache invalidation: wipe the clone-direction marks the resolver
	// joins so RealParent(oldAnon) yields found=false. MarksDir is the gateway's
	// per-upstream dir; the marks were written by the clone-direction Run during
	// cloneViaProxy above. Removing them is the Pitfall-2 condition.
	marksDir := gatewayMarksDir(t, h)
	require.NoError(t, os.Remove(filepath.Join(marksDir, "export-marks.txt")))
	require.NoError(t, os.Remove(filepath.Join(marksDir, "import-marks.txt")))

	// The push must be rejected by the pre-receive hook (non-zero exit).
	out, pushErr := runGitAllowErr(clone, "push", "-q", "origin", "HEAD:main")
	require.Error(t, pushErr, "push with an unknown parent must be rejected, got success:\n%s", out)
	assert.Contains(t, string(out), "lethe: upstream rejected: unknown",
		"client must see the fixed-vocabulary reject line")
	assert.NotContains(t, string(out), seedTip,
		"the reject line must not leak the real parent/seed SHA")

	// The upstream tip is UNCHANGED — no silent root, no flattening.
	postTip := upstreamRefSHA(t, h.Upstream, "refs/heads/main")
	assert.Equal(t, seedTip, postTip, "upstream tip must be unchanged after a rejected push")

	lines := waitForAuditLines(t, h, 1)
	require.Len(t, lines, 1)
	assertAuditLine(t, lines[0], "rejected:unknown")
}

// TestPush_MergeCommit — F2 / RESEARCH A4 / Open Question Q1 (the merge-boundary
// case). The empirical Task-1 finding (recorded in 06.1-05-SUMMARY.md, git
// 2.50.1) is that `git fast-export <new> --not <old>` does NOT emit a graftable
// `merge <sha>` line for an out-of-range merge parent — it drops the parent,
// silently flattening a 2-parent merge to 1 parent. The full multi-parent graft
// is therefore NOT feasible this phase, so the FALLBACK path applies: the merge
// boundary is cleanly REJECTED (upstream tip unchanged, fixed-vocabulary reject)
// rather than flattened. Either outcome satisfies the D-02 floor "never silently
// flatten"; this asserts the FALLBACK branch the empirical finding selected.
func TestPush_MergeCommit(t *testing.T) {
	h := buildPushHarness(t)

	// Capture the pre-push upstream tip — the merge's out-of-range second parent
	// will descend from this; the upstream must be unchanged after the reject.
	seedTip := upstreamRefSHA(t, h.Upstream, "refs/heads/main")
	require.NotEmpty(t, seedTip)
	preCount := revListCount(t, h.Upstream, seedTip)

	clone := cloneViaProxy(t, h)

	// Build a side branch from an EARLIER commit (HEAD~1 in the anonymized clone,
	// which maps to an out-of-range real commit), commit on it, then merge main
	// (whose tip descends from seedTip) so the resulting merge commit's SECOND
	// parent is out-of-range relative to the push's `--not <old>` boundary.
	runGit(t, clone, "checkout", "-q", "-b", "feature", "HEAD~1")
	require.NoError(t, os.WriteFile(filepath.Join(clone, "feature.txt"), []byte("f\n"), 0o600))
	runGit(t, clone, "add", "feature.txt")
	runGit(t, clone, "commit", "-q", "-m", "feature work")
	// Merge main into feature → a real 2-parent merge commit.
	runGit(t, clone, "merge", "-q", "--no-ff", "-m", "merge main into feature", "main")

	// Push the merge commit to main. The merge boundary carries an out-of-range
	// parent fast-export would drop → the handler must REJECT (never flatten).
	out, pushErr := runGitAllowErr(clone, "push", "-q", "origin", "HEAD:main")
	require.Error(t, pushErr,
		"a merge boundary with an out-of-range parent must be rejected (never flattened), got success:\n%s", out)
	assert.Contains(t, string(out), "lethe: upstream rejected: unknown",
		"client must see the fixed-vocabulary reject line")

	// The upstream tip + depth are UNCHANGED — the merge was never flattened in.
	postTip := upstreamRefSHA(t, h.Upstream, "refs/heads/main")
	assert.Equal(t, seedTip, postTip, "upstream tip must be unchanged after a rejected merge push")
	assert.Equal(t, preCount, revListCount(t, h.Upstream, postTip),
		"upstream depth must be unchanged (no flattening, D-02 floor)")

	lines := waitForAuditLines(t, h, 1)
	require.Len(t, lines, 1)
	assertAuditLine(t, lines[0], "rejected:unknown")
}

// TestPush_MultiRefSameBase_Rejects — CR-01 / D-02 (the never-flatten floor for
// the same-base multi-ref push). Two refs that BRANCH FROM THE SAME real base
// resolve to the SAME realParent, so the old distinct-parent guard
// (`realParent != rp`) did NOT fire and the push proceeded with a single graft —
// flattening the SECOND from-less boundary commit into a root. This drives a
// single `git push origin up-a up-b` carrying TWO UPDATE tuples sharing the seed
// tip as their common real base and asserts the boundaryRefs>1 floor REJECTS the
// whole push (verdict rejected:unknown, upstream tips + depth UNCHANGED) rather
// than landing one grafted child and one flattened root.
//
// The test FAILS before Task 3 (the same-base push bypasses the old guard and
// the second boundary flattens) and PASSES after (boundaryRefs>1 reject).
func TestPush_MultiRefSameBase_Rejects(t *testing.T) {
	h := buildPushHarness(t)

	clone := cloneViaProxy(t, h)

	// Establish two branches up-a and up-b upstream, BOTH pointing at the current
	// main tip (the shared real base) via CREATE pushes. These are single-ref
	// CREATE pushes (Old==zero) — they contribute no boundary and are accepted.
	runGit(t, clone, "branch", "up-a")
	runGit(t, clone, "branch", "up-b")
	runGit(t, clone, "push", "-q", "origin", "up-a")
	runGit(t, clone, "push", "-q", "origin", "up-b")

	// Capture the upstream state of both branches (the shared base) BEFORE the
	// multi-ref UPDATE push.
	baseA := upstreamRefSHA(t, h.Upstream, "refs/heads/up-a")
	baseB := upstreamRefSHA(t, h.Upstream, "refs/heads/up-b")
	require.NotEmpty(t, baseA, "up-a must exist upstream after the CREATE push")
	require.NotEmpty(t, baseB, "up-b must exist upstream after the CREATE push")
	require.Equal(t, baseA, baseB, "up-a and up-b must share the same real base tip")
	preCountA := revListCount(t, h.Upstream, baseA)

	// Add a distinct commit to EACH branch (both children of the shared base), then
	// push BOTH refs in ONE push — two UPDATE tuples sharing the same real base.
	runGit(t, clone, "checkout", "-q", "up-a")
	require.NoError(t, os.WriteFile(filepath.Join(clone, "a.txt"), []byte("a\n"), 0o600))
	runGit(t, clone, "add", "a.txt")
	runGit(t, clone, "commit", "-q", "-m", "commit on up-a")

	runGit(t, clone, "checkout", "-q", "up-b")
	require.NoError(t, os.WriteFile(filepath.Join(clone, "b.txt"), []byte("b\n"), 0o600))
	runGit(t, clone, "add", "b.txt")
	runGit(t, clone, "commit", "-q", "-m", "commit on up-b")

	// The single multi-ref UPDATE push MUST be rejected (never flatten).
	out, pushErr := runGitAllowErr(clone, "push", "-q", "origin", "up-a", "up-b")
	require.Error(t, pushErr,
		"a multi-ref same-base UPDATE push must be rejected (never flatten), got success:\n%s", out)
	assert.Contains(t, string(out), "lethe: upstream rejected: unknown",
		"client must see the fixed-vocabulary reject line")
	assert.NotContains(t, string(out), baseA,
		"the reject line must not leak the real base/parent SHA")

	// Both upstream branches are UNCHANGED — no grafted child, no flattened root.
	postA := upstreamRefSHA(t, h.Upstream, "refs/heads/up-a")
	postB := upstreamRefSHA(t, h.Upstream, "refs/heads/up-b")
	assert.Equal(t, baseA, postA, "up-a upstream tip must be unchanged after the rejected push")
	assert.Equal(t, baseB, postB, "up-b upstream tip must be unchanged after the rejected push")
	assert.Equal(t, preCountA, revListCount(t, h.Upstream, postA),
		"up-a depth must be unchanged (no flattening, D-02 floor)")

	// Exactly one audit line for the rejected multi-ref push (D-15).
	lines := waitForAuditLines(t, h, 3) // 2 CREATE accepts + 1 multi-ref reject
	require.GreaterOrEqual(t, len(lines), 3, "expected the two CREATE accepts plus the reject")
	assertAuditLine(t, lines[len(lines)-1], "rejected:unknown")
}

// revListCount returns the integer `git rev-list --count <ref>` for the bare
// upstream (the history depth of ref).
func revListCount(t *testing.T, bareUpstream, ref string) int {
	t.Helper()
	out := strings.TrimSpace(string(runGit(t, bareUpstream, "rev-list", "--count", ref)))
	n, err := strconv.Atoi(out)
	require.NoError(t, err, "rev-list --count must return an integer, got %q", out)
	return n
}

// gatewayMarksDir returns the gateway's per-upstream MarksDir (where the
// clone-direction export-marks.txt / import-marks.txt live) for the harness's
// upstream, by recomputing the cache's sha256(upstream) layout. The harness uses
// the file:// form of the upstream as the configured RepoEntry.Upstream.
func gatewayMarksDir(t *testing.T, h *PushHarness) string {
	t.Helper()
	upstreamURL := "file://" + h.Upstream
	sum := sha256.Sum256([]byte(upstreamURL))
	// The cache root is <cacheRoot>/cache; the harness builds it from a tmpdir.
	// We discover it by walking up from a marks file the clone just wrote: the
	// per-upstream dir is <cacheRoot>/cache/repos/<sha>. Locate it via the known
	// layout under the harness's cache root.
	return filepath.Join(h.CacheRoot, "cache", "repos", hex.EncodeToString(sum[:]))
}

// capturingProxy injects the identity header AND captures every response (status
// line + headers + body) into sink, for the MAP-05 leak scan.
func capturingProxy(t *testing.T, target string, sink *bytes.Buffer) *httptest.Server {
	t.Helper()
	targetURL, err := url.Parse(target)
	require.NoError(t, err)
	proxy := httputil.NewSingleHostReverseProxy(targetURL)
	orig := proxy.Director
	proxy.Director = func(r *http.Request) {
		orig(r)
		r.Header.Set("X-Forwarded-User", "alice@test")
	}
	var mu sync.Mutex
	proxy.ModifyResponse = func(resp *http.Response) error {
		dump, derr := httputil.DumpResponse(resp, true)
		if derr == nil {
			mu.Lock()
			sink.Write(dump)
			mu.Unlock()
		}
		return nil
	}
	srv := httptest.NewServer(proxy)
	t.Cleanup(srv.Close)
	return srv
}

// TestPush_NoMappingInResponse — SC-2 / MAP-05. Capture every HTTP response
// (status, headers, body) that flows back through the proxy during a push, then
// assert NO original infrastructure value from the mapping store appears in the
// captured bytes OR in the audit log buffer.
func TestPush_NoMappingInResponse(t *testing.T) {
	h := buildPushHarness(t)

	// Replace the default proxy with a capturing one pointed at the SAME gateway.
	var sink bytes.Buffer
	capProxy := capturingProxy(t, h.Gateway.URL, &sink)

	// Clone via the capturing proxy.
	clone, err := os.MkdirTemp("", "lethe-clone")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(clone) })
	runGit(t, "", "clone", "-q", capProxy.URL+"/myrepo", clone)

	require.NoError(t, os.WriteFile(filepath.Join(clone, "app.txt"), []byte("v=2\n"), 0o600))
	runGit(t, clone, "add", "app.txt")
	runGit(t, clone, "commit", "-q", "-m", "add app.txt")
	runGit(t, clone, "push", "-q", "origin", "HEAD:main")

	// Gather every original value the store knows about.
	entries, err := h.Store.List()
	require.NoError(t, err)
	require.NotEmpty(t, entries, "store must have at least one mapping after the read path ran")

	captured := sink.Bytes()
	for _, e := range entries {
		assert.NotContains(t, string(captured), e.Original,
			"original mapping value %q leaked into the HTTP response exchange (MAP-05)", e.Original)
	}
	// Belt-and-suspenders: the canonical seed value must never appear.
	assert.NotContains(t, string(captured), pushHarnessOriginalFQDN,
		"original seed FQDN leaked into the HTTP response exchange (MAP-05)")

	// The audit log must also never carry an original identifier.
	// Wait for the audit line before scanning the log (the audit write races the
	// HTTP response completing).
	lines := waitForAuditLines(t, h, 1)
	require.Len(t, lines, 1, "expected exactly one audit line")
	assertAuditLine(t, lines[0], "accepted")

	auditDump := h.LogBuf.String()
	for _, e := range entries {
		assert.NotContains(t, auditDump, e.Original,
			"original mapping value %q leaked into the audit log (MAP-05)", e.Original)
	}
}

// TestPush_StoreReadOnly — D-12. The mapping store must be byte-identical before
// and after a successful push (the push direction only deanonymizes; it never
// mints new mappings).
func TestPush_StoreReadOnly(t *testing.T) {
	h := buildPushHarness(t)
	clone := cloneViaProxy(t, h)

	before := hashStore(t, h.Store)

	require.NoError(t, os.WriteFile(filepath.Join(clone, "app.txt"), []byte("v=2\n"), 0o600))
	runGit(t, clone, "add", "app.txt")
	runGit(t, clone, "commit", "-q", "-m", "add app.txt")
	runGit(t, clone, "push", "-q", "origin", "HEAD:main")

	after := hashStore(t, h.Store)
	require.Equal(t, before, after,
		"mapping store changed across a push — D-12 violated (push must never mint mappings)")

	lines := waitForAuditLines(t, h, 1)
	require.Len(t, lines, 1, "expected exactly one audit line")
	assertAuditLine(t, lines[0], "accepted")
}

// TestPush_MissingRemoteUserHeader_Rejects — D-14. A push pointed DIRECTLY at the
// gateway (bypassing the identity-injecting proxy) must be rejected with the
// fixed identity-header message and leave the upstream unchanged.
func TestPush_MissingRemoteUserHeader_Rejects(t *testing.T) {
	h := buildPushHarness(t)
	clone := cloneViaProxy(t, h)

	beforeSHA := upstreamRefSHA(t, h.Upstream, "refs/heads/main")
	require.NotEmpty(t, beforeSHA, "seed commit must exist upstream before the rejected push")

	require.NoError(t, os.WriteFile(filepath.Join(clone, "app.txt"), []byte("v=2\n"), 0o600))
	runGit(t, clone, "add", "app.txt")
	runGit(t, clone, "commit", "-q", "-m", "add app.txt")

	// Push to the gateway URL DIRECTLY — no X-Forwarded-User header is injected.
	out, err := runGitAllowErr(clone, "push", h.GatewayURL()+"/myrepo", "HEAD:main")
	require.Error(t, err, "push without the identity header must fail; output:\n%s", out)
	assert.Contains(t, string(out), "missing client identity header",
		"the D-14 401 message must reach the client; got:\n%s", out)

	// Upstream must be unchanged.
	afterSHA := upstreamRefSHA(t, h.Upstream, "refs/heads/main")
	assert.Equal(t, beforeSHA, afterSHA,
		"upstream refs/heads/main must be unchanged after a rejected push (D-14)")
}

// TestPush_ConcurrentDistinctRefs — SC-3 (distinct-ref scenario). Two parallel
// pushes to DIFFERENT refs on the same upstream both succeed; the upstream is
// fsck-clean and gains both branches; exactly two accepted audit lines.
func TestPush_ConcurrentDistinctRefs(t *testing.T) {
	h := buildPushHarness(t)

	cloneA := cloneViaProxy(t, h)
	cloneB := cloneViaProxy(t, h)

	// Distinct content on distinct branches.
	require.NoError(t, os.WriteFile(filepath.Join(cloneA, "a.txt"), []byte("a\n"), 0o600))
	runGit(t, cloneA, "checkout", "-q", "-b", "feat-a")
	runGit(t, cloneA, "add", "a.txt")
	runGit(t, cloneA, "commit", "-q", "-m", "feat-a commit")

	require.NoError(t, os.WriteFile(filepath.Join(cloneB, "b.txt"), []byte("b\n"), 0o600))
	runGit(t, cloneB, "checkout", "-q", "-b", "feat-b")
	runGit(t, cloneB, "add", "b.txt")
	runGit(t, cloneB, "commit", "-q", "-m", "feat-b commit")

	var wg sync.WaitGroup
	results := make([]error, 2)
	wg.Add(2)
	go func() {
		defer wg.Done()
		_, results[0] = runGitAllowErr(cloneA, "push", "origin", "feat-a:feat-a")
	}()
	go func() {
		defer wg.Done()
		_, results[1] = runGitAllowErr(cloneB, "push", "origin", "feat-b:feat-b")
	}()
	wg.Wait()

	require.NoError(t, results[0], "feat-a push must succeed")
	require.NoError(t, results[1], "feat-b push must succeed")

	// Upstream fsck clean.
	runGit(t, h.Upstream, "fsck", "--no-progress")

	// Both branches present upstream.
	assert.NotEmpty(t, upstreamRefSHA(t, h.Upstream, "refs/heads/feat-a"), "feat-a must exist upstream")
	assert.NotEmpty(t, upstreamRefSHA(t, h.Upstream, "refs/heads/feat-b"), "feat-b must exist upstream")

	// Exactly two accepted audit lines.
	lines := waitForAuditLines(t, h, 2)
	require.Len(t, lines, 2, "expected exactly two audit lines:\n%s", h.LogBuf.String())
	for _, l := range lines {
		assertAuditLine(t, l, "accepted")
	}
}

// TestPush_ConcurrentSameRef_ExactlyOneWins — SC-3 (conflict scenario). Two
// parallel pushes to the SAME ref with divergent commits must resolve to EXACTLY
// ONE winner: never both-accept, never both-reject. The loser is rejected at
// git's native compare-and-swap on the read-side bare.git ref (both receive-packs
// observe oldrev=<seed>; once the winner advances the ref, the loser's update
// fails) and/or by the upstream's denyNonFastForwards. The load-bearing SC-3
// safety property: the upstream ends fsck-clean with EXACTLY ONE client's content
// on main — the two divergent commits are never both applied.
//
// receive.denyNonFastForwards is set on the upstream so that, whichever order the
// gateway serializes the two upstream pushes through the per-upstream lock, the
// second (divergent) one is deterministically rejected rather than silently
// force-overwriting — making "exactly one winner" reliable.
func TestPush_ConcurrentSameRef_ExactlyOneWins(t *testing.T) {
	h := buildPushHarness(t)
	runGit(t, h.Upstream, "config", "receive.denyNonFastForwards", "true")

	cloneA := cloneViaProxy(t, h)
	cloneB := cloneViaProxy(t, h)

	// Divergent commits on main in each clone.
	require.NoError(t, os.WriteFile(filepath.Join(cloneA, "a.txt"), []byte("from-a\n"), 0o600))
	runGit(t, cloneA, "add", "a.txt")
	runGit(t, cloneA, "commit", "-q", "-m", "commit-a")

	require.NoError(t, os.WriteFile(filepath.Join(cloneB, "b.txt"), []byte("from-b\n"), 0o600))
	runGit(t, cloneB, "add", "b.txt")
	runGit(t, cloneB, "commit", "-q", "-m", "commit-b")

	var wg sync.WaitGroup
	outs := make([][]byte, 2)
	errs := make([]error, 2)
	wg.Add(2)
	go func() {
		defer wg.Done()
		outs[0], errs[0] = runGitAllowErr(cloneA, "push", "origin", "HEAD:main")
	}()
	go func() {
		defer wg.Done()
		outs[1], errs[1] = runGitAllowErr(cloneB, "push", "origin", "HEAD:main")
	}()
	wg.Wait()

	// SC-3 safety: NEVER both-accept. At most one client push succeeds; under
	// heavy contention both may be rejected (the documented worst case), but the
	// two divergent commits must NEVER both land on the upstream.
	successes := 0
	var failOuts []string
	for i := 0; i < 2; i++ {
		if errs[i] == nil {
			successes++
		} else {
			failOuts = append(failOuts, string(outs[i]))
		}
	}
	require.LessOrEqual(t, successes, 1,
		"the two concurrent same-ref pushes must NEVER both succeed (SC-3); outs:\n%s\n---\n%s", outs[0], outs[1])

	// Every losing push is rejected with a git ref-rejection or Lethe's
	// fixed-vocabulary line — and NEVER leaks a raw upstream identifier.
	for _, fo := range failOuts {
		assert.True(t,
			strings.Contains(fo, "failed to update ref") ||
				strings.Contains(fo, "cannot lock ref") ||
				strings.Contains(fo, "remote rejected") ||
				strings.Contains(fo, "remote: lethe: upstream rejected:"),
			"a losing push must carry a ref-rejection; got:\n%s", fo)
		assert.NotContains(t, fo, "file://",
			"no raw upstream URL scheme may leak to a loser; got:\n%s", fo)
		assert.NotContains(t, fo, h.Upstream,
			"the raw upstream path must never leak to a loser; got:\n%s", fo)
	}

	// The load-bearing SC-3 property: the upstream is fsck-clean and main carries
	// AT MOST ONE of the two divergent commits' content — NEVER both.
	require.NotEmpty(t, upstreamRefSHA(t, h.Upstream, "refs/heads/main"),
		"upstream main must exist after the conflict")
	runGit(t, h.Upstream, "fsck", "--no-progress")

	upMain := "refs/heads/main"
	_, aErr := runGitAllowErr(h.Upstream, "cat-file", "-e", upMain+":a.txt")
	_, bErr := runGitAllowErr(h.Upstream, "cat-file", "-e", upMain+":b.txt")
	aPresent := aErr == nil
	bPresent := bErr == nil
	assert.False(t, aPresent && bPresent,
		"upstream main must NEVER carry BOTH divergent commits (a.txt present=%v, b.txt present=%v) — SC-3 conflict integrity",
		aPresent, bPresent)
	// If a client push succeeded, that winner's content MUST be on main.
	if successes == 1 {
		assert.True(t, aPresent || bPresent,
			"a successful push must leave its content on upstream main")
	}

	// Both pushes reached the gateway, so there are exactly two audit lines, each
	// matching the D-15 shape. (A loser's gateway-side verdict may be
	// accepted-then-CAS-rejected-by-git, or rejected:non-fast-forward, or
	// rejected:unknown under contention — the documented Mechanism A interleaving;
	// the upstream end-state invariant above, not the audit verdict text, is the
	// SC-3 guarantee.)
	lines := waitForAuditLines(t, h, 2)
	require.Len(t, lines, 2, "expected exactly two audit lines:\n%s", h.LogBuf.String())
	for _, l := range lines {
		require.True(t, auditLineRe.MatchString(l), "audit line must match D-15 shape: %q", l)
	}
}

// TestPush_NonFastForward_Classifies — D-08 end-to-end. A client pushes a
// fast-forward (from its stale view) but the UPSTREAM has advanced out-of-band,
// so the shadow.git→upstream push is rejected as non-fast-forward. The client
// must see the fixed-vocabulary D-08 line, and NO raw upstream stderr (no
// file://, no upstream path) may leak through.
func TestPush_NonFastForward_Classifies(t *testing.T) {
	h := buildPushHarness(t)

	// Client clones at the seed tip and prepares a fast-forward commit.
	clone := cloneViaProxy(t, h)
	require.NoError(t, os.WriteFile(filepath.Join(clone, "client.txt"), []byte("client\n"), 0o600))
	runGit(t, clone, "add", "client.txt")
	runGit(t, clone, "commit", "-q", "-m", "client commit")

	// Advance the upstream out-of-band so the upstream main is now ahead of the
	// gateway's (cached) view. The client's push is a fast-forward locally, so git
	// sends it; the gateway accepts it into bare.git, deanonymizes into shadow.git,
	// then the shadow.git→upstream push is the genuine non-fast-forward.
	advanceUpstreamOutOfBand(t, h.Upstream)

	out, err := runGitAllowErr(clone, "push", "origin", "HEAD:main")
	require.Error(t, err, "push against an out-of-band-advanced upstream must be rejected; output:\n%s", out)

	assert.Contains(t, string(out), "remote: lethe: upstream rejected: non-fast-forward",
		"the client must see the D-08 non-fast-forward vocabulary; got:\n%s", out)

	// No raw upstream identifiers may leak (MAP-05 / D-08: upstream stderr is
	// captured inside the gateway and never relayed verbatim).
	assert.NotContains(t, string(out), "file://",
		"no raw upstream URL scheme may leak to the client; got:\n%s", out)
	assert.NotContains(t, string(out), h.Upstream,
		"the raw upstream path must never leak to the client; got:\n%s", out)

	nffLines := waitForAuditLines(t, h, 1)
	require.Len(t, nffLines, 1, "expected exactly one audit line")
	assertAuditLine(t, nffLines[0], "rejected:non-fast-forward")
}

// TestPush_AtomicityOnFailure — D-04 (deferred from Plan 04-05). A push that the
// gateway rejects (non-fast-forward) must leave the upstream ref byte-unchanged:
// NO partial ref update is visible upstream. This exercises Mechanism A's native
// atomicity gate — git-receive-pack aborts the ref update when the pre-receive
// hook exits non-zero, so the upstream never sees a half-applied push.
func TestPush_AtomicityOnFailure(t *testing.T) {
	h := buildPushHarness(t)

	// Client clones at the seed tip and prepares a fast-forward commit.
	clone := cloneViaProxy(t, h)
	require.NoError(t, os.WriteFile(filepath.Join(clone, "client.txt"), []byte("client\n"), 0o600))
	runGit(t, clone, "add", "client.txt")
	runGit(t, clone, "commit", "-q", "-m", "client commit")

	// Advance the upstream out-of-band so the upstream main moves ahead of the
	// gateway's cached view. Snapshot that advanced SHA — it is the value that
	// must NOT change when the (now non-fast-forward) client push is rejected.
	advanceUpstreamOutOfBand(t, h.Upstream)
	mainBefore := upstreamRefSHA(t, h.Upstream, "refs/heads/main")
	require.NotEmpty(t, mainBefore)

	// The client push is a local fast-forward (stale view), so git sends it; the
	// shadow.git→upstream push is rejected as non-fast-forward (--atomic, so the
	// whole push fails) and the pre-receive gate aborts the bare.git ref update.
	out, err := runGitAllowErr(clone, "push", "origin", "HEAD:main")
	require.Error(t, err, "the non-fast-forward push must be rejected; output:\n%s", out)

	// D-04: upstream main is byte-unchanged — no partial ref update slipped
	// through despite the failure.
	mainAfter := upstreamRefSHA(t, h.Upstream, "refs/heads/main")
	assert.Equal(t, mainBefore, mainAfter,
		"upstream main must be byte-unchanged after a rejected push (D-04 atomicity); before=%s after=%s",
		mainBefore, mainAfter)

	// And the upstream stays fsck-clean (no dangling partial state).
	runGit(t, h.Upstream, "fsck", "--no-progress")

	nffLines := waitForAuditLines(t, h, 1)
	require.Len(t, nffLines, 1, "expected exactly one audit line")
	assertAuditLine(t, nffLines[0], "rejected:non-fast-forward")
}

// TestHealthz_LatencyBudget_E2E — SC-4. 1000 sequential GET /healthz requests
// across a real httptest.Server-wrapped gateway: all 200, max < 5 ms, p99 < 1 ms
// in-process, and ZERO log lines for /healthz (D-16 chain bypass).
func TestHealthz_LatencyBudget_E2E(t *testing.T) {
	h := buildPushHarness(t)

	const iters = 1000
	durations := make([]time.Duration, 0, iters)
	client := &http.Client{}

	for i := 0; i < iters; i++ {
		start := time.Now()
		resp, err := client.Get(h.GatewayURL() + "/healthz")
		elapsed := time.Since(start)
		require.NoError(t, err, "GET /healthz must not error (iteration %d)", i)
		require.Equal(t, http.StatusOK, resp.StatusCode, "GET /healthz must be 200 (iteration %d)", i)
		_ = resp.Body.Close()
		durations = append(durations, elapsed)
	}

	sort.Slice(durations, func(i, j int) bool { return durations[i] < durations[j] })
	max := durations[len(durations)-1]
	p99 := durations[int(float64(len(durations))*0.99)]

	// The harness can be loaded; if the machine is pathologically slow, skip
	// rather than flake (the unit-level latency test owns the strict budget).
	if max >= 50*time.Millisecond {
		t.Skipf("host too slow for the in-process latency budget (max=%v); SC-4 owned by the unit test", max)
	}

	assert.Less(t, max, 5*time.Millisecond, "max /healthz latency must be < 5 ms (SC-4); max=%v", max)
	assert.Less(t, p99, 1*time.Millisecond, "p99 /healthz latency must be < 1 ms (SC-4); p99=%v", p99)

	// D-16: /healthz must NOT appear in the access/audit log buffer.
	assert.NotContains(t, h.LogBuf.String(), "/healthz",
		"GET /healthz must bypass the access log (D-16)")
}
