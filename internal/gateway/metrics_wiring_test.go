package gateway

import (
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/zkarahacane/lethe/internal/metrics"
)

func discardLogger() *log.Logger { return log.New(io.Discard, "", 0) }

// spyRecorder captures recorder calls under a mutex so the wiring tests can
// assert the gateway middleware chain reports HTTP metrics with the closed-enum
// path_kind (never the raw URL).
type spyRecorder struct {
	mu       sync.Mutex
	httpKind []string
	httpCode []int
}

func (s *spyRecorder) ObserveHTTP(pathKind, _ string, code int, _ float64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.httpKind = append(s.httpKind, pathKind)
	s.httpCode = append(s.httpCode, code)
}
func (s *spyRecorder) ObservePipeline(string, string, string, float64) {}
func (s *spyRecorder) IncCacheRefresh(string)                          {}
func (s *spyRecorder) IncMappingOp(string, string)                     {}

// TestNew_WithMetrics_ObservesHTTP drives a request through the full New chain
// with a spy recorder and asserts ObserveHTTP fired with the low-cardinality
// path_kind — proving WithMetrics wires the recorder into accessLog and that the
// metric label is the closed enum, not the raw repo path.
func TestNew_WithMetrics_ObservesHTTP(t *testing.T) {
	spy := &spyRecorder{}
	handler, _ := New(newTestCache(t), newTestConfig(), "/usr/lib/git-core/git-http-backend", discardLogger(), WithMetrics(spy))

	// An unknown repo path → 404 from routeRequest. The path embeds a "secret"
	// segment; the recorded path_kind must NOT contain it.
	req := httptest.NewRequest(http.MethodGet, "/secret-repo-name/info/refs?service=git-upload-pack", nil)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	spy.mu.Lock()
	defer spy.mu.Unlock()
	assert.Len(t, spy.httpKind, 1, "exactly one HTTP observation")
	assert.Equal(t, metrics.PathKindCloneInfoRefs, spy.httpKind[0])
	assert.NotContains(t, spy.httpKind[0], "secret-repo-name", "path_kind must never leak the raw repo path")
	assert.Equal(t, http.StatusNotFound, spy.httpCode[0])
}

// TestNew_NilMetrics_DefaultsToNop proves the gateway defaults to a non-nil
// no-op recorder when WithMetrics is not supplied, so the disabled-metrics path
// is panic-free and behaviourally unchanged.
func TestNew_NilMetrics_DefaultsToNop(t *testing.T) {
	handler, h := New(newTestCache(t), newTestConfig(), "/usr/lib/git-core/git-http-backend", discardLogger())
	assert.NotNil(t, h.metrics, "metrics recorder defaults to non-nil Nop")

	req := httptest.NewRequest(http.MethodGet, "/missing/info/refs", nil)
	rec := httptest.NewRecorder()
	assert.NotPanics(t, func() { handler.ServeHTTP(rec, req) })
	assert.Equal(t, http.StatusNotFound, rec.Code)
}
