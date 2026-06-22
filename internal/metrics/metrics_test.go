package metrics

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestNew_DoesNotPanicOnRepeat proves construction uses a private registry, so
// repeated New() in a test process never panics on duplicate registration.
func TestNew_DoesNotPanicOnRepeat(t *testing.T) {
	require.NotPanics(t, func() {
		_ = New()
		_ = New()
		_ = New()
	})
}

// TestMetricsHandler_ExposesAllSeries scrapes /metrics after exercising every
// recorder method and asserts each Lethe metric name is present in the exposition.
func TestMetricsHandler_ExposesAllSeries(t *testing.T) {
	p := New()
	p.ObserveHTTP(PathKindUploadPack, http.MethodPost, 200, 0.42)
	p.ObservePipeline(DirectionAnonymize, ResultOK, "tenant-uuid", 1.5)
	p.ObservePipeline(DirectionDeanonymize, ResultError, "", 2.0)
	p.IncCacheRefresh(ResultOK)
	p.IncMappingOp(OpGet, ResultOK)
	p.IncMappingOp(OpPut, ResultError)

	srv := httptest.NewServer(NewOpsHandler(p.Registry()))
	defer srv.Close()

	resp, err := http.Get(srv.URL + "/metrics")
	require.NoError(t, err)
	defer resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)

	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	out := string(body)

	for _, name := range []string{
		"lethe_http_requests_total",
		"lethe_http_request_duration_seconds",
		"lethe_pipeline_runs_total",
		"lethe_pipeline_duration_seconds",
		"lethe_cache_refresh_total",
		"lethe_mapping_store_ops_total",
	} {
		assert.Contains(t, out, name, "/metrics must expose %s", name)
	}

	// Label sanity: path_kind is the closed enum, never a raw URL.
	assert.Contains(t, out, `path_kind="upload_pack"`)
	assert.Contains(t, out, `direction="anonymize"`)
	assert.Contains(t, out, `tenant_id="tenant-uuid"`)
}

// TestClassifyPath covers the closed-enum classifier — no raw path ever leaks.
func TestClassifyPath(t *testing.T) {
	cases := []struct {
		method, path, query string
		want                string
	}{
		{http.MethodGet, "/healthz", "", PathKindHealthz},
		{http.MethodGet, "/readyz", "", PathKindReadyz},
		{http.MethodGet, "/metrics", "", PathKindMetrics},
		{http.MethodPost, "/acme/secret-repo/git-upload-pack", "", PathKindUploadPack},
		{http.MethodPost, "/acme/secret-repo/git-receive-pack", "", PathKindReceivePack},
		{http.MethodGet, "/acme/secret-repo/info/refs", "service=git-upload-pack", PathKindCloneInfoRefs},
		{http.MethodGet, "/acme/secret-repo/info/refs", "service=git-receive-pack", PathKindReceivePack},
		{http.MethodGet, "/acme/secret-repo/info/refs", "", PathKindCloneInfoRefs},
		{http.MethodGet, "/totally/unknown/thing", "", PathKindOther},
	}
	for _, c := range cases {
		u := c.path
		if c.query != "" {
			u += "?" + c.query
		}
		r := httptest.NewRequest(c.method, u, nil)
		got := ClassifyPath(r)
		assert.Equal(t, c.want, got, "ClassifyPath(%s %s)", c.method, u)
		// The classifier output is ALWAYS one of the closed enum values — never
		// the raw repo path "secret-repo".
		assert.NotContains(t, got, "secret-repo")
	}
}

// TestStatusLabel covers the int-to-string fast path and the fallback.
func TestStatusLabel(t *testing.T) {
	assert.Equal(t, "200", statusLabel(200))
	assert.Equal(t, "404", statusLabel(404))
	assert.Equal(t, "418", statusLabel(418)) // fallback via itoa
	assert.Equal(t, "0", statusLabel(0))
}

// TestNop returns a usable no-op recorder whose methods do nothing and panic on
// nothing.
func TestNop(t *testing.T) {
	n := Nop()
	require.NotNil(t, n)
	require.NotPanics(t, func() {
		n.ObserveHTTP("x", "GET", 200, 1)
		n.ObservePipeline("a", "ok", "", 1)
		n.IncCacheRefresh("ok")
		n.IncMappingOp("get", "ok")
	})
}

// fakeRecorder captures calls so consumers can assert instrumentation fired.
type fakeRecorder struct {
	httpCalls     int
	pipelineCalls []string
	cacheCalls    []string
	mappingCalls  []string
}

func (f *fakeRecorder) ObserveHTTP(string, string, int, float64) { f.httpCalls++ }
func (f *fakeRecorder) ObservePipeline(dir, result, _ string, _ float64) {
	f.pipelineCalls = append(f.pipelineCalls, dir+"/"+result)
}
func (f *fakeRecorder) IncCacheRefresh(r string)  { f.cacheCalls = append(f.cacheCalls, r) }
func (f *fakeRecorder) IncMappingOp(op, r string) { f.mappingCalls = append(f.mappingCalls, op+"/"+r) }

// TestWrapStore_ForwardsAndRecords proves the store decorator forwards verbatim
// and records one op per call without altering the returned values.
func TestWrapStore_ForwardsAndRecords(t *testing.T) {
	inner := &stubStore{getFake: "fake-val", getFound: true}
	fr := &fakeRecorder{}
	ws := WrapStore(inner, fr)

	fake, found, err := ws.Get("orig")
	require.NoError(t, err)
	assert.Equal(t, "fake-val", fake)
	assert.True(t, found)

	_, _, _ = ws.GetReverse("fake-val")
	_ = ws.Put("orig", "fake-val", "fqdn")

	assert.Equal(t, []string{"get/ok", "getreverse/ok", "put/ok"}, fr.mappingCalls)
	// Decorator must NOT log secrets — verified structurally: only op/result
	// strings are passed; original/fake never reach the recorder.
	for _, c := range fr.mappingCalls {
		assert.False(t, strings.Contains(c, "orig"))
		assert.False(t, strings.Contains(c, "fake-val"))
	}
}
