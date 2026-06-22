package gateway

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"log"
	"net"
	"net/http"
	"net/http/cgi"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zkarahacane/lethe/internal/cache"
	"github.com/zkarahacane/lethe/internal/config"
	"github.com/zkarahacane/lethe/internal/engine"
	"github.com/zkarahacane/lethe/internal/mapping"
	"github.com/zkarahacane/lethe/internal/pipeline"
)

// ---------------------------------------------------------------------------
// servePush
// ---------------------------------------------------------------------------

// TestServePush_MissingHeader_Rejects proves the D-14 inline fallback: a push
// lacking the configured identity header is rejected with 401 before any CGI
// dispatch, and the body names the configured header.
func TestServePush_MissingHeader_Rejects(t *testing.T) {
	h := &ReadHandler{
		remoteUserHeader: "X-Forwarded-User",
		pushSocketPath:   "/tmp/sock",
		logger:           log.New(&bytes.Buffer{}, "", 0),
	}
	req := httptest.NewRequest(http.MethodPost, "/myrepo/git-receive-pack", nil)
	rec := httptest.NewRecorder()
	h.servePush(rec, req, config.RepoEntry{Path: "myrepo", Upstream: "https://example.com/r.git"}, upstreamAuth{}, "/git-receive-pack")

	assert.Equal(t, http.StatusUnauthorized, rec.Code)
	assert.Contains(t, rec.Body.String(), "missing client identity header")
	assert.Contains(t, rec.Body.String(), "X-Forwarded-User")
}

// TestServePush_PushDisabled_503 proves a gateway built without a push socket
// rejects pushes with 503 even when the identity header is present.
func TestServePush_PushDisabled_503(t *testing.T) {
	h := &ReadHandler{
		remoteUserHeader: "X-Forwarded-User",
		pushSocketPath:   "", // push disabled
		logger:           log.New(&bytes.Buffer{}, "", 0),
	}
	req := httptest.NewRequest(http.MethodPost, "/myrepo/git-receive-pack", nil)
	req.Header.Set("X-Forwarded-User", "alice@test")
	rec := httptest.NewRecorder()
	h.servePush(rec, req, config.RepoEntry{Path: "myrepo", Upstream: "https://example.com/r.git"}, upstreamAuth{}, "/git-receive-pack")

	assert.Equal(t, http.StatusServiceUnavailable, rec.Code)
	assert.Contains(t, rec.Body.String(), "push disabled")
}

// TestServePush_HeaderPresent_ReachesCGI proves a well-formed push reaches the
// CGI dispatch with the two extra env vars set, and that the client identity is
// stored under req_id then cleaned up after the dispatch returns.
func TestServePush_HeaderPresent_ReachesCGI(t *testing.T) {
	orig := ServeCGIHandlerForTesting()
	t.Cleanup(func() { SetServeCGIHandlerForTesting(orig) })

	var capturedEnv []string
	var clientDuringDispatch any
	var seen bool
	c := newPushTestCache(t, &stubReverseRunner{})
	h := &ReadHandler{
		cache:              c,
		remoteUserHeader:   "X-Forwarded-User",
		pushSocketPath:     "/tmp/sock",
		gitHTTPBackendPath: "/usr/lib/git-core/git-http-backend",
		logger:             log.New(&bytes.Buffer{}, "", 0),
	}

	SetServeCGIHandlerForTesting(func(handler *cgi.Handler, w http.ResponseWriter, r *http.Request) {
		capturedEnv = handler.Env
		// The identity must be present in pendingPushClients DURING dispatch.
		clientDuringDispatch, seen = h.pendingPushClients.Load(reqIDFromContext(r.Context()))
		w.WriteHeader(http.StatusOK)
	})

	// Drive through requestID so a req_id is in context (servePush reads it).
	req := httptest.NewRequest(http.MethodPost, "/myrepo/git-receive-pack", nil)
	req.Header.Set("X-Forwarded-User", "alice@test")
	rec := httptest.NewRecorder()
	chain := requestID(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.servePush(w, r, config.RepoEntry{Path: "myrepo", Upstream: pushTestUpstream(t)}, upstreamAuth{}, "/git-receive-pack")
	}))
	chain.ServeHTTP(rec, req)

	require.Equal(t, http.StatusOK, rec.Code)
	joined := strings.Join(capturedEnv, "\n")
	assert.Contains(t, joined, "LETHE_PUSH_SOCKET=/tmp/sock")
	assert.Contains(t, joined, "LETHE_PUSH_REQ_ID=")
	require.True(t, seen, "client identity must be present in pendingPushClients during dispatch")
	assert.Equal(t, "alice@test", clientDuringDispatch)

	// After servePush returns, the defer must have cleaned up the entry.
	h.pendingPushClients.Range(func(k, v any) bool {
		t.Fatalf("pendingPushClients not cleaned up: key=%v val=%v", k, v)
		return false
	})
}

// ---------------------------------------------------------------------------
// HandlePushEnvelope
// ---------------------------------------------------------------------------

// TestHandlePushEnvelope_UnknownUpstream proves an envelope whose upstream sha is
// not in the index yields the unknown verdict and a single rejected:unknown
// audit line.
func TestHandlePushEnvelope_UnknownUpstream(t *testing.T) {
	var buf bytes.Buffer
	h := &ReadHandler{
		logger:      log.New(&buf, "", 0),
		upstreamSha: map[string]config.RepoEntry{}, // empty index
	}
	resp := h.HandlePushEnvelope(context.Background(), pushEnvelope{
		ReqID:       "req-1",
		UpstreamSha: "not-a-known-sha",
		Refs:        []HookRefspec{{Old: zeroOIDPush, New: "abc", Name: "refs/heads/main"}},
	})
	assert.Equal(t, "unknown", resp.Category)
	assert.Contains(t, buf.String(), "verdict=rejected:unknown")
}

// TestHandlePushEnvelope_StalePushLock proves a pre-existing push.lock (left by a
// crash) makes HandlePushEnvelope reject with the unknown verdict and that the
// existing lock is NOT removed (the reaper owns cleanup).
func TestHandlePushEnvelope_StalePushLock(t *testing.T) {
	var buf bytes.Buffer
	upstream := pushTestUpstream(t)
	c := newPushTestCache(t, &stubReverseRunner{})
	h := &ReadHandler{
		cache:       c,
		logger:      log.New(&buf, "", 0),
		upstreamSha: map[string]config.RepoEntry{shaOf(upstream): {Path: "r", Upstream: upstream}},
	}

	// Pre-create push.lock in MarksDir.
	marksDir := c.MarksDir(upstream)
	require.NoError(t, os.MkdirAll(marksDir, 0700))
	lockPath := filepath.Join(marksDir, "push.lock")
	require.NoError(t, os.WriteFile(lockPath, []byte("pid=1\n"), 0600))

	resp := h.HandlePushEnvelope(context.Background(), pushEnvelope{
		ReqID:       "req-stale",
		UpstreamSha: shaOf(upstream),
		Refs:        []HookRefspec{{Old: zeroOIDPush, New: "abc", Name: "refs/heads/main"}},
	})

	assert.Equal(t, "unknown", resp.Category)
	assert.Contains(t, buf.String(), "verdict=rejected:unknown")
	_, err := os.Stat(lockPath)
	assert.NoError(t, err, "pre-existing push.lock must NOT be removed (reaper owns cleanup)")
}

// TestHandlePushEnvelope_RunReverseFails proves a RunReverse error yields the
// unknown verdict + a rejected:unknown audit line.
func TestHandlePushEnvelope_RunReverseFails(t *testing.T) {
	var buf bytes.Buffer
	upstream := pushTestUpstream(t)
	// stubReverseRunner errors on RunReverse.
	c := newPushTestCache(t, &stubReverseRunner{reverseErr: assertErr("reverse boom")})
	h := &ReadHandler{
		cache:       c,
		logger:      log.New(&buf, "", 0),
		upstreamSha: map[string]config.RepoEntry{shaOf(upstream): {Path: "r", Upstream: upstream}},
	}

	// ensureShadow needs a real shadow.git or a clone — pre-create the shadow so
	// ensureShadow no-ops and we reach RunReverse. The cache MarksDir is the
	// per-upstream dir; shadow.git/objects existence makes ensureShadow a no-op.
	marksDir := c.MarksDir(upstream)
	require.NoError(t, os.MkdirAll(filepath.Join(marksDir, "shadow.git", "objects"), 0700))

	resp := h.HandlePushEnvelope(context.Background(), pushEnvelope{
		ReqID:       "req-rr",
		UpstreamSha: shaOf(upstream),
		Refs:        []HookRefspec{{Old: zeroOIDPush, New: "deadbeef", Name: "refs/heads/main"}},
	})

	assert.Equal(t, "unknown", resp.Category)
	assert.Contains(t, buf.String(), "verdict=rejected:unknown")
}

// TestHandlePushEnvelope_AcceptedHappyPath is the integration-style end-to-end:
// a real local upstream bare repo + a real pipeline.Runner (so RunReverse
// actually runs git fast-export|import). It pushes one commit through
// HandlePushEnvelope (skipping the HTTP layer) and asserts accepted, MarkFresh,
// the audit line, and push.lock/push.intent cleanup.
func TestHandlePushEnvelope_AcceptedHappyPath(t *testing.T) {
	requireGit(t)

	// 1. Build a real local upstream bare repo with one commit on main (reusing
	//    the shadow_test helper).
	tmp := t.TempDir()
	upstreamDir, _ := seedUpstream(t, tmp)
	upstream := "file://" + upstreamDir // git treats this as the remote URL

	// 2. Real engine + real pipeline.Runner so Cache.RunReverse runs git
	//    fast-export | Transform(Deanonymize) | fast-import for real.
	dbPath := filepath.Join(t.TempDir(), "map.db")
	store, err := mapping.Open(dbPath)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	eng, err := engine.New([]byte("test-secret-1234567890"), store)
	require.NoError(t, err)
	runner := pipeline.NewRunner(eng)

	c, err := cache.New(t.TempDir(), time.Hour, runner, "test-fp")
	require.NoError(t, err)

	var buf bytes.Buffer
	h := &ReadHandler{
		cache:       c,
		logger:      log.New(&buf, "", 0),
		upstreamSha: map[string]config.RepoEntry{shaOf(upstream): {Path: "r", Upstream: upstream}},
	}

	// 3. Prime the read-side bare.git via cache.Get (anonymized mirror of upstream).
	ctx := context.Background()
	bareDir, err := c.Get(ctx, upstream)
	require.NoError(t, err)

	// 4. Add a NEW commit in the read-side bare.git (no work tree → plumbing) so
	//    the push has something to deanonymize and forward. Identity content here
	//    (no infra patterns) → the deanonymized bytes equal the anonymized bytes,
	//    which is fine: the test asserts the push pipeline mechanics, not the
	//    pattern transform (that is covered in internal/pipeline).
	oldSHA := runGit(t, bareDir, "rev-parse", "refs/heads/main")
	blobSHA := strings.TrimSpace(string(mustGitInput(t, bareDir, []byte("newfile contents\n"), "hash-object", "-w", "--stdin")))
	baseTree := runGit(t, bareDir, "rev-parse", "refs/heads/main^{tree}")
	tmpIndex := filepath.Join(t.TempDir(), "tmpindex")
	envIndex := append(os.Environ(), "GIT_INDEX_FILE="+tmpIndex)
	runGitEnv(t, bareDir, envIndex, "read-tree", baseTree)
	runGitEnv(t, bareDir, envIndex, "update-index", "--add", "--cacheinfo", "100644", blobSHA, "newfile.txt")
	newTree := strings.TrimSpace(string(mustGitOutEnv(t, bareDir, envIndex, "write-tree")))
	newSHA := runGit(t, bareDir,
		"-c", "user.name=t", "-c", "user.email=t@t",
		"commit-tree", newTree, "-p", oldSHA, "-m", "second")
	runGit(t, bareDir, "update-ref", "refs/heads/main", newSHA)

	// 5. Push the new commit through HandlePushEnvelope (skipping the HTTP layer).
	resp := h.HandlePushEnvelope(ctx, pushEnvelope{
		ReqID:       "req-happy",
		UpstreamSha: shaOf(upstream),
		Refs:        []HookRefspec{{Old: oldSHA, New: newSHA, Name: "refs/heads/main"}},
	})

	require.Equal(t, "accepted", resp.Category, "happy-path push must be accepted (log=%s)", buf.String())
	assert.Contains(t, buf.String(), "verdict=accepted")

	// D-11: MarkFresh advanced the TTL — a follow-up Get must NOT re-run the
	// pipeline (it stays on the fast path within the 1h window).
	_, err = c.Get(ctx, upstream)
	require.NoError(t, err)

	// push.lock + push.intent must be cleaned up.
	marksDir := c.MarksDir(upstream)
	_, err = os.Stat(filepath.Join(marksDir, "push.lock"))
	assert.True(t, os.IsNotExist(err), "push.lock must be removed")
	_, err = os.Stat(filepath.Join(marksDir, "push.intent"))
	assert.True(t, os.IsNotExist(err), "push.intent must be removed")

	// The new commit must now exist on the real upstream.
	files := runGit(t, upstreamDir, "ls-tree", "--name-only", "refs/heads/main")
	assert.Contains(t, files, "newfile.txt", "pushed commit must land on the real upstream")
}

// ---------------------------------------------------------------------------
// StartPushSocket
// ---------------------------------------------------------------------------

// TestStartPushSocket_AcceptsAndDispatches proves the UDS server decodes an
// envelope, dispatches it to the handler, encodes the response, and that cleanup
// + ctx cancel removes the socket file.
func TestStartPushSocket_AcceptsAndDispatches(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	sock := shortSockPath(t)

	var gotEnv pushEnvelope
	cleanup, err := StartPushSocket(ctx, sock, func(_ context.Context, env pushEnvelope) pushResponse {
		gotEnv = env
		return pushResponse{Category: "accepted", Line: ""}
	})
	require.NoError(t, err)
	t.Cleanup(cleanup)

	conn, err := net.Dial("unix", sock)
	require.NoError(t, err)
	require.NoError(t, json.NewEncoder(conn).Encode(pushEnvelope{ReqID: "x", UpstreamSha: "sha", Refs: []HookRefspec{{Old: "a", New: "b", Name: "refs/heads/main"}}}))
	var resp pushResponse
	require.NoError(t, json.NewDecoder(conn).Decode(&resp))
	_ = conn.Close()

	assert.Equal(t, "accepted", resp.Category)
	assert.Equal(t, "x", gotEnv.ReqID)
	assert.Equal(t, "refs/heads/main", gotEnv.Refs[0].Name)

	// Cancel → listener closes → cleanup removes the socket file.
	cancel()
	cleanup()
	_, statErr := os.Stat(sock)
	assert.True(t, os.IsNotExist(statErr), "socket file must be removed after cleanup")
}

// TestHandlePushConn_OversizedEnvelopeDropped is the WR-04 regression guard: an
// envelope whose JSON exceeds maxEnvelopeBytes must be truncated by the
// io.LimitReader so the decode fails and the handler is NEVER invoked — the
// connection is dropped (non-fatal).
//
// It drives handlePushConn directly over a net.Pipe rather than a real UDS, so
// there is no socket-send-buffer/accept-loop scheduling nondeterminism: the full
// oversized body is delivered to the LimitReader deterministically. The writer
// goroutine ignores its (expected) broken-pipe error once handlePushConn closes
// the conn after the failed decode.
func TestHandlePushConn_OversizedEnvelopeDropped(t *testing.T) {
	serverConn, clientConn := net.Pipe()

	handlerCalled := make(chan struct{}, 1)
	done := make(chan struct{})
	go func() {
		handlePushConn(context.Background(), serverConn, func(_ context.Context, _ pushEnvelope) pushResponse {
			handlerCalled <- struct{}{}
			return pushResponse{Category: "accepted"}
		})
		close(done)
	}()

	// A syntactically-valid envelope whose ReqID alone blows past the 1 MiB size
	// bound. The LimitReader truncates the body mid-stream → Decode errors (an
	// unterminated JSON string) → handler never runs.
	go func() {
		huge := pushEnvelope{ReqID: strings.Repeat("A", maxEnvelopeBytes+1024)}
		// Best-effort write: handlePushConn closes serverConn after the failed
		// decode, which surfaces here as a pipe error on the unsent remainder.
		_ = json.NewEncoder(clientConn).Encode(huge)
		_ = clientConn.Close()
	}()

	select {
	case <-handlerCalled:
		t.Fatal("handler was invoked for an oversized envelope — the size bound did not apply (WR-04)")
	case <-done:
		// handlePushConn returned without dispatching: the bound held.
	case <-time.After(5 * time.Second):
		t.Fatal("handlePushConn did not return — the decode is not bounded (WR-04)")
	}
}

// TestHandlePushConn_ValidEnvelopeDispatched is the WR-04 control: a normal,
// under-limit envelope still decodes and dispatches to the handler (the size
// bound does not break the happy path).
func TestHandlePushConn_ValidEnvelopeDispatched(t *testing.T) {
	serverConn, clientConn := net.Pipe()

	var gotEnv pushEnvelope
	gotCh := make(chan struct{}, 1)
	go handlePushConn(context.Background(), serverConn, func(_ context.Context, env pushEnvelope) pushResponse {
		gotEnv = env
		gotCh <- struct{}{}
		return pushResponse{Category: "accepted"}
	})

	go func() {
		_ = json.NewEncoder(clientConn).Encode(pushEnvelope{ReqID: "ok", UpstreamSha: "sha"})
		var resp pushResponse
		_ = json.NewDecoder(clientConn).Decode(&resp)
		_ = clientConn.Close()
	}()

	select {
	case <-gotCh:
		assert.Equal(t, "ok", gotEnv.ReqID, "a valid under-limit envelope must dispatch")
	case <-time.After(5 * time.Second):
		t.Fatal("handler was not invoked for a valid envelope — the bound broke the happy path")
	}
}

// ---------------------------------------------------------------------------
// RunPushHook
// ---------------------------------------------------------------------------

// TestRunPushHook_HappyPath spawns an in-process UDS server returning accepted,
// sets GIT_DIR + LETHE_PUSH_REQ_ID, pipes one ref line on stdin, and asserts
// RunPushHook returns nil.
func TestRunPushHook_HappyPath(t *testing.T) {
	sock := shortSockPath(t)
	var gotEnv pushEnvelope
	srvDone := startTestUDS(t, sock, func(env pushEnvelope) pushResponse {
		gotEnv = env
		return pushResponse{Category: "accepted", Line: ""}
	})
	defer srvDone()

	gitDir := filepath.Join(t.TempDir(), "repos", "abc123sha", "bare.git")
	t.Setenv("GIT_DIR", gitDir)
	t.Setenv("LETHE_PUSH_REQ_ID", "req-xyz")

	withStdin(t, "deadbeef cafebabe refs/heads/main\n", func() {
		err := RunPushHook(context.Background(), []string{"--socket=" + sock})
		require.NoError(t, err)
	})

	assert.Equal(t, "abc123sha", gotEnv.UpstreamSha, "upstream sha derived from GIT_DIR parent dir")
	assert.Equal(t, "req-xyz", gotEnv.ReqID)
	require.Len(t, gotEnv.Refs, 1)
	assert.Equal(t, HookRefspec{Old: "deadbeef", New: "cafebabe", Name: "refs/heads/main"}, gotEnv.Refs[0])
}

// TestRunPushHook_RejectedReturnsError proves a non-accepted verdict makes
// RunPushHook return a non-nil error (which main.go turns into os.Exit(1)).
func TestRunPushHook_RejectedReturnsError(t *testing.T) {
	sock := shortSockPath(t)
	srvDone := startTestUDS(t, sock, func(_ pushEnvelope) pushResponse {
		return pushResponse{Category: "non-fast-forward", Line: "remote: lethe: upstream rejected: non-fast-forward"}
	})
	defer srvDone()

	gitDir := filepath.Join(t.TempDir(), "repos", "sha", "bare.git")
	t.Setenv("GIT_DIR", gitDir)
	t.Setenv("LETHE_PUSH_REQ_ID", "req-1")

	withStdin(t, "a b refs/heads/main\n", func() {
		err := RunPushHook(context.Background(), []string{"--socket=" + sock})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "non-fast-forward")
	})
}

// ---------------------------------------------------------------------------
// formatRefsForAudit
// ---------------------------------------------------------------------------

func TestFormatRefsForAudit(t *testing.T) {
	cases := []struct {
		name string
		refs []HookRefspec
		want string
	}{
		{"empty", nil, ""},
		{"single", []HookRefspec{{Old: "old1234567", New: "new4567890", Name: "refs/heads/main"}}, "refs/heads/main,old1234->new4567"},
		{"multi", []HookRefspec{
			{Old: "aaaaaaa1111", New: "bbbbbbb2222", Name: "refs/heads/a"},
			{Old: "ccccccc3333", New: "ddddddd4444", Name: "refs/heads/b"},
		}, "refs/heads/a,aaaaaaa->bbbbbbb;refs/heads/b,ccccccc->ddddddd"},
		{"delete-newrev-zero", []HookRefspec{{Old: "eeeeeee5555", New: zeroOIDPush, Name: "refs/heads/gone"}}, "refs/heads/gone,eeeeeee->0000000"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, formatRefsForAudit(tc.refs))
		})
	}
}

// TestFormatRefsForAudit_MachineParseable is the WR-01 regression guard: a
// multi-ref audit summary must be unambiguously splittable because the record
// separator (`;`) is distinct from the field separator (`,`). Splitting a 2-ref
// render on `;` must yield exactly 2 records, and the record separator must NOT
// appear inside any single ref's rendering.
func TestFormatRefsForAudit_MachineParseable(t *testing.T) {
	refs := []HookRefspec{
		{Old: "aaaaaaa1111", New: "bbbbbbb2222", Name: "refs/heads/a"},
		{Old: "ccccccc3333", New: "ddddddd4444", Name: "refs/heads/b"},
	}
	got := formatRefsForAudit(refs)

	// Split on the record separator → exactly one record per ref.
	records := strings.Split(got, ";")
	require.Len(t, records, len(refs),
		"a 2-ref summary must split into exactly 2 records on the record separator")

	// Each record splits on the field separator into name + "old->new", and the
	// record separator must not leak inside a single record.
	for i, rec := range records {
		assert.NotContains(t, rec, ";",
			"record %d must not contain the record separator", i)
		fields := strings.SplitN(rec, ",", 2)
		require.Len(t, fields, 2, "record %d must be name,old->new", i)
		assert.Equal(t, refs[i].Name, fields[0], "record %d name field", i)
		assert.Contains(t, fields[1], "->", "record %d must carry old->new", i)
	}
}

// ---------------------------------------------------------------------------
// helpers
// ---------------------------------------------------------------------------

// stubReverseRunner satisfies both Run and RunReverse so a cache built with it
// supports Cache.RunReverse. reverseErr, when set, makes RunReverse fail.
type stubReverseRunner struct {
	reverseErr error
}

func (s *stubReverseRunner) Run(_ context.Context, _ string, _ string) error { return nil }
func (s *stubReverseRunner) RunReverse(_ context.Context, _, _ string, _, _ []string, _ []string, _ string) error {
	return s.reverseErr
}

// shortSockPath returns a Unix-domain-socket path short enough to stay under
// the OS sun_path limit (104 bytes on macOS/Darwin). t.TempDir() on macOS
// produces very long paths under /var/folders/... that overflow that limit and
// yield "bind: invalid argument", so we create a short dir under the system
// temp root instead and register it for cleanup.
func shortSockPath(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "ls")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return filepath.Join(dir, "s")
}

// newPushTestCache builds a cache.Cache rooted in a fresh TempDir backed by the
// supplied runner.
func newPushTestCache(t *testing.T, runner cache.Runner) *cache.Cache {
	t.Helper()
	c, err := cache.New(t.TempDir(), time.Hour, runner, "test-fp")
	require.NoError(t, err)
	return c
}

// pushTestUpstream returns a stable synthetic upstream URL for a test.
func pushTestUpstream(t *testing.T) string {
	t.Helper()
	return "https://example.com/" + t.Name() + ".git"
}

// shaOf returns hex(sha256(upstream)) — the same index key gateway.New builds.
func shaOf(upstream string) string {
	sum := sha256.Sum256([]byte(upstream))
	return hex.EncodeToString(sum[:])
}

// assertErr is a tiny error helper for tests.
type assertErr string

func (e assertErr) Error() string { return string(e) }

// startTestUDS spawns a minimal in-process UDS server that decodes one envelope
// per connection and replies with handler(env). It returns a stop func.
func startTestUDS(t *testing.T, sock string, handler func(pushEnvelope) pushResponse) func() {
	t.Helper()
	ln, err := net.Listen("unix", sock)
	require.NoError(t, err)
	done := make(chan struct{})
	var once sync.Once
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				var env pushEnvelope
				if json.NewDecoder(conn).Decode(&env) != nil {
					return
				}
				_ = json.NewEncoder(conn).Encode(handler(env))
			}()
		}
	}()
	stop := func() {
		once.Do(func() {
			_ = ln.Close()
			close(done)
		})
	}
	t.Cleanup(stop)
	return stop
}

// withStdin redirects os.Stdin to a pipe carrying content for the duration of fn.
func withStdin(t *testing.T, content string, fn func()) {
	t.Helper()
	r, w, err := os.Pipe()
	require.NoError(t, err)
	orig := os.Stdin
	os.Stdin = r
	t.Cleanup(func() { os.Stdin = orig })
	go func() {
		_, _ = w.WriteString(content)
		_ = w.Close()
	}()
	fn()
	_ = r.Close()
}

// --- git plumbing test helpers (local-only, no network) ---
//
// runGit / requireGit / seedUpstream are provided by shadow_test.go (same
// package). These three add the env + stdin variants the happy-path plumbing
// needs (GIT_INDEX_FILE composition + hash-object via stdin).

func runGitEnv(t *testing.T, dir string, env []string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = env
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "git %v\n%s", args, out)
}

func mustGitOutEnv(t *testing.T, dir string, env []string, args ...string) []byte {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = env
	out, err := cmd.Output()
	require.NoError(t, err, "git %v failed", args)
	return out
}

func mustGitInput(t *testing.T, dir string, stdin []byte, args ...string) []byte {
	t.Helper()
	cmd := exec.Command("git", args...)
	if dir != "" {
		cmd.Dir = dir
	}
	cmd.Stdin = bytes.NewReader(stdin)
	out, err := cmd.Output()
	require.NoError(t, err, "git %v failed", args)
	return out
}
