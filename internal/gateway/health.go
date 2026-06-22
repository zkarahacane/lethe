// /healthz liveness endpoint for the gateway HTTP layer.
//
// D-16 — strict liveness, NOT readiness. GET /healthz returns an
// unconditional static 200 with body "lethe: alive\n". It performs NO
// store ping, NO filesystem stat, NO git-binary check, and NO
// gitExecPath resolution at request time. The path is the literal
// constant "/healthz" — it is intentionally NOT configurable.
//
// healthzMux is wired as the OUTERMOST middleware in gateway.New (see
// RESEARCH §"/healthz Placement") so liveness probes from a container
// orchestrator bypass forceProtocolV1, requestID, accessLog, and
// routeRequest entirely. This keeps kubernetes liveness traffic out of
// the access log and guarantees SC-4 (in-process p99 < 1ms — a static
// handler costs ~10µs per request, trivially inside the 100ms budget).
//
// /readyz READINESS endpoint (sibling, distinct from /healthz). Unlike the
// static liveness probe, GET /readyz checks ACTUAL readiness via an injected
// ReadinessChecker: postgres mode pings the pg pool under a short bounded
// timeout (a degraded DB → 503), bolt mode returns 200 when the store is open.
// readyzMux is wired just inside healthzMux so the readiness probe — like
// liveness — bypasses routeRequest. When no checker is wired (WithReadiness not
// supplied) readyzMux is absent from the chain and /readyz routes normally
// (yielding the existing 404), so behaviour is unchanged for callers that do not
// opt in.
package gateway

import (
	"context"
	"net/http"
	"time"
)

// ReadinessChecker reports whether the gateway's backing store is ready to
// serve. Ready returns nil when ready and a non-nil error (the degradation
// reason) otherwise. Implementations MUST honor the context deadline so a
// wedged backend cannot hang the probe — the gateway calls Ready under a short
// bounded timeout. Consumer-defined here per CLAUDE.md; main.go provides the
// concrete postgres/bolt implementation.
type ReadinessChecker interface {
	Ready(ctx context.Context) error
}

// readyzTimeout bounds the readiness check so a degraded backend turns the probe
// into a prompt 503 rather than a hung request (sub-second per the deliverable's
// "cheap and bounded" requirement).
const readyzTimeout = 800 * time.Millisecond

// healthzMux intercepts GET /healthz with a static 200 response and
// bypasses the rest of the middleware chain (D-16: no store ping, no
// access-log noise on liveness probes). Every other request is delegated
// to inner unchanged.
func healthzMux(inner http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" && r.Method == http.MethodGet {
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("lethe: alive\n"))
			return
		}
		inner.ServeHTTP(w, r)
	})
}

// readyzMux intercepts GET /readyz, runs the readiness checker under a bounded
// timeout, and returns 200 "lethe: ready\n" when ready or 503 "lethe: not
// ready\n" when the checker reports an error. The error reason is NOT written to
// the response body (it could carry backend detail); it is left to the gateway's
// own logs. Every other request is delegated to inner unchanged. When checker is
// nil, readyzMux returns inner directly (no /readyz interception) so the chain is
// untouched.
func readyzMux(checker ReadinessChecker, inner http.Handler) http.Handler {
	if checker == nil {
		return inner
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/readyz" && r.Method == http.MethodGet {
			ctx, cancel := context.WithTimeout(r.Context(), readyzTimeout)
			defer cancel()
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			if err := checker.Ready(ctx); err != nil {
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = w.Write([]byte("lethe: not ready\n"))
				return
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("lethe: ready\n"))
			return
		}
		inner.ServeHTTP(w, r)
	})
}
