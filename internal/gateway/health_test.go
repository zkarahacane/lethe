package gateway

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeReadiness is a ReadinessChecker whose verdict the test controls.
type fakeReadiness struct {
	err     error
	sawCtx  bool
	hadDdln bool
}

func (f *fakeReadiness) Ready(ctx context.Context) error {
	f.sawCtx = true
	_, f.hadDdln = ctx.Deadline()
	return f.err
}

// TestReadyz_ReadyReturns200 — checker reports ready → 200 "lethe: ready".
func TestReadyz_ReadyReturns200(t *testing.T) {
	chk := &fakeReadiness{err: nil}
	handler, _ := New(newTestCache(t), newTestConfig(), "/usr/lib/git-core/git-http-backend", discardLogger(), WithReadiness(chk))

	req := httptest.NewRequest(http.MethodGet, "/readyz", nil)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Contains(t, rec.Body.String(), "lethe: ready")
	assert.True(t, chk.sawCtx, "checker must be invoked")
	assert.True(t, chk.hadDdln, "readyz must call the checker under a bounded deadline")
}

// TestReadyz_NotReadyReturns503 — checker reports an error → 503 "lethe: not
// ready", and the error reason is NOT leaked into the response body.
func TestReadyz_NotReadyReturns503(t *testing.T) {
	chk := &fakeReadiness{err: errors.New("postgres: connection refused to db-host-secret")}
	handler, _ := New(newTestCache(t), newTestConfig(), "/usr/lib/git-core/git-http-backend", discardLogger(), WithReadiness(chk))

	req := httptest.NewRequest(http.MethodGet, "/readyz", nil)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	assert.Equal(t, http.StatusServiceUnavailable, rec.Code)
	assert.Contains(t, rec.Body.String(), "lethe: not ready")
	assert.NotContains(t, rec.Body.String(), "db-host-secret",
		"readyz must not leak the backend error detail into the response body")
}

// TestReadyz_NoCheckerRoutesNormally — without WithReadiness, /readyz is not
// intercepted and falls through to routeRequest, which 404s it. This proves the
// probe is fully opt-in and the default chain is unchanged.
func TestReadyz_NoCheckerRoutesNormally(t *testing.T) {
	handler, h := New(newTestCache(t), newTestConfig(), "/usr/lib/git-core/git-http-backend", discardLogger())
	require.Nil(t, h.readiness, "no checker wired by default")

	req := httptest.NewRequest(http.MethodGet, "/readyz", nil)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	assert.Equal(t, http.StatusNotFound, rec.Code)
}

// TestReadyz_LivenessUnaffected — /healthz stays a static 200 regardless of the
// readiness checker's verdict (liveness must NOT depend on the store).
func TestReadyz_LivenessUnaffected(t *testing.T) {
	chk := &fakeReadiness{err: errors.New("db down")}
	handler, _ := New(newTestCache(t), newTestConfig(), "/usr/lib/git-core/git-http-backend", discardLogger(), WithReadiness(chk))

	req := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Contains(t, rec.Body.String(), "lethe: alive")
}

// TestReadyzMux_NilCheckerPassthrough is the unit-level guarantee that a nil
// checker leaves the handler untouched.
func TestReadyzMux_NilCheckerPassthrough(t *testing.T) {
	inner := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusTeapot)
	})
	mux := readyzMux(nil, inner)
	req := httptest.NewRequest(http.MethodGet, "/readyz", nil)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	assert.Equal(t, http.StatusTeapot, rec.Code, "nil checker → inner handler runs for /readyz")
}
